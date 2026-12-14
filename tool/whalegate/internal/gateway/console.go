package gateway

import (
	"context"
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
	"whalegate/internal/upstream/web"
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
	State    string     `json:"state"` // running | done | failed
	Message  string     `json:"message"`
	Browser  string     `json:"browser,omitempty"`
	Cookies  int        `json:"cookies,omitempty"`
	Started  time.Time  `json:"started"`
	Ended    *time.Time `json:"ended,omitempty"`
	cancel   context.CancelFunc
}

// stateResponse is what the console window polls.
type stateResponse struct {
	Version    string          `json:"version"`
	Listen     string          `json:"listen"`
	Uptime     string          `json:"uptime"`
	Sealer     string          `json:"sealer"`
	SessionDir string          `json:"session_dir,omitempty"`
	Platforms  []platformState `json:"platforms"`
	Login      *loginProgress  `json:"login,omitempty"`
	Limits     config.Limits   `json:"limits"`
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

// newConsole builds the console API for a server.
func newConsole(s *Server) *console {
	return &console{srv: s}
}

// mount registers the console API on mux.
func (c *console) mount(mux *http.ServeMux) {
	mux.HandleFunc("/api/state", loopbackOnly(c.handleState))
	mux.HandleFunc("/api/logs", loopbackOnly(c.handleLogs))
	mux.HandleFunc("/api/requests", loopbackOnly(c.handleRequests))
	mux.HandleFunc("/api/keys", loopbackOnly(c.handleKeys))
	mux.HandleFunc("/api/tokens", loopbackOnly(c.handleTokens))
	mux.HandleFunc("/api/login", loopbackOnly(c.handleLogin))
	mux.HandleFunc("/api/logout", loopbackOnly(c.handleLogout))
	mux.HandleFunc("/api/test", loopbackOnly(c.handleTest))
}

// loopbackOnly rejects console requests that did not arrive on the loopback
// listener, and hardens the control surface against browser-driven attacks.
//
// A loopback listener is not enough on its own: any page open in the user's
// browser can reach 127.0.0.1, so a hostile site (or a DNS-rebinding host) could
// otherwise POST to /api/keys and swap the stored key. Two checks close that gap:
//
//   - any Origin the browser attaches must itself be loopback, and
//   - state-changing methods must carry the X-Whalegate: 1 header, which a plain
//     no-cors/text-plain cross-origin request cannot set without a CORS preflight
//     that this server never grants.
func loopbackOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !loopbackHost(r.Host) {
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

func lastColon(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == ':' {
			return i
		}
	}
	return -1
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
		}
		if disabled {
			row.Status = "unconfigured"
			row.StatusMsg = reason
		}
		if p.IsWebSession() {
			if rec, ok := web.Known(p.Type); ok {
				row.Recipe = &recipeInfo{
					LoginURL: rec.LoginURL, CookieDomains: rec.CookieDomains,
					CheckURL: rec.CheckURL, Required: rec.RequiredCookies,
				}
			}
			if s.vault != nil {
				key := sessionKeyFor(p)
				st := s.vault.Status(key)
				row.Session = &st
			}
		}
		resp.Platforms = append(resp.Platforms, row)
	}
	writeJSON(w, http.StatusOK, resp)
}

// sessionKeyFor picks the vault entry a platform's login is stored under: the
// account's ref when it names one, else the platform name.
func sessionKeyFor(p *config.Platform) string {
	if len(p.Accounts) == 1 && p.Accounts[0].SessionRef != "" {
		return p.Accounts[0].SessionRef
	}
	return p.Name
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
		writeJSON(w, http.StatusOK, map[string]any{"records": c.srv.reqlog.Recent(n)})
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
// It returns immediately: the browser window is the progress indicator, and the
// console polls /api/state for the outcome. Blocking the HTTP call would tie the
// window's own request to a flow the user may take minutes to finish.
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

	c.mu.Lock()
	if c.login != nil && c.login.State == "running" {
		c.mu.Unlock()
		writeError(w, http.StatusConflict, "login_in_progress", "a login is already running in the browser window")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	prog := &loginProgress{
		Platform: p.Name, State: "running", Message: "正在打开浏览器…",
		Started: time.Now(), cancel: cancel,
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
		res, err := launcher.Do(ctx, c.srv.vault, launcher.LoginRequest{
			Platform: sessionKeyFor(p),
			Label:    p.Name,
			StartURL: recipe.LoginURL,
			Domains:  recipe.CookieDomains,
			CheckURL: recipe.CheckURL,
			Timeout:  4 * time.Minute,
			OnStatus: setMsg,
		})
		c.mu.Lock()
		defer c.mu.Unlock()
		now := time.Now()
		prog.Ended = &now
		if err != nil {
			prog.State = "failed"
			prog.Message = err.Error()
			c.srv.log.Error("login failed", "platform", p.Name, "err", err)
			return
		}
		prog.State = "done"
		prog.Browser = res.Browser
		prog.Cookies = res.Cookies
		prog.Message = fmt.Sprintf("登录成功，已保存 %d 个 cookie", res.Cookies)
		c.srv.log.Info("login saved", "platform", p.Name, "cookies", res.Cookies)
	}()
	writeJSON(w, http.StatusAccepted, prog)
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
	if err := c.srv.vault.Delete(sessionKeyFor(p)); err != nil {
		writeError(w, http.StatusInternalServerError, "delete_failed", err.Error())
		return
	}
	c.srv.log.Info("login forgotten", "platform", p.Name)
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
	route := c.srv.byName[name]
	if route == nil {
		writeError(w, http.StatusNotFound, "unknown_platform", "no platform named "+name)
		return
	}
	model := r.URL.Query().Get("model")
	if model == "" && len(route.cfg.Models) > 0 {
		model = route.cfg.Models[0]
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()

	req := testRequest(model)
	started := time.Now()
	res, err := c.srv.completeWithFailover(ctx, route, req)
	elapsed := time.Since(started)

	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "error": err.Error(), "elapsed_ms": elapsed.Milliseconds(),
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
	})
}
