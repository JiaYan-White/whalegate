// Package gateway wires configuration, upstream adapters and the HTTP surface
// together.
//
// URL layout (per the "separate platforms, separate keys" decision):
//
//	POST /p/<platform>/v1/responses        OpenAI Responses (ChatGPT/Codex)
//	POST /p/<platform>/v1/messages         Anthropic Messages (DSH, Claude Code)
//	POST /p/<platform>/v1/chat/completions OpenAI Chat Completions
//	GET  /p/<platform>/v1/models           model list for that platform
//	GET  /healthz                          liveness
//
// A platform may ALSO be given a dedicated listener (config: listen), in which
// case the same routes are served at /v1/... on that port with no /p/ prefix.
// Each platform accepts only its own keys; a key from platform A never
// authenticates platform B.
package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"whalegate/internal/config"
	"whalegate/internal/logbuf"
	"whalegate/internal/session"
	"whalegate/internal/upstream"
	"whalegate/internal/webui"
)

// Server is the runtime gateway.
type Server struct {
	cfg     *config.Config
	log     *slog.Logger
	doer    upstream.HTTPDoer
	sem     chan struct{}
	reqSem  chan struct{}
	routes  []*platformRoute
	byName  map[string]*platformRoute
	servers []*http.Server
	// vault holds encrypted web-session cookies; nil when no platform needs it
	// or the store could not be opened (in which case web platforms report
	// "needs login" instead of crashing the whole process).
	vault *session.Vault
	// logbuf keeps recent log lines for the console window.
	logbuf *logbuf.Buffer
	// reqlog keeps recent proxied requests for the console's request table.
	reqlog *requestLog
	// reqLog persists finished requests to <session_dir>/requests.jsonl. Nil
	// when the data directory is unknown.
	reqLog *requestLogFile
	// tokens holds client keys issued from the console. It is consulted on every
	// request, so adding or removing one takes effect without a restart. nil when
	// the store could not be opened, in which case config keys still work.
	tokens *tokenStore
	// version is reported by the console and /healthz.
	version string
	// console serves the local management API.
	console *console
	// addr is the address the main listener actually bound to. It differs from
	// cfg.Listen when the configured port was busy and a fallback was taken, so
	// the console URL must be built from this, not from the config.
	addr string
	// errCh carries a fatal listener error to whoever is waiting.
	errCh chan error
	// allowPortFallback lets Start move to a free port instead of failing when
	// the configured one is taken. A desktop launch wants a window, not a
	// dialog about a busy port.
	allowPortFallback bool
	// keyMu guards the per-platform "is it usable" state. Saving a key in the
	// console flips it while requests are being served, so the flag cannot be
	// read straight off the config struct any more.
	keyMu sync.RWMutex
	// auto is the optional aggregated /auto/v1 route; nil when disabled.
	auto *autoRoute
	// stats persists per-day usage counters for the console's usage panel.
	stats *usageStore
	// models caches and persists upstream model discovery per platform.
	models *modelCache
	// authFails throttles brute-force attempts on non-loopback listeners,
	// keyed by the TCP peer's IP.
	authFails *authFailureLimiter
	// respStore holds Responses state for previous_response_id / GET, when the
	// client asked for store: true.
	respStore *responseStore
	// modelAliases is the top-level model_map; each route merges it with its own.
	modelAliases modelMap
	// ownModelAliases is the top-level map alone (no route copies), for display.
	ownModelAliases modelMap
	// instance is the single-instance lock on <config dir>/whalegate.lock.
	instance *instanceLock
	// keyUsage enforces per-client-key budgets (P1-21).
	keyUsage *keyUsageStore
}

