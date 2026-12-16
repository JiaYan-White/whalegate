package workbuddy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"whalegate/internal/ir"
	"whalegate/internal/session"
	"whalegate/internal/upstream"
)

// This file is the OAuth + direct Chat Completions path. It is deliberately
// additive: an account that only has the old cookie login keeps using ACP.

// OAuthLoginEnabled reports whether the console should start the OAuth device
// flow for this platform. Browser mode keeps the old cookie capture.
func (a *Adapter) OAuthLoginEnabled() bool {
	return a.Vault != nil && a.Doer != nil && normalizeLoginMode(a.LoginMode) == "oauth"
}

// HasOAuthToken reports whether a usable sealed OAuth token exists for a vault
// key. It validates the stored realm, so a CN token is not shown as authorized
// after the platform is switched to the international site.
func (a *Adapter) HasOAuthToken(sessionKey string) bool {
	if a.Vault == nil {
		return false
	}
	if strings.TrimSpace(sessionKey) == "" {
		sessionKey = a.Platform
	}
	_, err := a.loadOAuthToken(upstream.Credential{SessionRef: sessionKey})
	return err == nil
}

// LoginModeName reports the configured login flow ("oauth" or "web") without
// requiring a vault. The console uses it to word the login panel correctly.
func (a *Adapter) LoginModeName() string {
	return normalizeLoginMode(a.LoginMode)
}

// OAuthDirectEnabled reports whether this platform is configured for the OAuth
// + direct path, regardless of whether a token is currently stored. The console
// uses it to decide whether a sealed token should affect the status badge.
func (a *Adapter) OAuthDirectEnabled() bool {
	return a.OAuthLoginEnabled() && normalizeChatMode(a.ChatMode) == "direct"
}

// directEnabled reports whether this adapter may try OAuth + direct chat.
func (a *Adapter) directEnabled() bool {
	return a.OAuthDirectEnabled()
}

func (a *Adapter) realm() string {
	if normalizeRealm(a.Realm) == "global" {
		return "global"
	}
	return "cn"
}

func (a *Adapter) oauthBase() string {
	if b := strings.TrimRight(strings.TrimSpace(a.ChatBaseURL), "/"); b != "" {
		return b
	}
	if a.realm() == "global" {
		return oauthBaseGlobal
	}
	return oauthBaseCN
}

func (a *Adapter) oauthOrigin() string {
	if a.realm() == "global" {
		return oauthOriginGlobal
	}
	return oauthOriginCN
}

func (a *Adapter) chatUserAgent() string {
	if a.realm() == "global" {
		return chatUserAgentGlobal
	}
	return chatUserAgentCN
}

func (a *Adapter) oauthClient() *OAuthClient {
	return &OAuthClient{
		BaseURL: a.oauthBase(),
		Origin:  a.oauthOrigin(),
		Doer:    a.Doer,
	}
}

// secretKey is the vault entry shared by the cookie session and OAuth token.
// Keeping them under one key means "logout" and "login" have one target.
func (a *Adapter) secretKey(cred upstream.Credential) string {
	if cred.SessionRef != "" {
		return cred.SessionRef
	}
	return a.Platform
}

func (a *Adapter) loadOAuthToken(cred upstream.Credential) (*OAuthToken, error) {
	if a.Vault == nil {
		return nil, session.ErrNoSecret
	}
	raw, err := a.Vault.LoadSecret(a.secretKey(cred), SecretOAuth)
	if err != nil {
		return nil, err
	}
	var tok OAuthToken
	if err := json.Unmarshal([]byte(raw), &tok); err != nil {
		return nil, fmt.Errorf("workbuddy: parse stored oauth token: %w", err)
	}
	if tok.AccessToken == "" {
		return nil, fmt.Errorf("workbuddy: stored oauth token is empty")
	}
	if tok.Realm == "" {
		tok.Realm = a.realm()
	} else if tok.Realm != a.realm() {
		// A token issued for the other site is not accepted by this host. Treat
		// it as absent so the console asks for a fresh authorization instead of
		// sending a token that can only fail.
		return nil, session.ErrNoSecret
	}
	return &tok, nil
}

