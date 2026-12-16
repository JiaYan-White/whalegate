package workbuddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"whalegate/internal/upstream"
)

// WorkBuddy's official clients authenticate with a device-style OAuth flow:
// the client asks for a state, opens an auth URL, polls until the user finishes
// the login, and receives an access/refresh token pair. The same access token
// is then accepted by the Chat Completions endpoint.
//
// Everything here is derived from the public web/CLI protocol, not from a paid
// API contract. No credentials ship with this program; the user authorizes
// their own account in their own browser.

const (
	// oauthBaseCN is the login and chat origin for mainland WorkBuddy.
	oauthBaseCN = "https://copilot.tencent.com"
	// oauthBaseGlobal is the international counterpart.
	oauthBaseGlobal = "https://www.workbuddy.ai"
	// oauthOriginCN is what the official web client sends as Origin/Referer.
	oauthOriginCN = "https://www.codebuddy.cn"
	// oauthOriginGlobal matches the international web client.
	oauthOriginGlobal = "https://www.workbuddy.ai"

	// oauthUserAgent is the official CLI's user agent. The login endpoints gate
	// on it: a browser user agent is rejected or answered with the web flow.
	oauthUserAgent = "CLI/2.63.2 CodeBuddy/2.63.2"

	// chatUserAgent is the WorkBuddy desktop client's user agent. The chat path
	// expects this shape, and the global realm expects the "WorkBuddy AI" brand.
	chatUserAgentCN     = "WorkBuddy/5.11.3"
	chatUserAgentGlobal = "WorkBuddy AI/5.11.3"
	chatClientVersion   = "5.11.3"

	// SecretOAuth is the vault entry holding the sealed OAuth token bundle.
	SecretOAuth = "oauth"

	// tokenRefreshMargin refreshes a token a little before it actually expires,
	// so a request never races the deadline.
	tokenRefreshMargin = 5 * time.Minute
	// defaultPollInterval is how often Login checks the token endpoint.
	defaultPollInterval = 2 * time.Second
	// maxExpiresIn guards against a nonsensical expiresIn pushing ExpiresAt far
	// into the future and suppressing every later refresh.
	maxExpiresIn = 10 * 365 * 24 * time.Hour
)

// OAuthToken is the persisted credential bundle. It is marshalled into the
// vault, so no field may ever be logged or returned to the console.
type OAuthToken struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"`
	Domain       string `json:"domain,omitempty"`
	UID          string `json:"uid,omitempty"`
	EnterpriseID string `json:"enterprise_id,omitempty"`
	Nickname     string `json:"nickname,omitempty"`
	Realm        string `json:"realm,omitempty"`
}

// needsRefresh reports whether the access token is close enough to expiry to
// replace it. A token with no known expiry is used until the server rejects it.
func (t *OAuthToken) needsRefresh(now time.Time) bool {
	if t == nil || t.ExpiresAt <= 0 {
		return false
	}
	return now.Add(tokenRefreshMargin).Unix() >= t.ExpiresAt
}

// ErrOAuthUnavailable means the OAuth state endpoint could not be reached or
// refused the client. The console uses it to fall back to the cookie login.
var ErrOAuthUnavailable = errors.New("workbuddy: oauth login is unavailable")

// oauthError is a non-2xx or business-code failure from an OAuth endpoint.
type oauthError struct {
	Status int
	Code   int
	Msg    string
	Body   string
}

func (e *oauthError) Error() string {
	switch {
	case e.Code != 0 && e.Msg != "":
		return fmt.Sprintf("workbuddy oauth: upstream code %d: %s", e.Code, e.Msg)
	case e.Code != 0:
		return fmt.Sprintf("workbuddy oauth: upstream code %d", e.Code)
	case e.Status != 0:
		snippet := strings.TrimSpace(e.Body)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		if snippet == "" {
			return fmt.Sprintf("workbuddy oauth: upstream status %d", e.Status)
		}
		return fmt.Sprintf("workbuddy oauth: upstream status %d: %s", e.Status, snippet)
	default:
		return "workbuddy oauth: request failed"
	}
}

// isSessionDead reports WorkBuddy's "session dead" code. The refresh token is
// no longer usable and the user has to authorize again.
func (e *oauthError) isSessionDead() bool {
	return e != nil && e.Code == 12153
}