// platformRoute is one platform's adapter + pool + key set.
type platformRoute struct {
	cfg     *config.Platform
	adapter upstream.Adapter
	pool    *upstream.Pool
	keys    [][]byte
	// modelMap and caps are compiled from config at build time.
	modelMap modelMap
	caps     map[string]*capView

	// Per-platform limits (nil/zero when unset). Acquired per request and
	// released when the turn finishes.
	streamSem chan struct{}
	reqSem    chan struct{}
	limiter   *rateLimiter
	// firstByteTimeout bounds a streaming attempt until its first upstream
	// event; defaults to defaultFirstByteTimeout.
	firstByteTimeout time.Duration
	activeStreams    atomic.Int64
	activeRequests   atomic.Int64

	// Health snapshot used by auto routing and the console.
	healthMu    sync.Mutex
	failStreak  int
	coolUntil   time.Time
	lastError   string
	lastErrorAt time.Time
	// stats is the EWMA latency / error-rate window auto uses when
	// auto.weighted is on (P1-18).
	stats routeStats
	// accts holds per-account runtime counters for the console (P1-20).
	acctMu sync.Mutex
	accts  map[string]*accountCounter
}

// New builds a server from config. It constructs one adapter per platform.
// version is reported by the console and /healthz; it is passed in rather than
// read from the package variable so a caller (tests, plugins) can label itself.
func New(cfg *config.Config, log *slog.Logger, version string) (*Server, error) {
	if log == nil {
		log = slog.Default()
	}
	if version == "" {
		version = Version
	}
	// Route the logger through the ring buffer: a windowed build has no terminal,
	// so a line that only reaches stderr is a line the user can never read.
	buf := logbuf.New(600)
	if _, already := log.Handler().(*logbuf.Handler); !already {
		log = slog.New(logbuf.NewHandler(log.Handler(), buf))
	}
	// One shared doer keeps the connection pool warm across platforms. A single
	// Chrome fingerprint is enough for the API-key platforms; web-session
	// platforms get their own per-account clients later (P2) because cookies
	// must not be mixed across fingerprints.
	doer, err := upstream.NewClientWithProxy("chrome_133", 5*time.Minute, cfg.Proxy)
	if err != nil {
		return nil, fmt.Errorf("gateway: build http client: %w", err)
	}
	// Config normalization supplies both caps, but New is also called with
	// hand-built configs in tests; a non-positive make() size would panic.
	maxStreams := cfg.Limits.MaxConcurrentStreams
	if maxStreams <= 0 {
		maxStreams = 64
	}
	maxRequests := cfg.Limits.MaxConcurrentRequests
	if maxRequests <= 0 {
		maxRequests = 128
	}
	s := &Server{
		cfg:       cfg,
		log:       log,
		doer:      doer,
		sem:       make(chan struct{}, maxStreams),
		reqSem:    make(chan struct{}, maxRequests),
		byName:    map[string]*platformRoute{},
		logbuf:    buf,
		reqlog:    newRequestLog(500),
		models:    newModelCache(),
		authFails: newAuthFailureLimiter(),
		respStore: newResponseStore(),
		keyUsage:  newKeyUsageStore(),
		version:   version,
	}
	s.console = newConsole(s)
	s.reqLog = newRequestLogFile(cfg.SessionDir)
	aliases, err := compileModelMap(cfg.ModelMap, "model_map")
	if err != nil {
		return nil, fmt.Errorf("gateway: %w", err)
	}
	s.modelAliases = aliases
	s.ownModelAliases = aliases
	if err := s.openVault(); err != nil {
		// A broken vault must not stop the API-key platforms from working: the
		// web platforms degrade to "needs login" and everything else runs.
		log.Warn("session store unavailable", "err", err)
	}
	if err := s.openTokenStore(); err != nil {
		// Like the vault: a store that cannot be opened must not stop the
		// platforms whose keys come from config.yaml.
		log.Warn("token store unavailable", "err", err)
	}
	if err := s.openUsageStore(); err != nil {
		// Usage history is a convenience, never a reason to refuse serving.
		log.Warn("usage store unavailable", "err", err)
	}
	for i := range cfg.Platforms {
		p := &cfg.Platforms[i]
		route, err := s.buildRoute(p)
		if err != nil {
			return nil, err
		}
		s.routes = append(s.routes, route)
		s.byName[p.Name] = route
	}
	s.auto = s.buildAuto()
	// Load last-known catalogs so /v1/models and auto can answer even when the
	// upstream's model endpoint is down on this launch.
	s.loadModelCatalog()
	return s, nil
}

