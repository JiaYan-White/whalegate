package gateway

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"whalegate/internal/config"
	"whalegate/internal/launcher"
	"whalegate/internal/session"
	"whalegate/internal/upstream"
	"whalegate/internal/upstream/web"
	"whalegate/internal/upstream/workbuddy"
)

// console is the local management API behind the desktop window.
//
// It is deliberately a plain JSON API on the same listener as the proxy rather
// than a separate control plane: the whole product is one process serving one
// user, and a second port would only add a thing to configure and firewall.
//
// Security: the console routes answer only to requests whose Host is the loopback
// listener, and they are never authenticated by the platform keys. That keeps a
// random local script from triggering a login flow or reading the vault status,
// without requiring a second secret for a window on the user's own screen.
type console struct {
	srv *Server

	mu    sync.Mutex
	login *loginProgress
}

// loginProgress is the state of one in-flight login.
type loginProgress struct {
	Platform string     `json:"platform"`
	State    string     `json:"state"`          // running | done | failed
	Mode     string     `json:"mode,omitempty"` // oauth | web
	Message  string     `json:"message"`
	Browser  string     `json:"browser,omitempty"`
	Cookies  int        `json:"cookies,omitempty"`
	Started  time.Time  `json:"started"`
	Ended    *time.Time `json:"ended,omitempty"`
	cancel   context.CancelFunc
	// capture is closed once by the console's "save now" action. captureSent
	// guards the close; both fields are protected by console.mu, and copying
	// the struct (as handleState does) is safe because channels and bools have
	// no lock state of their own.
	capture     chan struct{}
	captureSent bool
}

// requestCapture asks a running login to save the cookies now. The caller must
// hold console.mu. Repeated clicks are harmless.
func (p *loginProgress) requestCapture() {
	if p.capture == nil || p.captureSent {
		return
	}
	p.captureSent = true
	close(p.capture)
}

// stateResponse is what the console window polls.
type stateResponse struct {
	Version    string           `json:"version"`
	Listen     string           `json:"listen"`
	Uptime     string           `json:"uptime"`
	Sealer     string           `json:"sealer"`
	SessionDir string           `json:"session_dir,omitempty"`
	Platforms  []platformState  `json:"platforms"`
	Login      *loginProgress   `json:"login,omitempty"`
	Limits     config.Limits    `json:"limits"`
	Auto       *autoState       `json:"auto,omitempty"`
	Aliases    []modelAliasView `json:"aliases,omitempty"`
}

// autoState is the console's view of the aggregated /auto/v1 route.
type autoState struct {
	Enabled   bool                `json:"enabled"`
	Endpoint  string              `json:"endpoint"`
	Strategy  string              `json:"strategy"`
	ClientKey string              `json:"client_key,omitempty"`
	KeyHint   string              `json:"key_hint,omitempty"`
	Models    []string            `json:"models"`
	Platforms []autoPlatformState `json:"platforms,omitempty"`
}

type autoPlatformState struct {
	Name   string   `json:"name"`
	Status string   `json:"status"`
	Reason string   `json:"reason,omitempty"`
	Models []string `json:"models,omitempty"`
}

// platformLimits exposes the configured per-platform caps to the console.
type platformLimits struct {
	MaxConcurrentStreams  int   `json:"max_concurrent_streams"`
	MaxConcurrentRequests int   `json:"max_concurrent_requests"`
	RPM                   int   `json:"rpm"`
	FirstByteTimeoutMS    int64 `json:"first_byte_timeout_ms"`
}