func (a *Adapter) saveOAuthToken(cred upstream.Credential, tok *OAuthToken) error {
	if a.Vault == nil {
		return errors.New("workbuddy: no vault available to store the oauth token")
	}
	raw, err := json.Marshal(tok)
	if err != nil {
		return err
	}
	return a.Vault.SaveSecret(a.secretKey(cred), SecretOAuth, string(raw))
}

// Login runs the OAuth device flow. open is the console's "open this URL in
// the default browser" callback; status receives human-readable progress.
func (a *Adapter) Login(ctx context.Context, cred upstream.Credential, open func(string) error, status func(string)) (*OAuthToken, error) {
	if !a.OAuthLoginEnabled() {
		return nil, ErrOAuthUnavailable
	}
	if status == nil {
		status = func(string) {}
	}
	client := a.oauthClient()
	state, authURL, err := client.Start(ctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrOAuthUnavailable, err)
	}
	status("正在打开浏览器完成 WorkBuddy 授权…")
	if err := open(authURL); err != nil {
		// No default browser: the console can still try its own Chromium
		// launcher, which captures cookies instead of an OAuth token.
		return nil, fmt.Errorf("%w: open authorization page: %v", ErrOAuthUnavailable, err)
	}
	status("请在浏览器中完成授权，完成后会自动返回")

	interval := a.OAuthPollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	var consecutive int
	for {
		tok, pending, perr := client.Poll(ctx, state)
		if perr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			consecutive++
			if consecutive >= 3 {
				return nil, perr
			}
		} else if pending {
			consecutive = 0
		} else if tok != nil {
			tok.Realm = a.realm()
			uid, enterpriseID, nickname, aerr := client.Account(ctx, state, tok.AccessToken)
			if aerr == nil {
				tok.UID = uid
				tok.EnterpriseID = enterpriseID
				tok.Nickname = nickname
			}
			if err := a.saveOAuthToken(cred, tok); err != nil {
				return nil, err
			}
			status("授权成功，访问令牌已加密保存")
			return tok, nil
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// ensureOAuth loads the token and refreshes it proactively when expiry is
// close. The refresh is serialized because WorkBuddy rotates refresh tokens:
// two concurrent exchanges would invalidate the whole chain.
func (a *Adapter) ensureOAuth(ctx context.Context, cred upstream.Credential) (*OAuthToken, error) {
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()
	tok, err := a.loadOAuthToken(cred)
	if err != nil {
		return nil, err
	}
	if !tok.needsRefresh(time.Now()) {
		return tok, nil
	}
	return a.refreshLocked(ctx, cred, tok, false)
}

// refreshAfterAuth is used after a 401: always exchange the refresh token,
// even if the rejected access token has not reached its recorded expiry.
func (a *Adapter) refreshAfterAuth(ctx context.Context, cred upstream.Credential, rejected *OAuthToken) (*OAuthToken, error) {
	a.tokenMu.Lock()
	defer a.tokenMu.Unlock()
	tok, err := a.loadOAuthToken(cred)
	if err != nil {
		return nil, err
	}
	if rejected != nil && tok.AccessToken != "" && tok.AccessToken != rejected.AccessToken {
		// Another request already rotated the token; use the new one.
		return tok, nil
	}
	return a.refreshLocked(ctx, cred, tok, true)
}

// refreshLocked exchanges tok.RefreshToken and persists the rotated pair.
// Callers must hold tokenMu.
func (a *Adapter) refreshLocked(ctx context.Context, cred upstream.Credential, tok *OAuthToken, force bool) (*OAuthToken, error) {
	if tok == nil || strings.TrimSpace(tok.RefreshToken) == "" {
		return nil, fmt.Errorf("%w: no refresh token", session.ErrExpired)
	}
	fresh, err := a.oauthClient().Refresh(ctx, tok)
	if err != nil {
		var oe *oauthError
		if errors.As(err, &oe) && oe.isSessionDead() {
			return nil, fmt.Errorf("%w: %v", session.ErrExpired, err)
		}
		// A failed proactive refresh should not break a request whose access
		// token is still valid. A force refresh has no such option: the server
		// just rejected that token.
		if !force && tok.ExpiresAt > time.Now().Unix() {
			return tok, nil
		}
		if tok.ExpiresAt > 0 && tok.ExpiresAt <= time.Now().Unix() {
			// The access token is already dead and refresh did not produce a new
			// one. Treat it as an expired login so the cookie/ACP fallback can
			// still serve the request.
			return nil, fmt.Errorf("%w: %v", session.ErrExpired, err)
		}
		return nil, err
	}
	if fresh.Realm == "" {
		fresh.Realm = tok.Realm
	}
	if fresh.UID == "" {
		fresh.UID = tok.UID
	}
	if fresh.EnterpriseID == "" {
		fresh.EnterpriseID = tok.EnterpriseID
	}
	if fresh.Nickname == "" {
		fresh.Nickname = tok.Nickname
	}
	if fresh.Domain == "" {
		fresh.Domain = tok.Domain
	}
	if err := a.saveOAuthToken(cred, fresh); err != nil {
		return nil, err
	}
	return fresh, nil
}

// runDirect performs one Chat Completions turn, retrying once after a token
// refresh when the upstream rejects the bearer token.
func (a *Adapter) runDirect(ctx context.Context, req *ir.Request, cred upstream.Credential, emit func(*ir.Event) error) (*upstream.Result, error) {
	fresh, err := a.ensureOAuth(ctx, cred)
	if err != nil {
		return nil, err
	}
	headers := a.directHeaders(fresh)
	res, err := a.callDirect(ctx, req, fresh, headers, emit)
	if err == nil {
		return res, nil
	}
	if !isDirectAuthError(err) {
		return res, err
	}
	rotated, rerr := a.refreshAfterAuth(ctx, cred, fresh)
	if rerr != nil {
		return res, fmt.Errorf("%w: %v", session.ErrExpired, err)
	}
	res, err = a.callDirect(ctx, req, rotated, a.directHeaders(rotated), emit)
	if err != nil && isDirectAuthError(err) {
		return res, fmt.Errorf("%w: %v", session.ErrExpired, err)
	}
	return res, err
}

// defaultSystemPrompt satisfies WorkBuddy's "first message must be a system
// prompt" check without changing the client's actual instructions.
const defaultSystemPrompt = "You are a helpful assistant."

// startsWithSystem reports whether the first chat-encoded message is already a
// system/developer turn. Instructions and system items both encode as system.
func startsWithSystem(input []ir.Item) bool {
	for _, it := range input {
		if it.Kind != ir.KindMessage {
			continue
		}
		return it.Role == ir.RoleSystem || it.Role == ir.RoleDeveloper
	}
	return false
}

func (a *Adapter) callDirect(ctx context.Context, req *ir.Request, tok *OAuthToken, headers map[string]string, emit func(*ir.Event) error) (*upstream.Result, error) {
	res, err := a.callDirectAt(ctx, req, tok, headers, emit, "/v2/chat/completions")
	if err != nil && isChannelVerificationError(err) {
		// Some accounts are only routed through the console channel. WorkBuddy's
		// own client retries these two verification codes on the older path.
		return a.callDirectAt(ctx, req, tok, headers, emit, "/console/chat/completions")
	}
	return res, err
}

func (a *Adapter) callDirectAt(ctx context.Context, req *ir.Request, tok *OAuthToken, headers map[string]string, emit func(*ir.Event) error, path string) (*upstream.Result, error) {
	ca := &upstream.ChatAdapter{
		BaseURL:    a.oauthBase(),
		Doer:       a.Doer,
		Path:       path,
		ModelsPath: a.modelsPath(tok),
		AuthHeader: "Authorization",
		AuthScheme: "Bearer ",
	}
	// Resolve the proxy placeholders the same way the ACP path does, without
	// mutating the caller's request.
	r := *req
	r.Model = a.model(req)
	// WorkBuddy rejects a request whose first chat message is not a system
	// prompt (code 11128). Most OpenAI clients omit one, so inject a neutral
	// prefix only when the client did not provide its own system/developer turn.
	if r.Instructions == "" && !startsWithSystem(r.Input) {
		r.Instructions = defaultSystemPrompt
	}
	cred := upstream.Credential{APIKey: tok.AccessToken, ExtraHeaders: headers}
	// WorkBuddy rejects non-streaming chat requests with code 11101
	// ("Non-stream chat request is currently not supported"). Always ask it for
	// SSE; a non-stream client simply gets the accumulated Result because emit
	// is nil and ChatAdapter.Stream still fills Items/Usage/Finish.
	return ca.Stream(ctx, &r, cred, emit)
}

// isChannelVerificationError reports the two upstream codes that mean "this
// token must use the console channel". A 200-stream failure never matches
// because the code is carried in a non-2xx body.
func isChannelVerificationError(err error) bool {
	var ue *upstream.UpstreamError
	if !errors.As(err, &ue) || ue.Body == "" {
		return false
	}
	return strings.Contains(ue.Body, "11128") || strings.Contains(ue.Body, "11-128")
}

// directHeaders builds the official desktop client's header set. It is derived
// from observed WorkBuddy traffic: the attribution and session headers are
// harmless for the API but are part of what makes the request look normal.
func (a *Adapter) directHeaders(tok *OAuthToken) map[string]string {
	h := map[string]string{}
	for k, v := range a.Headers {
		lower := strings.ToLower(strings.TrimSpace(k))
		// Never let ACP cookie/login configuration leak into the bearer path.
		if strings.HasPrefix(lower, "x-whalegate-") || lower == "cookie" || lower == "authorization" ||
			lower == "host" || lower == "content-length" || lower == "accept-encoding" {
			continue
		}
		h[k] = v
	}
	origin := a.oauthOrigin()
	h["Origin"] = origin
	h["Referer"] = origin + "/"
	h["User-Agent"] = a.chatUserAgent()
	h["X-Requested-With"] = "XMLHttpRequest"
	h["X-CodeBuddy-Request"] = "1"
	h["X-Agent-Purpose"] = "conversation"
	h["X-IDE-Name"] = "WorkBuddy"
	h["X-IDE-Type"] = "WorkBuddy"
	h["X-IDE-Version"] = chatClientVersion
	h["X-Product"] = "WorkBuddy"

	if a.realm() == "global" {
		h["Accept-Language"] = "en-US"
		h["X-No-Enterprise-Id"] = "1"
		h["X-Domain"] = "www.workbuddy.ai"
	} else {
		h["Accept-Language"] = "zh-CN"
		if tok.UID != "" {
			h["X-User-Id"] = tok.UID
		} else {
			h["X-No-User-Id"] = "1"
		}
		if tok.EnterpriseID != "" {
			h["X-Enterprise-Id"] = tok.EnterpriseID
		} else {
			h["X-No-Enterprise-Id"] = "1"
		}
		if tok.Domain != "" {
			h["X-Domain"] = tok.Domain
		} else {
			h["X-No-Department-Info"] = "1"
		}
	}
	if tok.UID != "" {
		h["X-Machine-ID"] = deriveAccountStableID(tok.UID, "machine")
		h["X-Session-ID"] = deriveAccountStableID(tok.UID, "session")
	}

	convReqID := newRequestID()
	messageID := newRequestID()
	h["X-Conversation-Request-ID"] = convReqID
	h["X-Conversation-Message-ID"] = messageID
	h["X-Request-ID"] = messageID
	h["X-Root-Request-ID"] = convReqID
	h["X-Trace-ID"] = convReqID
	h["X-B3-TraceId"] = convReqID
	h["X-B3-SpanId"] = messageID[:16]
	h["X-B3-Sampled"] = "1"
	return h
}

// deriveAccountStableID produces a stable, account-specific identifier. The
// upstream sees one virtual device per account instead of a fresh random one
// on every restart.
func deriveAccountStableID(uid, purpose string) string {
	sum := sha256.Sum256([]byte("whalegate:" + purpose + ":" + uid))
	return hex.EncodeToString(sum[:18])
}

// modelsPath is the account's model directory, the same endpoint the official
// web client uses for both the global and mainland sites:
//
//	GET /console/enterprises/{enterpriseId|personal}/models
//
// The response carries {models:[...],agents:[{name:"cli",models:[...]}]}; the
// CLI agent's list is the set that can actually serve chat turns. Enterprise
// accounts name their tenant, personal accounts use the literal "personal".
func (a *Adapter) modelsPath(tok *OAuthToken) string {
	enterprise := "personal"
	if tok != nil {
		if id := strings.TrimSpace(tok.EnterpriseID); id != "" {
			enterprise = url.PathEscape(id)
		}
	}
	return "/console/enterprises/" + enterprise + "/models"
}

// probeOAuth validates the bearer token with a lightweight model-list request.
func (a *Adapter) probeOAuth(ctx context.Context, cred upstream.Credential) error {
	tok, err := a.ensureOAuth(ctx, cred)
	if err != nil {
		return err
	}
	_, err = a.fetchModelIDs(ctx, tok, a.modelsPath(tok), a.directHeaders(tok))
	if err == nil {
		return nil
	}
	if isDirectAuthError(err) {
		return fmt.Errorf("%w: %v", session.ErrExpired, err)
	}
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) && (ue.Status == 404 || ue.Status == 405) {
		// The directory endpoint moved. That says nothing about the token, so
		// fall through to /v3/config before calling the login dead.
		_, verr := a.fetchModelIDs(ctx, tok, "/v3/config", a.v3Headers(tok))
		if verr == nil {
			return nil
		}
		if isDirectAuthError(verr) {
			return fmt.Errorf("%w: %v", session.ErrExpired, verr)
		}
		// Both directory endpoints are absent: the token exists and was not
		// rejected, which is the best a read-only probe can establish.
		return nil
	}
	return err
}

