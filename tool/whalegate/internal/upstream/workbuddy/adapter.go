// Package workbuddy drives WorkBuddy through the user's own account.
//
// The default path is the official client's OAuth device flow plus the direct
// Chat Completions endpoint: the console opens the authorization page, receives
// an access/refresh token pair, seals it in the vault, and sends standard
// OpenAI Chat requests with the desktop client's headers.
//
// The older web path is still supported. WorkBuddy's web app is an ACP (Agent
// Client Protocol) client: it creates a conversation, receives an ACP endpoint
// plus a short-lived bearer token, and bootstraps the turn with a JSON-RPC
// batch over POST that answers as Server-Sent Events. That flow reproduces the
// browser with cookies the user already obtained by signing in normally, and
// serves as a fallback when only a cookie login exists.
//
// Legality note: WorkBuddy's terms govern automated access to its endpoints.
// This adapter ships no credentials and no login bypass; the user authorizes
// their own account and accepts the risk of using it this way.
package workbuddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"whalegate/internal/ir"
	"whalegate/internal/session"
	"whalegate/internal/upstream"
	"whalegate/internal/upstream/web"
)

// Adapter is the WorkBuddy upstream.
type Adapter struct {
	// BaseURL is the web origin, e.g. https://www.workbuddy.ai. It is used by
	// the ACP fallback, whose console endpoints live on the web host. When it is
	// empty, the realm selects the official host (international .ai by default).
	BaseURL string
	// ChatBaseURL is the OAuth and Chat Completions origin. It defaults to the
	// official international host (www.workbuddy.ai) or the CN CLI endpoint.
	ChatBaseURL string
	// Realm is "global" or "cn". It decides the login/chat origin and the
	// client brand sent upstream.
	Realm string
	// LoginMode is "oauth" (default) or "browser". Browser mode restores the
	// cookie-capture + ACP flow.
	LoginMode string
	// ChatMode is "direct" (default) or "acp". ACP mode forces the old flow
	// even when an OAuth token is stored.
	ChatMode string
	// Platform is the config platform name; it is the default vault key.
	Platform string
	Doer     upstream.HTTPDoer
	Vault    *session.Vault
	Headers  map[string]string

	// ProjectID, when set, is attached to conversation creation. WorkBuddy's
	// personal space works without one; a team/enterprise workspace needs the
	// project it should file the conversation under.
	ProjectID string
	// DefaultModel is used when the client asks for the generic placeholder.
	DefaultModel string

	// tokenMu serializes refresh. WorkBuddy rotates the refresh token, so two
	// concurrent refreshes using the same one would break the login.
	tokenMu sync.Mutex
	// OAuthPollInterval is the delay between token polls. Tests shorten it.
	OAuthPollInterval time.Duration
}

// NewAdapter builds a WorkBuddy adapter.
func NewAdapter(platform, baseURL string, doer upstream.HTTPDoer, vault *session.Vault, headers map[string]string, projectID, defaultModel string) *Adapter {
	return &Adapter{
		Platform:     platform,
		BaseURL:      baseURL,
		Doer:         doer,
		Vault:        vault,
		Headers:      headers,
		ProjectID:    projectID,
		DefaultModel: defaultModel,
		Realm:        normalizeRealm(configValue(headers, "X-Whalegate-Realm")),
		LoginMode:    normalizeLoginMode(configValue(headers, "X-Whalegate-Login")),
		ChatMode:     normalizeChatMode(configValue(headers, "X-Whalegate-Chat")),
		ChatBaseURL:  strings.TrimRight(configValue(headers, "X-Whalegate-Chat-Base"), "/"),
	}
}

// Name identifies the adapter in logs.
func (a *Adapter) Name() string { return "workbuddy" }

// Official web origins. The international site is the default; mainland
// accounts opt into the CodeBuddy host with X-Whalegate-Realm: cn.
const (
	defaultBaseURLGlobal = "https://www.workbuddy.ai"
	defaultBaseURLCN     = "https://www.workbuddy.cn"
)

// defaultModel is used only when a client omits the model (or sends a gateway
// placeholder such as "default"). WorkBuddy's catalog is account-specific and
// changes over time; "auto" is the one entry its model directory always
// exposes, so it is the safest fallback. A concrete model can still be pinned
// with X-Whalegate-Model or requested by name.
const defaultModel = "auto"