// platformState is one row in the console's platform table.
type platformState struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	BaseURL  string   `json:"base_url"`
	IsWeb    bool     `json:"is_web"`
	Models   []string `json:"models"`
	Endpoint string   `json:"endpoint"`
	Listen   string   `json:"listen,omitempty"`
	KeyHint  string   `json:"key_hint"`
	// ClientKey is the local key a client presents to reach this platform
	// through the gateway. It is not an upstream credential — it is a local
	// access token the user set in config.yaml — so the console may show it and
	// offer a copy-paste setup line. The upstream key is never sent to the page.
	ClientKey string `json:"client_key,omitempty"`
	Accounts  int    `json:"accounts"`
	// AccountLabels names the accounts so the console can offer a picker when a
	// platform has more than one credential.
	AccountLabels []string `json:"account_labels,omitempty"`
	// AccountStats carries each account's live counters and cooldown, so the
	// console can show which credential is actually being used and how.
	AccountStats []AccountStat `json:"account_stats,omitempty"`
	// HasKey / KeySource say whether the platform has a usable credential and
	// where it came from. The key itself is never sent to the page.
	HasKey     bool            `json:"has_key"`
	KeySource  string          `json:"key_source"`
	CanEditKey bool            `json:"can_edit_key"`
	Strategy   string          `json:"strategy"`
	Enabled    bool            `json:"enabled"`
	Status     string          `json:"status"`
	StatusMsg  string          `json:"status_message,omitempty"`
	Session    *session.Status `json:"session,omitempty"`
	Recipe     *recipeInfo     `json:"recipe,omitempty"`
	// Health is runtime health (cooldowns, active requests, account pool).
	Health *routeHealth `json:"health,omitempty"`
	// Discovered is the last explicit upstream model discovery, if any.
	Discovered *modelDiscovery `json:"discovered,omitempty"`
	Limits     platformLimits  `json:"limits"`
	// LoginMode is "oauth" or "web" for platforms with selectable login flows.
	// It only affects the console's wording; the backend still decides.
	LoginMode string `json:"login_mode,omitempty"`
}

// recipeInfo exposes just enough of a recipe for the window to explain itself.
type recipeInfo struct {
	LoginURL      string   `json:"login_url"`
	CookieDomains []string `json:"cookie_domains"`
	CheckURL      string   `json:"check_url,omitempty"`
	Required      []string `json:"required_cookies,omitempty"`
}

// startedAt records process start for the uptime display.
var startedAt = time.Now()

// loginTimeout is how long the browser may stay open. It is also used to derive
// the outer context deadline, so the launcher's own, friendlier timeout is
// always the one that fires first.
const loginTimeout = 4 * time.Minute

// newConsole builds the console API for a server.
func newConsole(s *Server) *console {
	return &console{srv: s}
}

// mount registers the console API on mux.
func (c *console) mount(mux *http.ServeMux) {
	mux.HandleFunc("/api/state", loopbackOnly(c.handleState))
	mux.HandleFunc("/api/logs", loopbackOnly(c.handleLogs))
	mux.HandleFunc("/api/requests", loopbackOnly(c.handleRequests))
	mux.HandleFunc("/api/metrics", loopbackOnly(c.handleMetrics))
	mux.HandleFunc("/api/diag", loopbackOnly(c.handleDiag))
	mux.HandleFunc("/api/logs/download", loopbackOnly(c.handleLogDownload))
	mux.HandleFunc("/api/stats", loopbackOnly(c.handleStats))
	mux.HandleFunc("/api/models/refresh", loopbackOnly(c.handleModelsRefresh))
	mux.HandleFunc("/api/keys", loopbackOnly(c.handleKeys))
	// The trailing wildcard makes "/api/tokens/revoke-all" land here rather
	// than in the SPA fallback, which answers {"unknown_path"}.
	mux.HandleFunc("/api/tokens", loopbackOnly(c.handleTokens))
	mux.HandleFunc("/api/tokens/", loopbackOnly(c.handleTokens))
	mux.HandleFunc("/api/login", loopbackOnly(c.handleLogin))
	mux.HandleFunc("/api/login/capture", loopbackOnly(c.handleLoginCapture))
	mux.HandleFunc("/api/login/cancel", loopbackOnly(c.handleLoginCancel))
	mux.HandleFunc("/api/login/dismiss", loopbackOnly(c.handleLoginDismiss))
	mux.HandleFunc("/api/login/probe", loopbackOnly(c.handleLoginProbe))
	mux.HandleFunc("/api/logout", loopbackOnly(c.handleLogout))
	mux.HandleFunc("/api/test", loopbackOnly(c.handleTest))
}