func (s *Server) buildRoute(p *config.Platform) (*platformRoute, error) {
	// The adapter is built even for a platform whose key is missing. A key the
	// user pastes into the console must take effect immediately, and rebuilding
	// the route on every save would mean locking the dispatch path; building it
	// up front costs nothing because construction performs no I/O.
	timeout := p.Timeout.D(10 * time.Minute)
	doer := s.doer
	if p.Profile != "" || p.IsWebSession() || s.cfg.ProxyFor(p) != s.cfg.Proxy {
		d, err := upstream.NewClientWithProxy(p.Profile, timeout, s.cfg.ProxyFor(p))
		if err != nil {
			return nil, fmt.Errorf("gateway: platform %q tls client: %w", p.Name, err)
		}
		doer = d
	}
	var adapter upstream.Adapter
	switch p.Type {
	case "openai_responses":
		adapter = &upstream.ResponsesAdapter{
			BaseURL: p.BaseURL, Doer: doer, Headers: p.Headers,
			Path: p.Path, ModelsPath: p.ModelsPath,
		}
	case "anthropic":
		adapter = &upstream.AnthropicAdapter{BaseURL: p.BaseURL, Doer: doer, Headers: p.Headers}
	case "openai_chat":
		authHeader, authScheme := chatAuth(p.Auth)
		adapter = &upstream.ChatAdapter{
			BaseURL: p.BaseURL, Doer: doer, Headers: p.Headers,
			Path: p.Path, ModelsPath: p.ModelsPath,
			AuthHeader: authHeader, AuthScheme: authScheme,
		}
	case "workbuddy":
		wa, err := s.buildWorkBuddyAdapter(p, doer)
		if err != nil {
			return nil, err
		}
		adapter = wa
	default:
		// Anything left is a web-session platform, driven by a recipe.
		wa, err := s.buildWebAdapter(p, doer)
		if err != nil {
			return nil, err
		}
		adapter = wa
	}
	var keys [][]byte
	for _, k := range p.Keys {
		keys = append(keys, []byte(k))
	}
	if len(keys) == 0 && s.cfg.Auth.Token != "" {
		keys = append(keys, []byte(s.cfg.Auth.Token))
	}
	route := &platformRoute{
		cfg:     p,
		adapter: adapter,
		pool:    upstream.NewPool(*p),
		keys:    keys,
	}
	if err := s.compileRouteModels(route); err != nil {
		return nil, err
	}
	initRouteLimits(route)
	s.applyKeyState(route)
	return route, nil
}

// compileRouteModels builds the route's alias and capability tables. The
// top-level model_map is compiled once in New; a route's own map wins.
func (s *Server) compileRouteModels(route *platformRoute) error {
	models, caps, err := compileRouteModels(route.cfg, s.modelAliases)
	if err != nil {
		return fmt.Errorf("gateway: %w", err)
	}
	route.modelMap = models
	route.caps = caps
	return nil
}

// accountKeySource reports where an account's credential comes from: the config
// file, the encrypted console store, or nowhere yet.
func (s *Server) accountKeySource(p *config.Platform, a config.Account) string {
	if a.APIKey != "" {
		return "config"
	}
	if s.vault != nil && s.vault.HasSecret(p.Name, a.Label) {
		return "vault"
	}
	return "none"
}

// applyKeyState recomputes whether a platform is usable, counting a key saved in
// the console as configured. It is called at build time and again whenever the
// console adds or removes a key.
func (s *Server) applyKeyState(route *platformRoute) {
	p := route.cfg
	// Anonymous platforms need no credential, and a web platform's "credential"
	// is a browser login reported separately — neither is key-gated.
	if p.Anonymous || p.IsWebSession() {
		return
	}
	usable := false
	for _, a := range p.Accounts {
		if s.accountKeySource(p, a) != "none" {
			usable = true
			break
		}
	}
	s.keyMu.Lock()
	defer s.keyMu.Unlock()
	if usable {
		p.Disabled = false
		p.DisabledReason = ""
		return
	}
	p.Disabled = true
	reason := "还没有可用的 API Key：可以在控制台填入（加密保存在本机）"
	if len(p.MissingEnv) > 0 {
		reason += "，或先设置环境变量 " + strings.Join(p.MissingEnv, "、")
	}
	p.DisabledReason = reason
}