// ErrNotLoggedIn is the shared web-session sentinel. The gateway already maps
// it to the console's "needs login" state, so WorkBuddy reuses it rather than
// growing a second shape for the same condition.
var ErrNotLoggedIn = web.ErrNotLoggedIn

// credentialCookies resolves the cookie header for one account.
func (a *Adapter) credentialCookies(cred upstream.Credential) (string, *session.Session, error) {
	if cred.Cookie != "" {
		return cred.Cookie, nil, nil
	}
	if a.Vault == nil {
		return "", nil, ErrNotLoggedIn
	}
	key := cred.SessionRef
	if key == "" {
		key = a.Platform
	}
	header, sess, err := a.Vault.CookieHeader(key)
	if err != nil {
		if errors.Is(err, session.ErrNoSession) || errors.Is(err, session.ErrEmptySession) {
			return "", nil, ErrNotLoggedIn
		}
		return "", nil, err
	}
	return header, sess, nil
}

// base returns the normalized origin.
func (a *Adapter) base() string {
	base := strings.TrimRight(strings.TrimSpace(a.BaseURL), "/")
	if base != "" {
		return base
	}
	if a.realm() == "global" {
		return defaultBaseURLGlobal
	}
	return defaultBaseURLCN
}

// ResolvedBaseURL is the web origin actually used when the config omitted
// base_url. The console uses it instead of showing an empty upstream address.
func (a *Adapter) ResolvedBaseURL() string { return a.base() }

// LoginStartURL is the page the cookie fallback opens. It follows the selected
// realm, so a global account is never sent to the mainland app.
func (a *Adapter) LoginStartURL() string { return a.base() + "/app" }