// loopbackOnly rejects console requests that did not arrive on the loopback
// listener, and hardens the control surface against browser-driven attacks.
//
// A loopback listener is not enough on its own: any page open in the user's
// browser can reach 127.0.0.1, so a hostile site (or a DNS-rebinding host) could
// otherwise POST to /api/keys and swap the stored key. Three checks close that
// gap:
//
//   - the TCP peer must be loopback, which a request from another machine
//     cannot fake even though it can forge the Host header;
//   - any Origin the browser attaches must itself be loopback; and
//   - state-changing methods must carry the X-Whalegate: 1 header, which a plain
//     no-cors/text-plain cross-origin request cannot set without a CORS preflight
//     that this server never grants.
func loopbackOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Host is only a name the client chose; RemoteAddr is where the bytes
		// actually came from. Checking both keeps the console local even when
		// the proxy listener is deliberately bound to 0.0.0.0 for a phone.
		if !loopbackHost(r.Host) || !loopbackHost(r.RemoteAddr) {
			writeError(w, http.StatusForbidden, "loopback_only", "the console is only reachable on loopback")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !loopbackOrigin(origin) {
			writeError(w, http.StatusForbidden, "bad_origin", "the console only accepts requests from its own page")
			return
		}
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			if r.Header.Get("X-Whalegate") != "1" {
				writeError(w, http.StatusForbidden, "missing_console_header",
					"state-changing console requests must send X-Whalegate: 1")
				return
			}
		}
		next(w, r)
	}
}

// loopbackHost reports whether host (with any port stripped) is a loopback name.
//
// The split is net.SplitHostPort rather than the last-colon heuristic the rest
// of this file uses: a bare "::1" has no port to strip, and cutting at its last
// colon leaves ":", which matched no branch — the IPv6 literal was listed as
// allowed yet could never pass.
func loopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	// Accept any loopback address (127.0.0.0/8, ::1) rather than only the
	// 127.0.0.1 spelling the console is usually printed with.
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return strings.EqualFold(host, "localhost")
}

// loopbackOrigin reports whether an Origin header points at a loopback page,
// regardless of port. A bare or unparsable value (including "null") is not
// loopback.
func loopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return false
	}
	return loopbackHost(u.Host)
}

// firstKey returns the local key a client must present, or "" when the platform
// takes anonymous requests and no key is needed.
func firstKey(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	return keys[0]
}