// OAuthClient speaks the four WorkBuddy OAuth endpoints.
type OAuthClient struct {
	BaseURL string
	Origin  string
	Doer    upstream.HTTPDoer
}

func (c *OAuthClient) base() string {
	b := strings.TrimRight(strings.TrimSpace(c.BaseURL), "/")
	if b == "" {
		b = oauthBaseCN
	}
	return b
}

func (c *OAuthClient) origin() string {
	o := strings.TrimRight(strings.TrimSpace(c.Origin), "/")
	if o == "" {
		o = oauthOriginCN
	}
	return o
}

// headers are the headers every login/refresh call carries.
func (c *OAuthClient) headers() map[string]string {
	origin := c.origin()
	return map[string]string{
		"Content-Type":     "application/json",
		"Accept":           "application/json, text/plain, */*",
		"X-Requested-With": "XMLHttpRequest",
		"Origin":           origin,
		"Referer":          origin + "/",
		"User-Agent":       oauthUserAgent,
	}
}

// Start asks for a login state and the URL the user must visit.
func (c *OAuthClient) Start(ctx context.Context) (state, authURL string, err error) {
	data, err := c.do(ctx, httpMethodPost, "/v2/plugin/auth/state?platform=CLI", "{}", nil)
	if err != nil {
		return "", "", err
	}
	var doc struct {
		State   string `json:"state"`
		AuthURL string `json:"authUrl"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", "", fmt.Errorf("workbuddy oauth: parse state: %w", err)
	}
	if doc.State == "" || doc.AuthURL == "" {
		return "", "", errors.New("workbuddy oauth: state response is missing state or authUrl")
	}
	if err := validateAuthURL(doc.AuthURL); err != nil {
		return "", "", err
	}
	return doc.State, doc.AuthURL, nil
}

// Poll checks the login once. pending means the user has not finished yet.
func (c *OAuthClient) Poll(ctx context.Context, state string) (tok *OAuthToken, pending bool, err error) {
	if state == "" {
		return nil, false, errors.New("workbuddy oauth: empty state")
	}
	data, err := c.do(ctx, httpMethodGet, "/v2/plugin/auth/token?state="+url.QueryEscape(state), "", nil)
	if err != nil {
		var oe *oauthError
		if errors.As(err, &oe) {
			if oe.Status == 0 || oe.Status >= 500 {
				// A transport failure or a broken upstream is not "not yet".
				return nil, false, err
			}
			// 4xx and a nonzero business code are how a pending login is
			// reported. Keep waiting; the console has its own timeout.
			if oe.Code != 0 || oe.Status >= 400 {
				return nil, true, nil
			}
		}
		return nil, false, err
	}
	var doc struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, false, fmt.Errorf("workbuddy oauth: parse token: %w", err)
	}
	if doc.AccessToken == "" {
		return nil, true, nil
	}
	return &OAuthToken{
		AccessToken:  doc.AccessToken,
		RefreshToken: doc.RefreshToken,
		ExpiresAt:    expiryFrom(doc.ExpiresIn),
		Domain:       doc.Domain,
	}, false, nil
}

// Account looks up the signed-in account's display identity. It is best effort:
// a login is already complete when the token exists.
func (c *OAuthClient) Account(ctx context.Context, state, accessToken string) (uid, enterpriseID, nickname string, err error) {
	if state == "" || accessToken == "" {
		return "", "", "", errors.New("workbuddy oauth: account lookup needs state and token")
	}
	h := c.headers()
	h["Authorization"] = "Bearer " + accessToken
	data, err := c.doWithHeaders(ctx, httpMethodGet,
		"/v2/plugin/login/account?state="+url.QueryEscape(state), "", h)
	if err != nil {
		return "", "", "", err
	}
	var doc struct {
		UID          string `json:"uid"`
		EnterpriseID string `json:"enterpriseId"`
		Nickname     string `json:"nickname"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", "", "", fmt.Errorf("workbuddy oauth: parse account: %w", err)
	}
	return doc.UID, doc.EnterpriseID, doc.Nickname, nil
}