// routeState reports whether a platform may serve requests right now, and why
// not when it may not.
func (s *Server) routeState(route *platformRoute) (disabled bool, reason string) {
	s.keyMu.RLock()
	defer s.keyMu.RUnlock()
	return route.cfg.Disabled, route.cfg.DisabledReason
}

// chatAuth maps the config "auth" value onto a header name and scheme.
func chatAuth(mode string) (header, scheme string) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "none", "anonymous":
		return "none", ""
	case "x-api-key":
		return "x-api-key", ""
	case "bearer", "":
		return "", "Bearer "
	default:
		return "", "Bearer "
	}
}

// Handler returns the root handler for the shared listener.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	// Console API first: these paths must not fall through to the platform
	// router, which would answer them with a 404 about a missing /p/ segment.
	s.console.mount(mux)
	// The console page is embedded in the binary: one executable, no assets to
	// lose beside it.
	mux.Handle("/console/", webui.Handler())
	mux.HandleFunc("/console", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/console/", http.StatusFound)
	})
	// The aggregated route has its own key space and is mounted before the
	// catch-all, like the console API.
	mux.HandleFunc("/auto/", s.handleAutoRoot)
	mux.HandleFunc("/", s.handlePlatformRoot)
	return withCompression(withSecurityHeaders(withCORS(s.cfg.Auth.CORSOrigins,
		s.withRecoverAndRequestID(mux))))
}

// DedicatedHandler returns the handler for a platform with its own listener.
func (s *Server) DedicatedHandler(route *platformRoute) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("/v1/", func(w http.ResponseWriter, r *http.Request) {
		s.dispatch(w, r, route, r.URL.Path)
	})
	return withSecurityHeaders(withCORS(s.cfg.Auth.CORSOrigins,
		s.withRecoverAndRequestID(mux)))
}

// handlePlatformRoot routes /p/<name>/v1/...
func (s *Server) handlePlatformRoot(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	// A bare "/" is someone typing the address or clicking the address the app
	// printed; answering it with a 404 about a missing /p/ segment helps nobody.
	if path == "/" {
		http.Redirect(w, r, "/console/", http.StatusFound)
		return
	}
	if !strings.HasPrefix(path, "/p/") {
		writeError(w, http.StatusNotFound, "unknown_path", "not found")
		return
	}
	rest := strings.TrimPrefix(path, "/p/")
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		writeError(w, http.StatusNotFound, "unknown_path", "missing /v1 segment")
		return
	}
	name := rest[:slash]
	route, ok := s.byName[name]
	if !ok {
		writeError(w, http.StatusNotFound, "unknown_platform", fmt.Sprintf("no platform named %q", name))
		return
	}
	p := rest[slash:] // "/v1/..."
	if !strings.HasPrefix(p, "/v1/") {
		writeError(w, http.StatusNotFound, "unknown_path", "expected /v1/...")
		return
	}
	s.dispatch(w, r, route, p)
}