func (c *console) handleState(w http.ResponseWriter, r *http.Request) {
	s := c.srv
	resp := stateResponse{
		Version:    s.version,
		Listen:     s.Addr(),
		Uptime:     time.Since(startedAt).Round(time.Second).String(),
		Sealer:     sealerName(s.vault),
		SessionDir: s.cfg.SessionDir,
		Limits:     s.cfg.Limits,
	}
	c.mu.Lock()
	if c.login != nil {
		cp := *c.login
		resp.Login = &cp
	}
	c.mu.Unlock()

	for _, route := range s.routes {
		p := route.cfg
		disabled, reason := s.routeState(route)
		hasKey, source := s.platformKeyState(p)
		row := platformState{
			Name: p.Name, Type: p.Type, BaseURL: p.BaseURL,
			IsWeb: p.IsWebSession(), Models: p.Models,
			Endpoint: "http://" + s.Addr() + "/p/" + p.Name + "/v1",
			Listen:   p.Listen, KeyHint: keyHint(p.Keys), Accounts: len(p.Accounts),
			ClientKey:     firstKey(p.Keys),
			AccountLabels: accountLabels(p),
			HasKey:        hasKey, KeySource: source,
			CanEditKey: !p.IsWebSession() && !p.Anonymous,
			Strategy:   p.Strategy, Enabled: !disabled, Status: "ready",
			Limits: platformLimits{
				MaxConcurrentStreams:  p.MaxConcurrentStreams,
				MaxConcurrentRequests: p.MaxConcurrentRequests,
				RPM:                   p.RPM,
				FirstByteTimeoutMS:    int64(p.FirstByteTimeout.D(0) / time.Millisecond),
			},
		}
		h := route.healthSnapshot()
		row.Health = &h
		row.AccountStats = route.accountStats(func(label string) string {
			for _, a := range p.Accounts {
				if a.Label == label {
					return s.accountKeySource(p, a)
				}
			}
			return "none"
		})
		row.Discovered = s.models.get(p.Name)
		var wb *workbuddy.Adapter
		if candidate, ok := route.adapter.(*workbuddy.Adapter); ok {
			wb = candidate
			row.LoginMode = wb.LoginModeName()
			if row.BaseURL == "" {
				row.BaseURL = wb.ResolvedBaseURL()
			}
		}
		if disabled {
			row.Status = "unconfigured"
			row.StatusMsg = reason
		}
		if p.IsWebSession() {
			if rec, ok := web.Known(p.Type); ok {
				loginURL, cookieDomains := rec.LoginURL, rec.CookieDomains
				if wb != nil {
					loginURL = wb.LoginStartURL()
					cookieDomains = wb.LoginCookieDomains()
				}
				row.Recipe = &recipeInfo{
					LoginURL: loginURL, CookieDomains: cookieDomains,
					CheckURL: rec.CheckURL, Required: rec.RequiredCookies,
				}
				if rec.Unimplemented != "" && row.Status == "ready" {
					row.Status = "unimplemented"
					row.StatusMsg = rec.Unimplemented
				}
			}
			if s.vault != nil {
				st := c.sessionStatus(p)
				row.Session = &st
			}
		}
		resp.Platforms = append(resp.Platforms, row)
	}
	resp.Auto = c.autoState()
	resp.Aliases = c.consoleModelAliases()
	writeJSON(w, http.StatusOK, resp)
}

// autoState builds the console view of the /auto/v1 route, including each
// candidate's static availability and current runtime health.
func (c *console) autoState() *autoState {
	s := c.srv
	cfg := s.cfg.Auto
	st := &autoState{
		Enabled:  s.auto != nil,
		Strategy: cfg.Strategy,
		Models:   []string{},
	}
	if s.auto == nil {
		return st
	}
	st.Endpoint = "http://" + s.Addr() + "/auto/v1"
	plain := s.auto.plainKeys()
	st.ClientKey = firstKey(plain)
	st.KeyHint = keyHint(plain)
	st.Models = s.autoAvailableModels()
	if st.Models == nil {
		st.Models = []string{}
	}
	for _, r := range s.auto.routes {
		row := autoPlatformState{Name: r.cfg.Name, Models: r.cfg.Models, Status: "ready"}
		if disabled, reason := s.routeState(r); disabled {
			row.Status = "unconfigured"
			row.Reason = reason
		} else if r.cfg.IsWebSession() {
			if rec, ok := web.Known(r.cfg.Type); ok && rec.Unimplemented != "" {
				row.Status = "unimplemented"
				row.Reason = rec.Unimplemented
			} else if s.vault != nil {
				sess := c.sessionStatus(r.cfg)
				if !sess.Present || !sess.Readable {
					row.Status = "needs_login"
					row.Reason = "需要先在控制台登录"
				} else if !sessionUsable(sess) {
					row.Status = "needs_login"
					row.Reason = "登录已过期，请重新登录"
				}
			}
		}
		if row.Status == "ready" {
			h := r.healthSnapshot()
			switch h.Status {
			case "cooling":
				row.Status = "cooling"
				row.Reason = "暂时冷却中，auto 会优先尝试其他平台"
			case "degraded":
				row.Status = "degraded"
			}
		}
		st.Platforms = append(st.Platforms, row)
	}
	return st
}

// sessionKeyFor picks the vault entry a platform's login is stored under: the
// account's ref when it names one, else the platform name.
func sessionKeyFor(p *config.Platform) string {
	if len(p.Accounts) == 1 && p.Accounts[0].SessionRef != "" {
		return p.Accounts[0].SessionRef
	}
	return p.Name
}

