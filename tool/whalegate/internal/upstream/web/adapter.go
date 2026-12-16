package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"whalegate/internal/ir"
	"whalegate/internal/session"
	"whalegate/internal/upstream"
)

// Adapter drives a platform through its web front end.
//
// It is an upstream.Adapter like any other, so the router, the account pool and
// the failover logic treat it exactly like a paid API. The only difference is
// where the credential comes from: a cookie jar in the vault instead of a key.
type Adapter struct {
	BaseURL string
	// Platform is the config platform name. It is the default vault key when an
	// account does not name its own session_ref, because a single login is
	// stored under the platform name.
	Platform string
	Doer     upstream.HTTPDoer
	Recipe   Recipe
	Vault    *session.Vault
	// Headers are the platform's static headers from config, merged over the
	// recipe's own.
	Headers map[string]string

	locks *conversationLocks
}

// NewAdapter builds a web adapter.
func NewAdapter(platform, baseURL string, doer upstream.HTTPDoer, recipe Recipe, vault *session.Vault, headers map[string]string) *Adapter {
	return &Adapter{
		Platform: platform,
		BaseURL:  strings.TrimRight(baseURL, "/"),
		Doer:     doer,
		Recipe:   recipe,
		Vault:    vault,
		Headers:  headers,
		locks:    newConversationLocks(),
	}
}

// Name identifies the adapter in logs.
func (a *Adapter) Name() string { return "web_session" }

// ErrNotLoggedIn is returned when the vault has no usable cookie jar for the
// platform producing this request.
var ErrNotLoggedIn = errors.New("web: platform is not logged in, open the console to sign in")

// credentialCookies resolves the cookie header for one account.
//
// A missing or unreadable login is reported as a distinct error so the console can
// show "needs login" instead of a generic 502.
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
	if a.Recipe.RequiredCookies != nil {
		for _, want := range a.Recipe.RequiredCookies {
			if !strings.Contains(header, want+"=") {
				return "", sess, fmt.Errorf("web: login is missing the %q cookie, re-login required", want)
			}
		}
	}
	return header, sess, nil
}

// headers builds the request header set: recipe, then config overrides, then the
// login's own user agent so the upstream sees the client it issued the cookies to.
func (a *Adapter) headers(cookieHeader string, sess *session.Session) map[string]string {
	h := map[string]string{}
	for k, v := range a.Recipe.Headers {
		h[k] = v
	}
	for k, v := range a.Headers {
		h[k] = v
	}
	h["Cookie"] = cookieHeader
	ua := a.Recipe.UserAgent
	if sess != nil && sess.UserAgent != "" {
		ua = sess.UserAgent
	}
	if ua == "" {
		ua = defaultUserAgent
	}
	h["User-Agent"] = ua
	if _, ok := h["Accept"]; !ok {
		h["Accept"] = "text/event-stream, application/json"
	}
	return h
}

// defaultUserAgent is a recent desktop Chrome string, used only when the login
// recorded none (a jar seeded by hand rather than through the login helper).
const defaultUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36"

// conversationKey decides which lock a request must hold.
//
// The lock key is the conversation the CLIENT is continuing, not one the platform
// invents: the client owns the transcript, so its previous_response_id is the
// identity of the stateful thread.
func conversationKey(req *ir.Request) string {
	if req.PreviousResponseID != "" {
		return req.PreviousResponseID
	}
	if req.Metadata != nil {
		if v, ok := req.Metadata["conversation_id"]; ok && v != "" {
			return v
		}
	}
	// Without a client-supplied conversation, the turn is independent and needs
	// no lock: it starts a fresh thread on the platform side.
	return ""
}

// UnimplementedError reports a recipe that can capture a login but cannot carry
// a chat yet. It is typed so the gateway and console can answer with a clear
// "not implemented" instead of a generic internal error.
type UnimplementedError struct {
	Platform string
	Detail   string
}

func (e *UnimplementedError) Error() string {
	return fmt.Sprintf("web: platform %q is not usable yet: %s", e.Platform, e.Detail)
}

// usable refuses turns for a recipe that is intentionally incomplete.
//
// Both Stream and Complete must call it: a platform marked unimplemented has no
// ChatPath or body, so Complete would otherwise fail with a JSON-template error
// instead of the explanation the recipe carries.
func (a *Adapter) usable() error {
	if a.Recipe.Unimplemented != "" {
		return &UnimplementedError{Platform: a.Platform, Detail: a.Recipe.Unimplemented}
	}
	return nil
}