// fetchModels discovers the chat model list through the enterprise endpoint,
// then /v3/config as a fallback. The two endpoints use different UA gates.
func (a *Adapter) fetchModels(ctx context.Context, tok *OAuthToken) ([]string, error) {
	ids, err := a.fetchModelIDs(ctx, tok, a.modelsPath(tok), a.directHeaders(tok))
	if err == nil && len(ids) > 0 {
		return ids, nil
	}
	firstErr := err
	v3, verr := a.fetchModelIDs(ctx, tok, "/v3/config", a.v3Headers(tok))
	if verr == nil && len(v3) > 0 {
		return v3, nil
	}
	if firstErr != nil {
		return nil, firstErr
	}
	if verr != nil {
		return nil, verr
	}
	return ids, nil
}

func (a *Adapter) v3Headers(tok *OAuthToken) map[string]string {
	h := a.directHeaders(tok)
	// /v3/config only accepts the three-part CLI shape. The rest of the chat
	// path uses the desktop shape, so this override is local to the probe.
	platformName := "WorkBuddy"
	if a.realm() == "global" {
		platformName = "WorkBuddy AI"
	}
	product := platformName + "/" + chatClientVersion
	h["User-Agent"] = product + " " + product + " CLI/2.63.2"
	return h
}

type modelEntry struct {
	ID              string   `json:"id"`
	Disabled        bool     `json:"disabled"`
	MaxOutputTokens int      `json:"maxOutputTokens"`
	Tags            []string `json:"tags"`
}