// sessionStatus merges the cookie view with the OAuth token view. WorkBuddy
// stores both under one vault key, and either credential can be the one that
// makes the platform usable.
func (c *console) sessionStatus(p *config.Platform) session.Status {
	key := sessionKeyFor(p)
	st := c.srv.vault.Status(key)
	if p.Type != "workbuddy" {
		return st
	}
	// The token only powers requests when the platform is actually configured
	// for OAuth + direct chat. Browser/ACP mode must be judged by its cookies.
	route := c.srv.byName[p.Name]
	if route == nil {
		return st
	}
	wb, ok := route.adapter.(*workbuddy.Adapter)
	if !ok || !wb.OAuthDirectEnabled() || !wb.HasOAuthToken(key) {
		return st
	}
	st.Present = true
	st.Readable = true
	st.OAuth = true
	return st
}

// sessionUsable reports whether a web login can serve a request. OAuth tokens
// are refreshable, so only their presence matters here.
func sessionUsable(st session.Status) bool {
	if !st.Present || !st.Readable {
		return false
	}
	if st.OAuth {
		return true
	}
	return st.CookieCount > 0 && st.Expired < st.CookieCount
}

func sealerName(v *session.Vault) string {
	if v == nil {
		return ""
	}
	return v.SealerName()
}

// keyHint shows just enough of a key to recognise it without printing a secret.
func keyHint(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	k := keys[0]
	if len(k) <= 8 {
		return "****"
	}
	return k[:4] + "…" + k[len(k)-4:]
}

func (c *console) handleLogs(w http.ResponseWriter, r *http.Request) {
	n := 300
	if v := r.URL.Query().Get("n"); v != "" {
		if parsed, err := parseInt(v); err == nil && parsed > 0 {
			n = parsed
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"records": c.srv.logbuf.Recent(n)})
}

// handleRequests serves the request log: GET lists the most recent proxied
// requests oldest-first, DELETE forgets them.
func (c *console) handleRequests(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodDelete:
		c.srv.reqlog.Clear()
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	case http.MethodGet:
		n := 200
		if v := r.URL.Query().Get("n"); v != "" {
			if parsed, err := parseInt(v); err == nil && parsed > 0 {
				n = parsed
			}
		}
		if n > 1000 {
			n = 1000
		}
		// ?source=persisted reads yesterday's requests back from
		// requests.jsonl; the default is the live in-memory ring.
		records := c.srv.reqlog.Recent(n)
		if r.URL.Query().Get("source") == "persisted" {
			records = c.srv.readRequestLog(n)
		}
		writeJSON(w, http.StatusOK, map[string]any{"records": records})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or DELETE required")
	}
}

func parseInt(s string) (int, error) {
	var n int
	_, err := fmt.Sscanf(s, "%d", &n)
	return n, err
}