// LoginCookieDomains is the registrable domain the cookie fallback should keep.
// The browser session for www.workbuddy.ai stores cookies on workbuddy.ai.
func (a *Adapter) LoginCookieDomains() []string {
	u, err := url.Parse(a.base())
	if err != nil || u.Hostname() == "" {
		return nil
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if host == "" {
		return nil
	}
	return []string{host}
}

// staticHeaders are the browser headers replayed on every WorkBuddy API call.
// Internal X-Whalegate-* keys are configuration for the adapter, never sent.
func (a *Adapter) staticHeaders() map[string]string {
	h := map[string]string{
		"Referer": a.base() + "/app",
		"Origin":  a.base(),
	}
	for k, v := range a.Headers {
		if strings.HasPrefix(strings.ToLower(k), "x-whalegate-") {
			continue
		}
		h[k] = v
	}
	return h
}

// apiHeaders builds headers for the console API (cookie authenticated).
func (a *Adapter) apiHeaders(cookie string, sess *session.Session) map[string]string {
	h := a.staticHeaders()
	h["Cookie"] = cookie
	ua := ""
	if sess != nil {
		ua = sess.UserAgent
	}
	if ua == "" {
		ua = defaultUserAgent
	}
	h["User-Agent"] = ua
	h["Accept"] = "application/json"
	h["Content-Type"] = "application/json"
	h["X-Request-ID"] = newRequestID()
	return h
}

// defaultUserAgent is replayed when the login recorded none.
const defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36"

// model resolves the placeholder model ids a proxy client may send.
func (a *Adapter) model(req *ir.Request) string {
	m := strings.TrimSpace(req.Model)
	switch strings.ToLower(m) {
	case "", "auto", "default", "workbuddy-default":
		if a.DefaultModel != "" {
			return a.DefaultModel
		}
		return defaultModel
	}
	return m
}

// Stream runs one turn and emits IR events as the upstream stream arrives.
func (a *Adapter) Stream(ctx context.Context, req *ir.Request, cred upstream.Credential, emit func(*ir.Event) error) (*upstream.Result, error) {
	return a.run(ctx, req, cred, true, emit)
}

// Complete runs one turn without forwarding delta events.
func (a *Adapter) Complete(ctx context.Context, req *ir.Request, cred upstream.Credential) (*upstream.Result, error) {
	return a.run(ctx, req, cred, false, nil)
}

// Models lists the account's chat models when an OAuth token exists. The ACP
// path has no remote list, so a cookie-only account keeps returning nil and the
// console's configured list stays authoritative.
func (a *Adapter) Models(ctx context.Context, cred upstream.Credential) ([]string, error) {
	if !a.directEnabled() {
		return nil, nil
	}
	tok, err := a.loadOAuthToken(cred)
	if err != nil {
		if errors.Is(err, session.ErrNoSecret) {
			return nil, nil
		}
		return nil, err
	}
	ids, err := a.fetchModels(ctx, tok)
	if err == nil {
		return ids, nil
	}
	if isDirectAuthError(err) {
		fresh, rerr := a.refreshAfterAuth(ctx, cred, tok)
		if rerr == nil {
			return a.fetchModels(ctx, fresh)
		}
	}
	return nil, err
}

// run sends the turn through the direct Chat Completions API when an OAuth
// token is available, and falls back to ACP when the account only has a cookie
// login. A direct 401 is refreshed once before that fallback: token expiry is
// the common case and should not force the slower ACP path.
func (a *Adapter) run(ctx context.Context, req *ir.Request, cred upstream.Credential, stream bool, emit func(*ir.Event) error) (*upstream.Result, error) {
	if a.directEnabled() {
		_, err := a.loadOAuthToken(cred)
		switch {
		case err == nil:
			emitted := false
			wrapped := emit
			if emit != nil {
				wrapped = func(ev *ir.Event) error {
					emitted = true
					return emit(ev)
				}
			}
			res, derr := a.runDirect(ctx, req, cred, wrapped)
			if derr == nil {
				return res, nil
			}
			if !isDirectAuthError(derr) {
				return res, derr
			}
			if emitted || !a.hasCookies(cred) {
				return res, derr
			}
			// No event has reached the client yet, and a cookie session exists:
			// replay the turn through ACP. If ACP is not logged in either, the
			// direct auth error is the more useful one to show.
			acpRes, acpErr := a.runACP(ctx, req, cred, emit)
			if acpErr == nil {
				return acpRes, nil
			}
			if errors.Is(acpErr, ErrNotLoggedIn) {
				return res, derr
			}
			return acpRes, fmt.Errorf("workbuddy: direct request failed: %v; ACP fallback failed: %w", derr, acpErr)
		case errors.Is(err, session.ErrNoSecret):
			// No OAuth token: an existing cookie login keeps working.
		default:
			return nil, err
		}
	}
	return a.runACP(ctx, req, cred, emit)
}

// runACP creates a conversation, bootstraps the ACP turn and consumes the SSE
// stream until the prompt response arrives.
func (a *Adapter) runACP(ctx context.Context, req *ir.Request, cred upstream.Credential, emit func(*ir.Event) error) (*upstream.Result, error) {
	prompt := promptText(req)
	if prompt == "" {
		return nil, errors.New("workbuddy: the request has no text content")
	}
	cookies, sess, err := a.credentialCookies(cred)
	if err != nil {
		return nil, err
	}

	conv, err := a.createConversation(ctx, cookies, sess, req, prompt)
	if err != nil {
		return nil, err
	}
	sid := conv.SessionID
	if sid == "" {
		sid = conv.ID
	}
	if sid == "" || conv.Link == "" || conv.Token == "" {
		return nil, errors.New("workbuddy: conversation session is incomplete")
	}

	inv := &acpInvocation{
		adapter: a,
		cookies: cookies,
		sess:    sess,
		link:    normalizeLink(conv.Link),
		token:   conv.Token,
		session: sid,
		cwd:     conv.Cwd,
		model:   a.model(req),
		emit:    emit,
		res:     &upstream.Result{Finish: ir.FinishStop},
	}
	if inv.cwd == "" {
		inv.cwd = "/workspace"
	}
	if err := inv.bootstrap(ctx, prompt); err != nil {
		return inv.res, err
	}
	inv.finishResult()
	return inv.res, nil
}

// conversation is the credential bundle a WorkBuddy turn needs.
type conversation struct {
	ID        string
	SessionID string
	Link      string
	Token     string
	Cwd       string
}

// createConversation opens a conversation and returns its ACP credentials.
func (a *Adapter) createConversation(ctx context.Context, cookies string, sess *session.Session, req *ir.Request, prompt string) (*conversation, error) {
	body := map[string]any{
		"prompt": truncateRunes(prompt, 100),
		"model":  a.model(req),
		"plugins": []map[string]string{{
			"name": "weixinpay", "marketplace": "codebuddy-builtin",
		}},
	}
	if a.ProjectID != "" {
		body["project_id"] = a.ProjectID
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	status, header, data, err := a.doJSON(ctx, "POST", "/console/as/conversations/", a.apiHeaders(cookies, sess), payload)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, classifyStatus(status, header.Get("Retry-After"), data)
	}
	var doc struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			ID        string          `json:"id"`
			Session   json.RawMessage `json:"session"`
			SessionID string          `json:"sessionId"`
			Link      string          `json:"link"`
			Token     string          `json:"token"`
			Cwd       string          `json:"cwd"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("workbuddy: parse conversation: %w", err)
	}
	if doc.Code != 0 {
		return nil, fmt.Errorf("workbuddy: create conversation failed: %s", firstNonEmpty(doc.Msg, fmt.Sprintf("code %d", doc.Code)))
	}
	conv := &conversation{
		ID: doc.Data.ID, SessionID: doc.Data.SessionID,
		Link: doc.Data.Link, Token: doc.Data.Token, Cwd: doc.Data.Cwd,
	}
	if len(doc.Data.Session) > 0 && string(doc.Data.Session) != "null" {
		var sc sessionCredentials
		if err := json.Unmarshal(doc.Data.Session, &sc); err == nil {
			if sc.SessionID != "" {
				conv.SessionID = sc.SessionID
			}
			if sc.Link != "" {
				conv.Link = sc.Link
			}
			if sc.Token != "" {
				conv.Token = sc.Token
			}
			if sc.Cwd != "" {
				conv.Cwd = sc.Cwd
			}
		}
	}
	if conv.Link == "" || conv.Token == "" {
		if conv.ID == "" {
			return nil, errors.New("workbuddy: conversation id is missing")
		}
		sc, err := a.fetchSession(ctx, cookies, sess, conv.ID)
		if err != nil {
			return nil, err
		}
		conv.SessionID, conv.Link, conv.Token, conv.Cwd = sc.SessionID, sc.Link, sc.Token, sc.Cwd
	}
	return conv, nil
}

// sessionCredentials is the /session shape: either nested in a create reply or
// returned directly by GET /console/as/conversations/<id>/session.
type sessionCredentials struct {
	SessionID string `json:"sessionId"`
	Link      string `json:"link"`
	Token     string `json:"token"`
	Cwd       string `json:"cwd"`
	SandboxID string `json:"sandboxId"`
	ExpireAt  int64  `json:"expireAt"`
}

// fetchSession asks WorkBuddy for the ACP credentials of an existing
// conversation.
func (a *Adapter) fetchSession(ctx context.Context, cookies string, sess *session.Session, id string) (*sessionCredentials, error) {
	path := "/console/as/conversations/" + url.PathEscape(id) + "/session"
	status, header, data, err := a.doJSON(ctx, "GET", path, a.apiHeaders(cookies, sess), nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, classifyStatus(status, header.Get("Retry-After"), data)
	}
	var doc struct {
		Code int                `json:"code"`
		Msg  string             `json:"msg"`
		Data sessionCredentials `json:"data"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("workbuddy: parse session: %w", err)
	}
	if doc.Code != 0 {
		return nil, fmt.Errorf("workbuddy: session failed: %s", firstNonEmpty(doc.Msg, fmt.Sprintf("code %d", doc.Code)))
	}
	return &doc.Data, nil
}