func (a *Adapter) fetchModelIDs(ctx context.Context, tok *OAuthToken, path string, headers map[string]string) ([]string, error) {
	h := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		h[k] = v
	}
	h["Authorization"] = "Bearer " + tok.AccessToken
	h["Accept"] = "application/json"
	status, header, data, err := a.doJSONAt(ctx, a.oauthBase()+path, httpMethodGet, h, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, upstream.NewStatusError(status, header.Get("Retry-After"), data)
	}
	return parseModelIDs(data)
}

// parseModelIDs accepts the three shapes the model endpoints have used:
// {data:{agents,models}}, {data:{models}}, and a bare array of ids/objects.
func parseModelIDs(data []byte) ([]string, error) {
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		// A bare ["id", ...] or [{"id":"..."}] list.
		if ids, ierr := parseBareModelList(data); ierr == nil {
			return ids, nil
		}
		return nil, fmt.Errorf("workbuddy: parse models: %w", err)
	}
	if env.Code != 0 {
		return nil, &oauthError{Code: env.Code, Msg: env.Msg, Body: string(data)}
	}
	payload := env.Data
	if len(payload) == 0 || string(payload) == "null" {
		payload = data
	}
	var doc struct {
		Agents []struct {
			Name   string   `json:"name"`
			Models []string `json:"models"`
		} `json:"agents"`
		Models []modelEntry `json:"models"`
	}
	if err := json.Unmarshal(payload, &doc); err != nil {
		if ids, ierr := parseBareModelList(payload); ierr == nil {
			return ids, nil
		}
		return nil, fmt.Errorf("workbuddy: parse models payload: %w", err)
	}
	var cliIDs []string
	for _, ag := range doc.Agents {
		if ag.Name == "cli" && len(ag.Models) > 0 {
			cliIDs = ag.Models
			break
		}
	}
	byID := make(map[string]modelEntry, len(doc.Models))
	for _, m := range doc.Models {
		byID[m.ID] = m
	}
	if len(cliIDs) > 0 {
		out := make([]string, 0, len(cliIDs))
		for _, id := range cliIDs {
			m, ok := byID[id]
			if !ok || m.Disabled || nonChatModel(m.ID, m.MaxOutputTokens, m.Tags) {
				continue
			}
			out = append(out, id)
		}
		return dedupe(out), nil
	}
	ids := make([]string, 0, len(doc.Models))
	for _, m := range doc.Models {
		if m.Disabled || nonChatModel(m.ID, m.MaxOutputTokens, m.Tags) {
			continue
		}
		ids = append(ids, m.ID)
	}
	return dedupe(ids), nil
}