// handleLogin starts the interactive login for a web platform.
//
// WorkBuddy normally uses its OAuth device flow: the default browser opens the
// authorization page and the handler polls for a token. Other web platforms,
// and WorkBuddy when OAuth is unavailable, use the dedicated Chromium launcher
// that captures cookies.
//
// It returns immediately either way: the browser window (or authorization page)
// is the progress indicator, and the console polls /api/state for the outcome.
// Blocking the HTTP call would tie the window's own request to a flow the user
// may take minutes to finish.
func (c *console) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	name := r.URL.Query().Get("platform")
	p := c.srv.cfg.PlatformByName(name)
	if p == nil {
		writeError(w, http.StatusNotFound, "unknown_platform", "no platform named "+name)
		return
	}
	if !p.IsWebSession() {
		writeError(w, http.StatusBadRequest, "not_web_platform", "this platform uses an API key, no login needed")
		return
	}
	if c.srv.vault == nil {
		writeError(w, http.StatusServiceUnavailable, "no_vault", "the session store is unavailable")
		return
	}
	recipe, ok := web.Known(p.Type)
	if !ok {
		writeError(w, http.StatusBadRequest, "no_recipe", "no login recipe for "+p.Type)
		return
	}

	// WorkBuddy's default login is the OAuth device flow. The recipe is still
	// needed for the browser fallback and for platforms that predate OAuth.
	route := c.srv.byName[p.Name]
	var wb *workbuddy.Adapter
	if route != nil {
		wb, _ = route.adapter.(*workbuddy.Adapter)
	}
	useOAuth := wb != nil && wb.OAuthLoginEnabled()
	loginCred := upstream.Credential{SessionRef: sessionKeyFor(p)}
	if route != nil {
		acct := config.Account{Label: p.Name, SessionRef: sessionKeyFor(p)}
		if len(p.Accounts) > 0 {
			acct = p.Accounts[0]
		}
		loginCred = c.srv.credentialFor(route, acct)
	}
	// The console shows one login per platform, so store the token under the
	// same key sessionStatus reads. A single account that names a SessionRef
	// already satisfies this; multiple accounts fall back to the platform name.
	loginCred.SessionRef = sessionKeyFor(p)

	c.mu.Lock()
	if c.login != nil && c.login.State == "running" {
		c.mu.Unlock()
		writeError(w, http.StatusConflict, "login_in_progress", "a login is already running in the browser window")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), loginTimeout+time.Minute)
	mode := "web"
	initial := "正在打开浏览器…"
	if useOAuth {
		mode = "oauth"
		initial = "正在联系 WorkBuddy 授权服务…"
	}
	prog := &loginProgress{
		Platform: p.Name, State: "running", Mode: mode, Message: initial,
		Started: time.Now(), cancel: cancel, capture: make(chan struct{}),
	}
	c.login = prog
	c.mu.Unlock()

	go func() {
		defer cancel()
		setMsg := func(msg string) {
			c.mu.Lock()
			if c.login == prog {
				prog.Message = msg
			}
			c.mu.Unlock()
			c.srv.log.Info("login", "platform", p.Name, "status", msg)
		}
		runBrowser := func() (*launcher.LoginResult, error) {
			// The dedicated adapter resolves the login origin from its realm, so
			// a global account opens www.workbuddy.ai rather than the mainland
			// site baked into the static recipe. Keep the recipe as the fallback
			// for platforms without a dedicated adapter (and for a CN realm,
			// where the resolved values are the CN ones anyway).
			startURL, domains := recipe.LoginURL, recipe.CookieDomains
			if wb != nil {
				if u := wb.LoginStartURL(); u != "" {
					startURL = u
				}
				if d := wb.LoginCookieDomains(); len(d) > 0 {
					domains = d
				}
			}
			return launcher.Do(ctx, c.srv.vault, launcher.LoginRequest{
				Platform: sessionKeyFor(p),
				Label:    p.Name,
				StartURL: startURL,
				Domains:  domains,
				CheckURL: recipe.CheckURL,
				Capture:  prog.capture,
				Timeout:  loginTimeout,
				OnStatus: setMsg,
			})
		}

		var (
			res     *launcher.LoginResult
			tok     *workbuddy.OAuthToken
			err     error
			oauthOK bool
		)
		if useOAuth {
			loginCtx, loginCancel := context.WithTimeout(ctx, loginTimeout)
			tok, err = wb.Login(loginCtx, loginCred, launcher.OpenURL, setMsg)
			loginCancel()
			switch {
			case err == nil:
				oauthOK = true
				res = &launcher.LoginResult{Browser: "OAuth"}
			case errors.Is(err, workbuddy.ErrOAuthUnavailable) && ctx.Err() == nil:
				setMsg("OAuth 服务不可用，改用浏览器登录…")
				c.mu.Lock()
				if c.login == prog {
					prog.Mode = "web"
				}
				c.mu.Unlock()
				res, err = runBrowser()
			}
		} else {
			res, err = runBrowser()
		}

		c.mu.Lock()
		now := time.Now()
		prog.Ended = &now
		if err != nil {
			prog.State = "failed"
			prog.Message = err.Error()
			switch {
			case errors.Is(err, context.Canceled):
				prog.Message = "登录已取消"
			case errors.Is(err, context.DeadlineExceeded):
				prog.Message = "登录超时，请重试"
			}
			c.srv.log.Error("login failed", "platform", p.Name, "err", err)
			c.mu.Unlock()
			return
		}
		prog.State = "done"
		prog.Browser = res.Browser
		prog.Cookies = res.Cookies
		if oauthOK && tok != nil {
			prog.Message = "WorkBuddy 授权成功，访问令牌已加密保存"
			ident := tok.Nickname
			if ident == "" {
				ident = tok.UID
			}
			if ident != "" {
				prog.Message += " · " + ident
			}
			c.srv.log.Info("login saved", "platform", p.Name, "mode", "oauth")
		} else {
			prog.Message = fmt.Sprintf("登录成功，已保存 %d 个 cookie", res.Cookies)
			c.srv.log.Info("login saved", "platform", p.Name, "cookies", res.Cookies)
		}
		c.mu.Unlock()

		// A fresh OAuth login identifies the account whose catalog should be
		// shown. Fetch it right away so the console lists real model ids instead
		// of leaving the user to find and press "刷新模型".
		if oauthOK && route != nil {
			go func() {
				mctx, mcancel := context.WithTimeout(context.Background(), 25*time.Second)
				defer mcancel()
				if _, merr := c.srv.refreshRouteModels(mctx, route); merr != nil {
					c.srv.log.Warn("models: post-login discovery failed", "platform", p.Name, "err", merr)
				}
			}()
		}
	}()
	// Snapshot under the lock: the goroutine mutates prog from this point on,
	// and handing the live struct to the JSON encoder would be a data race.
	c.mu.Lock()
	snap := *prog
	c.mu.Unlock()
	writeJSON(w, http.StatusAccepted, &snap)
}