// Stream performs a streaming turn.
func (a *Adapter) Stream(ctx context.Context, req *ir.Request, cred upstream.Credential, emit func(*ir.Event) error) (*upstream.Result, error) {
	if err := a.usable(); err != nil {
		return nil, err
	}
	cookies, sess, err := a.credentialCookies(cred)
	if err != nil {
		return nil, err
	}
	if key := conversationKey(req); key != "" {
		unlock := a.locks.lock(key)
		defer unlock()
	}

	body, err := renderBody(a.Recipe.Body, req, conversationFrom(req))
	if err != nil {
		return nil, err
	}
	h := a.headers(cookies, sess)
	status, header, reader, err := a.do(ctx, "POST", a.Recipe.ChatPath, h, body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		data := upstream.ReadErrorBody(reader)
		reader.Close()
		return nil, classifyStatus(status, header.Get("Retry-After"), data)
	}
	defer reader.Close()

	sr := newStreamReader(reader, a.Recipe)
	res := &upstream.Result{Finish: ir.FinishStop}
	for {
		ev, err := sr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return res, err
		}
		if ev.Usage != nil {
			res.Usage = ev.Usage
		}
		if ev.Type == ir.EventItemAdded && ev.Item != nil {
			res.Items = append(res.Items, *ev.Item)
		}
		if emit != nil {
			if err := emit(ev); err != nil {
				return res, err
			}
		}
		if ev.Type == ir.EventFailed {
			return res, errors.New(ev.Error)
		}
		if ev.Type == ir.EventCompleted {
			res.Finish = ev.Finish
			break
		}
	}
	if text := sr.Text(); text != "" {
		res.Items = append(res.Items, ir.Item{
			Kind: ir.KindMessage, Role: ir.RoleAssistant,
			Content: []ir.Part{{Type: ir.PartOutputText, Text: text}},
		})
	}
	return res, nil
}

// Complete performs a non-streaming turn by reading the same endpoint without
// asking for SSE, which some platforms honour and others ignore.
func (a *Adapter) Complete(ctx context.Context, req *ir.Request, cred upstream.Credential) (*upstream.Result, error) {
	if err := a.usable(); err != nil {
		return nil, err
	}
	cookies, sess, err := a.credentialCookies(cred)
	if err != nil {
		return nil, err
	}
	if key := conversationKey(req); key != "" {
		unlock := a.locks.lock(key)
		defer unlock()
	}

	body, err := renderBody(a.Recipe.Body, req, conversationFrom(req))
	if err != nil {
		return nil, err
	}
	h := a.headers(cookies, sess)
	delete(h, "Accept")
	h["Accept"] = "application/json"

	status, header, data, err := a.doJSON(ctx, h, body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, classifyStatus(status, header.Get("Retry-After"), data)
	}
	// A platform that ignores the non-stream request answers with SSE anyway, so
	// detect a frame stream and accumulate it instead of failing on JSON parse.
	if looksLikeSSE(data) {
		sr := newStreamReader(strings.NewReader(string(data)), a.Recipe)
		var text strings.Builder
		var usage *ir.Usage
		for {
			ev, err := sr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			if ev.Type == ir.EventFailed {
				return nil, errors.New(ev.Error)
			}
			if ev.Type == ir.EventTextDelta {
				text.WriteString(ev.Delta)
			}
			if ev.Usage != nil {
				usage = ev.Usage
			}
		}
		items := []ir.Item{}
		if text.Len() > 0 {
			items = append(items, ir.Item{
				Kind: ir.KindMessage, Role: ir.RoleAssistant,
				Content: []ir.Part{{Type: ir.PartOutputText, Text: text.String()}},
			})
		}
		return &upstream.Result{Items: items, Usage: usage, Finish: sr.Finish()}, nil
	}
	items, usage, finish, err := decodeJSONResponse(data, a.Recipe)
	if err != nil {
		return nil, err
	}
	return &upstream.Result{Items: items, Usage: usage, Finish: finish}, nil
}