// dispatch handles a v1 request for one platform. path begins with "/v1/".
func (s *Server) dispatch(w http.ResponseWriter, r *http.Request, route *platformRoute, path string) {
	// Every proxied request gets a record, whatever the outcome: a 401 or a 503
	// is exactly what the console's request table exists to show. The console's
	// own /api/* routes never reach dispatch, so they are never logged here.
	start := time.Now()
	rr := &reqRec{rec: RequestRecord{
		Method:    r.Method,
		Path:      r.URL.Path,
		Platform:  route.cfg.Name,
		ClientKey: clientKeyHint(r),
	}}
	r = r.WithContext(withReqRec(r.Context(), rr))
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK, rec: rr, dialect: dialectForPath(path)}
	w = sw
	defer s.finishDispatch(rr, sw, start)
	if disabled, reason := s.routeState(route); disabled {
		writeError(w, http.StatusServiceUnavailable, "platform_unconfigured", reason)
		return
	}
	if !s.authenticate(r, route) {
		if s.throttleAuthFailure(w, r) {
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key for this platform")
		return
	}
	if id := s.tokens.idFor(route.cfg.Name, bearerToken(r)); id != "" {
		r = r.WithContext(withTokenID(r.Context(), id))
		// Generation handlers resolve their route first and reserve there (a
		// request refused for an unknown model must not spend the key's daily
		// allowance). Everything else in this switch talks to an upstream right
		// away, so it is charged here.
		if !isGenerationPath(path) {
			if !s.reserveFor(w, r, id) {
				return
			}
		}
	}
	switch {
	case path == "/v1/models" && r.Method == http.MethodGet:
		s.handleModels(w, r, route)
	case path == "/v1/responses" && r.Method == http.MethodPost:
		s.handleResponses(w, r, route)
	case strings.HasPrefix(path, "/v1/responses/") && r.Method == http.MethodGet:
		s.handleResponseGet(w, r, strings.TrimPrefix(path, "/v1/responses/"))
	case strings.HasPrefix(path, "/v1/responses/") && r.Method == http.MethodPost:
		s.handleResponseAction(w, r, strings.TrimPrefix(path, "/v1/responses/"))
	case path == "/v1/messages" && r.Method == http.MethodPost:
		s.handleMessages(w, r, route)
	case path == "/v1/messages/count_tokens" && r.Method == http.MethodPost:
		s.handleCountTokens(w, r, tgtForRoute(route))
	case path == "/v1/chat/completions" && r.Method == http.MethodPost:
		s.handleChatCompletions(w, r, route)
	case strings.HasPrefix(path, "/v1/models/") && r.Method == http.MethodGet:
		s.handleModelGet(w, r, route, strings.TrimPrefix(path, "/v1/models/"))
	case path == "/v1/embeddings" && r.Method == http.MethodPost:
		s.handlePassthrough(w, r, route, "embeddings")
	case path == "/v1/images/generations" && r.Method == http.MethodPost:
		s.handlePassthrough(w, r, route, "images/generations")
	default:
		writeError(w, http.StatusNotFound, "unknown_path", "not found")
	}
}

// isGenerationPath reports whether path is served by a handler that resolves
// its own candidate routes (and therefore reserves the key budget itself).
func isGenerationPath(path string) bool {
	return path == "/v1/responses" ||
		path == "/v1/messages" ||
		path == "/v1/chat/completions"
}

func tgtForRoute(route *platformRoute) *routeTarget {
	return &routeTarget{label: route.cfg.Name, routes: []*platformRoute{route}}
}

// finishDispatch finalises one proxied request: it snapshots the record, adds
// timing and status, appends it to the console's request log and updates the
// persistent usage counters.
func (s *Server) finishDispatch(rr *reqRec, sw *statusWriter, start time.Time) {
	out := rr.snapshot()
	out.Time = start
	out.DurationMS = time.Since(start).Milliseconds()
	out.Status = sw.status
	if out.Status == 0 {
		// Nothing committed a status; net/http answers 200 itself.
		out.Status = http.StatusOK
	}
	if s.reqlog != nil {
		s.reqlog.Add(out)
	}
	if s.stats != nil {
		s.stats.Record(out)
	}
	s.appendRequestRecord(out)
}

// authenticate checks the bearer token (or x-api-key) against the keys the
// config declares for this platform plus every token the console has issued
// since startup. The dynamic set is consulted on each request, so adding or
// removing a token takes effect immediately, with no restart.
func (s *Server) authenticate(r *http.Request, route *platformRoute) bool {
	// A platform with no config keys is open only while no token applies to it;
	// once the user issues one, presenting it becomes mandatory.
	if len(route.keys) == 0 && (s.tokens == nil || !s.tokens.hasAny(route.cfg.Name)) {
		return true
	}
	token := bearerToken(r)
	if token == "" {
		return false
	}
	b := []byte(token)
	for _, k := range route.keys {
		if subtle.ConstantTimeCompare(b, k) == 1 {
			return true
		}
	}
	if s.tokens != nil {
		if id, ok := s.tokens.match(route.cfg.Name, b); ok {
			// Best effort: a usage timestamp is not worth failing a request for.
			s.tokens.touch(id)
			return true
		}
	}
	return false
}