// handleLoginCapture is the console's "save now" action: the user finished
// signing in, but the recipe has no CheckURL or its CheckURL is unreliable.
//
// It only signals the running flow; the launcher reads the cookie jar through
// the CDP connection it already owns, so there is no second browser session.
func (c *console) handleLoginCapture(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	c.mu.Lock()
	prog := c.login
	if prog == nil || prog.State != "running" {
		c.mu.Unlock()
		writeError(w, http.StatusConflict, "no_login", "no login is running")
		return
	}
	if prog.Mode == "oauth" {
		c.mu.Unlock()
		writeError(w, http.StatusConflict, "oauth_login", "OAuth 登录会自动完成，不需要保存 cookie")
		return
	}
	prog.requestCapture()
	snap := *prog
	c.mu.Unlock()
	writeJSON(w, http.StatusAccepted, &snap)
}

// handleLoginCancel aborts a running login and lets launcher.Do close and delete
// the scratch browser profile.
func (c *console) handleLoginCancel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	c.mu.Lock()
	prog := c.login
	if prog == nil || prog.State != "running" {
		c.mu.Unlock()
		writeError(w, http.StatusConflict, "no_login", "no login is running")
		return
	}
	prog.cancel()
	snap := *prog
	c.mu.Unlock()
	writeJSON(w, http.StatusAccepted, &snap)
}

// handleLoginDismiss clears the finished login card from the console.
func (c *console) handleLoginDismiss(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	c.mu.Lock()
	if c.login != nil && c.login.State == "running" {
		c.mu.Unlock()
		writeError(w, http.StatusConflict, "login_running", "cancel the running login first")
		return
	}
	c.login = nil
	c.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// loginProber is a web-session adapter that can cheaply test its saved login.
// Both the recipe-driven adapter and the native WorkBuddy ACP adapter implement
// it, so the console does not need to know which protocol a platform speaks.
type loginProber interface {
	Probe(ctx context.Context, cred upstream.Credential) error
}

// handleLoginProbe checks a saved web login against the platform's CheckURL.
//
// It is the cheap counterpart of /api/test: one GET to a page that only answers
// when the cookies are still valid, so a dead login is reported as "expired"
// instead of surfacing as a mysterious 502 on the next real request.
func (c *console) handleLoginProbe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	name := r.URL.Query().Get("platform")
	route := c.srv.byName[name]
	if route == nil {
		writeError(w, http.StatusNotFound, "unknown_platform", "no platform named "+name)
		return
	}
	prober, ok := route.adapter.(loginProber)
	if !ok {
		writeError(w, http.StatusBadRequest, "not_web_platform", "this platform uses an API key, use /api/test instead")
		return
	}
	accts := route.pool.Acquire()
	if len(accts) == 0 {
		writeError(w, http.StatusServiceUnavailable, "no_accounts", "no account is configured for this platform")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	started := time.Now()
	err := prober.Probe(ctx, c.srv.credentialFor(route, accts[0]))
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": err.Error(), "elapsed_ms": elapsed,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "message": "登录仍然有效", "elapsed_ms": elapsed,
	})
}