// parseBareModelList handles endpoints that return a plain array instead of an
// envelope. Both string ids and model objects are accepted.
func parseBareModelList(data []byte) ([]string, error) {
	var ids []string
	if err := json.Unmarshal(data, &ids); err == nil {
		return filterModelIDs(ids), nil
	}
	var entries []modelEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, m := range entries {
		if m.Disabled || nonChatModel(m.ID, m.MaxOutputTokens, m.Tags) {
			continue
		}
		out = append(out, m.ID)
	}
	return dedupe(out), nil
}

func filterModelIDs(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" && !nonChatModel(id, 0, nil) {
			out = append(out, id)
		}
	}
	return dedupe(out)
}

func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// nonChatModel filters embedding/completion/image models that the chat
// endpoint rejects with code 11102.
func nonChatModel(id string, maxOutputTokens int, tags []string) bool {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, p := range [...]string{"nes-", "completion-", "codewise-"} {
		if strings.HasPrefix(id, p) {
			return true
		}
	}
	if maxOutputTokens > 0 && maxOutputTokens <= 256 {
		return true
	}
	for _, t := range tags {
		if t == "text-to-image" {
			return true
		}
	}
	return false
}

func (a *Adapter) doJSONAt(ctx context.Context, fullURL, method string, headers map[string]string, body []byte) (int, fhttp.Header, []byte, error) {
	var rdr *strings.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	var req *fhttp.Request
	var err error
	if rdr != nil {
		req, err = fhttp.NewRequestWithContext(ctx, method, fullURL, rdr)
	} else {
		req, err = fhttp.NewRequestWithContext(ctx, method, fullURL, nil)
	}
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

// isDirectAuthError distinguishes "the bearer token is rejected" from a
// content/risk restriction that happens to use 403.
func isDirectAuthError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, session.ErrExpired) {
		return true
	}
	var oe *oauthError
	if errors.As(err, &oe) {
		// The model directory answers with a business envelope on HTTP 200, so
		// Status alone is not enough to spot a rejected token.
		if oe.Status == 401 || oe.Status == 403 {
			return true
		}
		return oe.Code == 401 || oe.Code == 403 || oe.isSessionDead()
	}
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) {
		if ue.Status == 401 {
			return true
		}
		if ue.Status == 403 && !strings.Contains(ue.Body, "11140") {
			return true
		}
	}
	return false
}

// hasCookies reports whether a cookie login is still available for fallback.
func (a *Adapter) hasCookies(cred upstream.Credential) bool {
	_, _, err := a.credentialCookies(cred)
	return err == nil
}

func configValue(headers map[string]string, name string) string {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func normalizeRealm(v string) string {
	if strings.EqualFold(strings.TrimSpace(v), "cn") {
		return "cn"
	}
	return "global"
}

func normalizeLoginMode(v string) string {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "browser", "web", "cookie", "acp":
		return "browser"
	default:
		return "oauth"
	}
}

func normalizeChatMode(v string) string {
	if strings.EqualFold(strings.TrimSpace(v), "acp") {
		return "acp"
	}
	return "direct"
}