// Refresh exchanges a refresh token for a new token pair. WorkBuddy rotates
// both tokens; the caller must persist the returned bundle.
func (c *OAuthClient) Refresh(ctx context.Context, tok *OAuthToken) (*OAuthToken, error) {
	if tok == nil || strings.TrimSpace(tok.RefreshToken) == "" {
		return nil, errors.New("workbuddy oauth: no refresh token")
	}
	h := c.headers()
	// The refresh token is a header on this endpoint, never a body or query
	// parameter. It also must not appear on any other request.
	h["X-Refresh-Token"] = tok.RefreshToken
	h["X-Auth-Refresh-Source"] = "plugin"
	if tok.EnterpriseID != "" {
		h["X-Enterprise-Id"] = tok.EnterpriseID
	}
	data, err := c.doWithHeaders(ctx, httpMethodPost, "/v2/plugin/auth/token/refresh", "", h)
	if err != nil {
		return nil, err
	}
	var doc struct {
		AccessToken  string `json:"accessToken"`
		RefreshToken string `json:"refreshToken"`
		ExpiresIn    int64  `json:"expiresIn"`
		Domain       string `json:"domain"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("workbuddy oauth: parse refresh: %w", err)
	}
	if doc.AccessToken == "" {
		return nil, errors.New("workbuddy oauth: refresh response has no accessToken")
	}
	out := *tok
	out.AccessToken = doc.AccessToken
	if doc.RefreshToken != "" {
		out.RefreshToken = doc.RefreshToken
	}
	if doc.Domain != "" {
		out.Domain = doc.Domain
	}
	if exp := expiryFrom(doc.ExpiresIn); exp > 0 {
		out.ExpiresAt = exp
	}
	return &out, nil
}

func (c *OAuthClient) do(ctx context.Context, method, path, body string, extra map[string]string) ([]byte, error) {
	return c.doWithHeaders(ctx, method, path, body, mergeHeaders(c.headers(), extra))
}

func (c *OAuthClient) doWithHeaders(ctx context.Context, method, path, body string, headers map[string]string) ([]byte, error) {
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, c.base()+path, rdr)
	if err != nil {
		return nil, &upstream.UpstreamError{Err: err}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Doer.Do(req)
	if err != nil {
		return nil, &upstream.UpstreamError{Err: err}
	}
	defer resp.Body.Close()
	data, err := upstream.ReadLimited(resp.Body, upstream.MaxResponseBody)
	if err != nil {
		return nil, &upstream.UpstreamError{Status: resp.StatusCode, Err: err}
	}
	if resp.StatusCode >= 400 {
		oe := &oauthError{Status: resp.StatusCode, Body: string(data)}
		// A business envelope may still explain a 4xx. Parse it if present.
		var env struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
		}
		if json.Unmarshal(data, &env) == nil && env.Code != 0 {
			oe.Code, oe.Msg = env.Code, env.Msg
		}
		return nil, oe
	}
	var env struct {
		Code int             `json:"code"`
		Msg  string          `json:"msg"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("workbuddy oauth: parse response: %w", err)
	}
	if env.Code != 0 {
		return nil, &oauthError{Status: resp.StatusCode, Code: env.Code, Msg: env.Msg, Body: string(data)}
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return nil, errors.New("workbuddy oauth: response has no data")
	}
	return env.Data, nil
}

// mergeHeaders copies base and applies extra.
func mergeHeaders(base, extra map[string]string) map[string]string {
	out := make(map[string]string, len(base)+len(extra))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

// expiryFrom converts expiresIn seconds into an absolute unix timestamp. An
// absurd or non-positive value is treated as unknown.
func expiryFrom(expiresIn int64) int64 {
	if expiresIn <= 0 {
		return 0
	}
	d := time.Duration(expiresIn) * time.Second
	if d > maxExpiresIn {
		return 0
	}
	return time.Now().Add(d).Unix()
}

// validateAuthURL refuses to open anything but a web URL. The URL comes from
// the upstream, and this process hands it to the operating system's browser.
func validateAuthURL(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return errors.New("workbuddy oauth: authUrl is not an absolute URL")
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("workbuddy oauth: authUrl scheme %q is not allowed", u.Scheme)
	}
	return nil
}

// Constants for HTTP methods keep the oauth file free of net/http imports.
const (
	httpMethodGet  = "GET"
	httpMethodPost = "POST"
)