// Models lists models. Web platforms usually have no such endpoint, so the
// configured list is authoritative and this reports what the recipe can find.
func (a *Adapter) Models(ctx context.Context, cred upstream.Credential) ([]string, error) {
	if a.Recipe.ModelsPath == "" {
		return nil, nil
	}
	cookies, sess, err := a.credentialCookies(cred)
	if err != nil {
		return nil, err
	}
	h := a.headers(cookies, sess)
	delete(h, "Accept")
	h["Accept"] = "application/json"
	status, header, data, err := a.doJSONGet(ctx, a.Recipe.ModelsPath, h)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, classifyStatus(status, header.Get("Retry-After"), data)
	}
	var doc struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := jsonUnmarshal(data, &doc); err != nil {
		return nil, nil
	}
	out := make([]string, 0, len(doc.Data))
	for _, m := range doc.Data {
		out = append(out, m.ID)
	}
	return out, nil
}

// classifyStatus turns a non-2xx answer into an error the router can act on.
//
// 401/403 from a web platform means the cookie is dead, which is retryable on
// another account but not on the same one.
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

func conversationFrom(req *ir.Request) string {
	if req.Metadata != nil {
		if v, ok := req.Metadata["conversation_id"]; ok {
			return v
		}
	}
	return req.PreviousResponseID
}

func looksLikeSSE(data []byte) bool {
	head := string(data)
	if len(head) > 512 {
		head = head[:512]
	}
	return strings.HasPrefix(strings.TrimSpace(head), "data:") ||
		strings.Contains(head, "\ndata:")
}

// do sends a request through the shared doer.
func (a *Adapter) do(ctx context.Context, method, path string, headers map[string]string, body []byte) (int, fhttp.Header, io.ReadCloser, error) {
	url := a.BaseURL + path
	req, err := fhttp.NewRequestWithContext(ctx, method, url, strings.NewReader(string(body)))
	if err != nil {
		return 0, nil, nil, &upstream.UpstreamError{Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := a.Doer.Do(req)
	if err != nil {
		return 0, nil, nil, &upstream.UpstreamError{Err: err}
	}
	return resp.StatusCode, resp.Header, resp.Body, nil
}

func (a *Adapter) doJSON(ctx context.Context, headers map[string]string, body []byte) (int, fhttp.Header, []byte, error) {
	status, header, rc, err := a.do(ctx, "POST", a.Recipe.ChatPath, headers, body)
	if err != nil {
		return 0, nil, nil, err
	}
	defer rc.Close()
	data, err := upstream.ReadLimited(rc, upstream.MaxResponseBody)
	if err != nil {
		return status, header, nil, &upstream.UpstreamError{Status: status, Err: err}
	}
	return status, header, data, nil
}

func (a *Adapter) doJSONGet(ctx context.Context, path string, headers map[string]string) (int, fhttp.Header, []byte, error) {
	status, header, rc, err := a.do(ctx, "GET", path, headers, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	defer rc.Close()
	data, err := upstream.ReadLimited(rc, upstream.MaxResponseBody)
	if err != nil {
		return status, header, nil, &upstream.UpstreamError{Status: status, Err: err}
	}
	return status, header, data, nil
}

// Probe checks whether the saved login still works by requesting CheckURL.
//
// The console calls this on demand and on a timer: a login that silently died
// shows up as a failed real request otherwise, which is a much worse experience.
func (a *Adapter) Probe(ctx context.Context, cred upstream.Credential) error {
	if a.Recipe.CheckURL == "" {
		return nil
	}
	cookies, sess, err := a.credentialCookies(cred)
	if err != nil {
		return err
	}
	h := a.headers(cookies, sess)
	delete(h, "Accept")
	h["Accept"] = "application/json"
	// CheckURL is an absolute URL on the platform; strip its origin so it goes
	// through the same base path logic.
	path := a.Recipe.CheckURL
	if i := strings.Index(path, "://"); i >= 0 {
		rest := path[i+3:]
		if j := strings.IndexByte(rest, '/'); j >= 0 {
			path = rest[j:]
		} else {
			path = "/"
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := fhttp.NewRequestWithContext(ctx, "GET", a.BaseURL+path, nil)
	if err != nil {
		return err
	}
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := a.Doer.Do(req)
	if err != nil {
		return &upstream.UpstreamError{Err: err}
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return fmt.Errorf("%w: probe returned %d", session.ErrExpired, resp.StatusCode)
	}
	if resp.StatusCode >= 500 {
		return &upstream.UpstreamError{Status: resp.StatusCode}
	}
	return nil
}