// handleLogout forgets a saved login.
func (c *console) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	name := r.URL.Query().Get("platform")
	p := c.srv.cfg.PlatformByName(name)
	if p == nil {
		writeError(w, http.StatusNotFound, "unknown_platform", "no platform named "+name)
		return
	}
	if c.srv.vault == nil {
		writeError(w, http.StatusServiceUnavailable, "no_vault", "the session store is unavailable")
		return
	}
	key := sessionKeyFor(p)
	var errs []error
	if p.Type == "workbuddy" {
		if err := c.srv.vault.DeleteSecret(key, workbuddy.SecretOAuth); err != nil {
			errs = append(errs, err)
		}
	}
	if err := c.srv.vault.Delete(key); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		writeError(w, http.StatusInternalServerError, "delete_failed", err.Error())
		return
	}
	c.srv.log.Info("login forgotten", "platform", p.Name, "oauth", p.Type == "workbuddy")
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// handleTest sends one small real request through a platform and reports exactly
// what happened.
//
// This is the console's most useful button: "does this platform work right now"
// is otherwise discovered by a failing client, and a 401 from a dead cookie looks
// identical to a gateway bug from the outside.
func (c *console) handleTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	name := r.URL.Query().Get("platform")
	model := r.URL.Query().Get("model")
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	started := time.Now()

	var (
		res       *upstream.Result
		usedName  string
		usedModel string
		err       error
	)
	if name == "auto" {
		if c.srv.auto == nil {
			writeError(w, http.StatusNotFound, "auto_disabled",
				"auto route is not enabled; set auto.enabled: true and auto.keys in config.yaml")
			return
		}
		req := testRequest(model)
		tgt := &routeTarget{auto: true, label: "auto", routes: c.srv.auto.routes}
		routes, terr := c.srv.targetRoutes(tgt, req)
		if terr != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": false, "error": terr.Error(), "elapsed_ms": time.Since(started).Milliseconds(),
			})
			return
		}
		var used *platformRoute
		res, used, err = c.srv.completeAcross(ctx, tgt, routes, req)
		usedName = routeLabel(used, "auto")
		usedModel = req.Model
	} else {
		route := c.srv.byName[name]
		if route == nil {
			writeError(w, http.StatusNotFound, "unknown_platform", "no platform named "+name)
			return
		}
		if model == "" && len(route.cfg.Models) > 0 {
			model = route.cfg.Models[0]
		}
		req := testRequest(model)
		tgt := &routeTarget{label: route.cfg.Name, routes: []*platformRoute{route}}
		var used *platformRoute
		res, used, err = c.srv.completeAcross(ctx, tgt, tgt.routes, req)
		usedName = routeLabel(used, route.cfg.Name)
		usedModel = req.Model
	}
	elapsed := time.Since(started)

	if err != nil {
		msg := err.Error()
		var unimplemented *web.UnimplementedError
		if errors.As(err, &unimplemented) {
			msg = "该平台暂不支持对话：" + unimplemented.Detail
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": msg, "elapsed_ms": elapsed.Milliseconds(),
			"platform": usedName, "model": usedModel,
		})
		return
	}
	var text string
	for _, it := range res.Items {
		if it.Kind == "message" {
			for _, part := range it.Content {
				text += part.Text
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "text": text, "finish": res.Finish,
		"usage": res.Usage, "elapsed_ms": elapsed.Milliseconds(),
		"platform": usedName, "model": usedModel,
	})
}