// Probe checks that the saved login still works. An OAuth token is preferred;
// when it is expired and a cookie login still exists, the ACP probe is tried
// before giving up.
func (a *Adapter) Probe(ctx context.Context, cred upstream.Credential) error {
	if a.directEnabled() {
		if _, err := a.loadOAuthToken(cred); err == nil {
			perr := a.probeOAuth(ctx, cred)
			if perr == nil {
				return nil
			}
			if !errors.Is(perr, session.ErrExpired) || !a.hasCookies(cred) {
				return perr
			}
			if acpErr := a.probeACP(ctx, cred); acpErr == nil {
				return nil
			}
			return perr
		}
	}
	return a.probeACP(ctx, cred)
}

// probeACP checks the cookie login against the conversation-list endpoint.
func (a *Adapter) probeACP(ctx context.Context, cred upstream.Credential) error {
	cookies, sess, err := a.credentialCookies(cred)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	status, header, data, err := a.doJSON(ctx, "GET", "/console/as/conversations/?page=1&size=1", a.apiHeaders(cookies, sess), nil)
	if err != nil {
		return err
	}
	if status == 401 || status == 403 {
		return fmt.Errorf("%w: probe returned %d", session.ErrExpired, status)
	}
	if status < 200 || status >= 300 {
		return classifyStatus(status, header.Get("Retry-After"), data)
	}
	var doc struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(data, &doc); err == nil && doc.Code != 0 {
		if doc.Code == 401 || doc.Code == 403 || strings.Contains(strings.ToLower(doc.Msg), "login") {
			return fmt.Errorf("%w: probe code %d", session.ErrExpired, doc.Code)
		}
	}
	return nil
}