func bearerToken(r *http.Request) string {
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
	}
	if h := r.Header.Get("x-api-key"); h != "" {
		return h
	}
	return ""
}

// credentialFor turns an account into an upstream credential.
func (s *Server) credentialFor(route *platformRoute, acct config.Account) upstream.Credential {
	cred := upstream.Credential{APIKey: acct.APIKey, SessionRef: acct.SessionRef, ExtraHeaders: map[string]string{}}
	// A key the user pasted into the console lives in the encrypted vault, not
	// in config.yaml. Resolving it here (rather than at pool-build time) means
	// saving a key takes effect on the very next request, with no restart and
	// without the pool having to learn about mutable credentials.
	if cred.APIKey == "" && s.vault != nil {
		if plain, err := s.vault.LoadSecret(route.cfg.Name, acct.Label); err == nil {
			cred.APIKey = plain
		}
	}
	return cred
}

// acquireStreamSlot enforces the global concurrency cap.
func (s *Server) acquireStreamSlot(ctx context.Context) bool {
	select {
	case s.sem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Server) releaseStreamSlot() { <-s.sem }

// acquireRequestSlot enforces the non-streaming concurrency cap.
func (s *Server) acquireRequestSlot(ctx context.Context) bool {
	select {
	case s.reqSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (s *Server) releaseRequestSlot() { <-s.reqSem }

// shutdown gracefully stops every listener this server owns.
func (s *Server) Shutdown(ctx context.Context) error {
	var mu sync.Mutex
	var firstErr error
	for _, srv := range s.servers {
		if err := srv.Shutdown(ctx); err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
		}
	}
	// Close the usage store LAST: in-flight requests are still finishing while
	// the listeners drain, and their final counters would be lost if the store
	// had already stopped accepting writes.
	if s.stats != nil {
		s.stats.Close()
	}
	if s.instance != nil {
		_ = s.instance.Release()
	}
	return firstErr
}

// Listen starts every listener and blocks until ctx is cancelled.
func (s *Server) Listen(ctx context.Context) error {
	if err := s.Start(); err != nil {
		return err
	}
	return s.Wait(ctx)
}

// Start binds every listener and returns once they are served.
//
// Listen is Start plus the wait; a desktop launch needs the split because the
// window only opens after the port is known, and the port is known only after
// binding.
func (s *Server) Start() error {
	if err := checkListenSecurity(s.cfg.Listen); err != nil {
		return err
	}
	for _, route := range s.routes {
		if route.cfg.Listen != "" {
			if err := checkListenSecurity(route.cfg.Listen); err != nil {
				return fmt.Errorf("gateway: platform %q: %w", route.cfg.Name, err)
			}
		}
	}
	ln, err := s.listenMain()
	if err != nil {
		return err
	}
	s.addr = ln.Addr().String()
	if s.instance != nil {
		if err := s.instance.Advertise(s.ConsoleURL()); err != nil {
			s.log.Warn("could not advertise console URL in the instance lock", "err", err)
		}
	}
	main := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
		// No WriteTimeout: SSE streams legitimately stay open for minutes.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 64 << 10,
	}
	s.servers = append(s.servers, main)
	errCh := make(chan error, len(s.routes)+1)
	s.errCh = errCh

	go func() {
		s.log.Info("listening", "addr", s.addr, "platforms", len(s.routes))
		if err := main.Serve(ln); err != nil && err != http.ErrServerClosed {
			errCh <- fmt.Errorf("gateway: listen %s: %w", s.addr, err)
		}
	}()

	for _, route := range s.routes {
		if route.cfg.Listen == "" {
			continue
		}
		ln, err := net.Listen("tcp", route.cfg.Listen)
		if err != nil {
			return fmt.Errorf("gateway: platform %q listen %s: %w", route.cfg.Name, route.cfg.Listen, err)
		}
		srv := &http.Server{
			Handler: s.DedicatedHandler(route), ReadHeaderTimeout: 15 * time.Second,
			IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10,
		}
		s.servers = append(s.servers, srv)
		go func(name string, srv *http.Server, ln net.Listener) {
			// srv.Addr is never set here, so log the bound listener's address:
			// an empty addr in the startup line is useless for "which port?".
			s.log.Info("listening (dedicated)", "platform", name, "addr", ln.Addr().String())
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				errCh <- fmt.Errorf("gateway: platform %s: %w", name, err)
			}
		}(route.cfg.Name, srv, ln)
	}
	s.discoverModelsAtStartup()
	return nil
}