// classifyStatus turns a non-2xx answer into an error the router can act on.
func classifyStatus(status int, retryAfter string, body []byte) error {
	snippet := strings.TrimSpace(string(body))
	if len(snippet) > 400 {
		snippet = snippet[:400]
	}
	err := upstream.NewStatusError(status, retryAfter, []byte(snippet))
	if status == 401 || status == 403 {
		return fmt.Errorf("%w: %w", session.ErrExpired, err)
	}
	return err
}

// doJSON sends one console-API request and buffers the reply.
func (a *Adapter) doJSON(ctx context.Context, method, path string, headers map[string]string, body []byte) (int, fhttp.Header, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, a.base()+path, rdr)
	if err != nil {
		return 0, nil, nil, &upstream.UpstreamError{Err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := a.Doer.Do(req)
	if err != nil {
		return 0, nil, nil, &upstream.UpstreamError{Err: err}
	}
	defer resp.Body.Close()
	data, err := upstream.ReadLimited(resp.Body, upstream.MaxResponseBody)
	if err != nil {
		return resp.StatusCode, resp.Header, nil, &upstream.UpstreamError{Status: resp.StatusCode, Err: err}
	}
	return resp.StatusCode, resp.Header, data, nil
}

// promptText flattens an IR turn into the single prompt WorkBuddy accepts.
//
// The proxy is stateless while WorkBuddy conversations are not, so the client's
// full transcript is replayed. Tool calls and reasoning are summarised rather
// than executed: WorkBuddy runs its own agent tools, it does not accept a
// caller-supplied tool schema.
func promptText(req *ir.Request) string {
	var b strings.Builder
	if req.Instructions != "" {
		b.WriteString(req.Instructions)
		b.WriteString("\n\n")
	}
	for _, it := range req.Input {
		switch it.Kind {
		case ir.KindMessage:
			text := partsText(it.Content)
			if text == "" {
				continue
			}
			fmt.Fprintf(&b, "%s: %s\n\n", roleLabel(it.Role), text)
		case ir.KindFunctionCall, ir.KindCustomToolCall:
			fmt.Fprintf(&b, "[tool call %s]\n\n", firstNonEmpty(it.Name, it.CallID))
		case ir.KindFunctionCallOutput, ir.KindCustomToolCallOutput:
			if it.Output != "" {
				fmt.Fprintf(&b, "[tool result]\n%s\n\n", it.Output)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

// partsText concatenates the textual content of message parts.
func partsText(parts []ir.Part) string {
	var b strings.Builder
	for _, p := range parts {
		switch p.Type {
		case ir.PartInputText, ir.PartOutputText, ir.PartSummaryText, ir.PartReasonText:
			if p.Text != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(p.Text)
			}
		case ir.PartRefusal:
			if p.Refusal != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(p.Refusal)
			}
		case ir.PartImage:
			if b.Len() > 0 {
				b.WriteString("\n")
			}
			b.WriteString("[image omitted]")
		}
	}
	return b.String()
}

func roleLabel(role ir.Role) string {
	switch role {
	case ir.RoleSystem:
		return "System"
	case ir.RoleDeveloper:
		return "Developer"
	case ir.RoleAssistant:
		return "Assistant"
	default:
		return "User"
	}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// normalizeLink forces https and trims the trailing slash. WorkBuddy returns
// plain http for sandbox endpoints behind its own TLS terminator.
func normalizeLink(link string) string {
	link = strings.TrimSpace(link)
	link = strings.TrimRight(link, "/")
	if strings.HasPrefix(link, "http://") {
		link = "https://" + strings.TrimPrefix(link, "http://")
	}
	return link
}