// checkListenSecurity refuses a non-loopback listener unless the operator has
// explicitly acknowledged the risk. The console is loopback-only and the proxy
// speaks plain HTTP: exposing either on a LAN address would hand remote clients
// the local API keys and (worse) the console's login controls. TLS termination
// by a trusted reverse proxy counts, hence WHALEGATE_ALLOW_REMOTE=1 (or the
// more explicit ...=insecure-ack); the default stays closed.
func checkListenSecurity(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("gateway: invalid listen address %q: %w", addr, err)
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ack := strings.ToLower(strings.TrimSpace(os.Getenv("WHALEGATE_ALLOW_REMOTE")))
	if ack == "1" || ack == "true" || ack == "insecure-ack" {
		return nil
	}
	return fmt.Errorf("gateway: listen %q is not loopback; local keys, the console API and plain HTTP would be exposed on the network. "+
		"Put a TLS reverse proxy in front (then set WHALEGATE_ALLOW_REMOTE=1), or set WHALEGATE_ALLOW_REMOTE=insecure-ack to accept the risk explicitly", addr)
}

// json helpers -------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// corsAllowedHeaders lists every header a browser client may send that the
// gateway cares about. Claude Code sends anthropic-version / anthropic-beta,
// Codex sends openai-beta, and every client may echo X-Request-Id; omitting them
// made those requests fail the CORS preflight before reaching any handler.
const corsAllowedHeaders = "authorization, content-type, x-api-key, anthropic-version, anthropic-beta, openai-beta, x-request-id, x-whalegate"

func withCORS(origins []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && originAllowed(origin, origins) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", corsAllowedHeaders)
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			// SDKs read these to correlate failures and honour backpressure.
			w.Header().Set("Access-Control-Expose-Headers", "X-Request-Id, Retry-After")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// withSecurityHeaders hardens the console page and JSON responses against
// clickjacking, MIME sniffing and referrer leakage. The console is a single
// embedded page with no external assets, so a strict CSP is possible without
// breaking it: inline scripts/styles are still needed until the asset split.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/console") {
			h.Set("Content-Security-Policy",
				"default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; "+
					"img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		}
		next.ServeHTTP(w, r)
	})
}

// originAllowed reports whether a browser Origin may read a proxied response.
//
// An entry matches iff it is the exact origin or a portless origin of the same
// scheme and host. The portless form is what makes the defaults usable: a local
// web UI is served from a random port, so "http://127.0.0.1" must mean "any page
// on this machine" — otherwise the default config allows nothing but the
// gateway's own console and every local front end is blocked with an opaque
// CORS error. Wildcard "*" allows any origin.
func originAllowed(origin string, allow []string) bool {
	o, err := url.Parse(origin)
	if err != nil || o.Scheme == "" || o.Host == "" {
		return false
	}
	for _, a := range allow {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		if a == "*" {
			return true
		}
		if a == origin {
			return true
		}
		u, err := url.Parse(a)
		if err != nil || u.Scheme == "" || u.Host == "" || u.Port() != "" {
			continue
		}
		if strings.EqualFold(u.Scheme, o.Scheme) && strings.EqualFold(u.Hostname(), o.Hostname()) {
			return true
		}
	}
	return false
}
