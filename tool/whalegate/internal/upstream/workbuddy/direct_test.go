package workbuddy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"whalegate/internal/ir"
	"whalegate/internal/session"
	"whalegate/internal/testutil"
	"whalegate/internal/upstream"
)

// newTestVault builds an isolated vault with the platform's real sealer. The
// tests only assert that values are stored through the vault API, never that a
// particular ciphertext shape is used.
func newTestVault(t *testing.T) *session.Vault {
	t.Helper()
	v, err := session.OpenVault(testutil.TempDir(t), session.NewSealer())
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	return v
}

func seedOAuthToken(t *testing.T, v *session.Vault, key string, tok OAuthToken) {
	t.Helper()
	raw, err := json.Marshal(tok)
	if err != nil {
		t.Fatalf("marshal token: %v", err)
	}
	if err := v.SaveSecret(key, SecretOAuth, string(raw)); err != nil {
		t.Fatalf("save token: %v", err)
	}
}

func loadTestToken(t *testing.T, v *session.Vault, key string) OAuthToken {
	t.Helper()
	raw, err := v.LoadSecret(key, SecretOAuth)
	if err != nil {
		t.Fatalf("load token: %v", err)
	}
	var tok OAuthToken
	if err := json.Unmarshal([]byte(raw), &tok); err != nil {
		t.Fatalf("parse token: %v", err)
	}
	return tok
}

func directTestAdapter(doer upstream.HTTPDoer, v *session.Vault, extra map[string]string) *Adapter {
	headers := map[string]string{
		"X-Whalegate-Login":     "oauth",
		"X-Whalegate-Chat":      "direct",
		"X-Whalegate-Realm":     "cn",
		"X-Whalegate-Chat-Base": "https://copilot.example",
		"Cookie":                "sid=must-not-leak",
		"Authorization":         "Bearer must-not-leak",
	}
	for k, val := range extra {
		headers[k] = val
	}
	return NewAdapter("workbuddy", "https://www.workbuddy.cn", doer, v, headers, "", "")
}

func testChatRequest() *ir.Request {
	return &ir.Request{
		Model: "workbuddy-default",
		Input: []ir.Item{{Kind: ir.KindMessage, Role: ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: "hello"}}}},
	}
}

const simpleChatSSE = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"auto","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}

data: {"id":"c1","choices":[{"index":0,"delta":{"content":"Hi"},"finish_reason":null}]}

data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}

data: [DONE]

`

// TestLoginDeviceFlow drives Start -> open -> pending poll -> token -> account,
// then checks that the bundle is sealed into the vault.
func TestLoginDeviceFlow(t *testing.T) {
	v := newTestVault(t)
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /v2/plugin/auth/state": func(req *fhttp.Request) (*fhttp.Response, error) {
			if got := req.Header.Get("User-Agent"); got != oauthUserAgent {
				t.Errorf("state user-agent = %q", got)
			}
			return textResponse(200, `{"code":0,"data":{"state":"st_1","authUrl":"https://auth.example/login?state=st_1"}}`), nil
		},
		"GET /v2/plugin/auth/token": func(req *fhttp.Request) (*fhttp.Response, error) {
			if got := req.URL.Query().Get("state"); got != "st_1" {
				t.Errorf("poll state = %q", got)
			}
			return textResponse(200, `{"code":100,"msg":"login ing"}`), nil
		},
		"GET /v2/plugin/login/account": func(req *fhttp.Request) (*fhttp.Response, error) {
			if got := req.Header.Get("Authorization"); got != "Bearer at_1" {
				t.Errorf("account authorization = %q", got)
			}
			return textResponse(200, `{"code":0,"data":{"uid":"u_1","enterpriseId":"e_1","nickname":"Ada"}}`), nil
		},
	}}
	// The first poll is pending; subsequent polls return the token.
	var polls int32
	tokenRoute := doer.routes["GET /v2/plugin/auth/token"]
	doer.routes["GET /v2/plugin/auth/token"] = func(req *fhttp.Request) (*fhttp.Response, error) {
		if atomic.AddInt32(&polls, 1) == 1 {
			return tokenRoute(req)
		}
		return textResponse(200, `{"code":0,"data":{"accessToken":"at_1","refreshToken":"rt_1","expiresIn":3600,"domain":"corp.example"}}`), nil
	}
	a := directTestAdapter(doer, v, nil)
	a.OAuthPollInterval = time.Millisecond

	var opened string
	tok, err := a.Login(context.Background(), upstream.Credential{}, func(raw string) error {
		opened = raw
		return nil
	}, nil)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if opened != "https://auth.example/login?state=st_1" {
		t.Errorf("opened %q", opened)
	}
	if tok.AccessToken != "at_1" || tok.RefreshToken != "rt_1" || tok.UID != "u_1" ||
		tok.EnterpriseID != "e_1" || tok.Nickname != "Ada" || tok.Realm != "cn" {
		t.Errorf("token = %+v", tok)
	}
	if !v.HasSecret("workbuddy", SecretOAuth) {
		t.Fatal("oauth secret was not stored")
	}
	if !a.HasOAuthToken("workbuddy") {
		t.Fatal("stored token was not recognized as authorized")
	}
	stored := loadTestToken(t, v, "workbuddy")
	if stored.AccessToken != "at_1" || stored.RefreshToken != "rt_1" {
		t.Errorf("stored token = %+v", stored)
	}
	if polls < 2 {
		t.Errorf("polls = %d, want at least 2", polls)
	}
}

// TestLoginStartFailureIsUnavailable lets the console fall back to the browser
// flow instead of showing a broken OAuth card.
func TestLoginStartFailureIsUnavailable(t *testing.T) {
	a := directTestAdapter(&fakeDoer{}, newTestVault(t), nil)
	_, err := a.Login(context.Background(), upstream.Credential{}, func(string) error { return nil }, nil)
	if !errors.Is(err, ErrOAuthUnavailable) {
		t.Fatalf("err = %v, want ErrOAuthUnavailable", err)
	}
}

// TestEnsureOAuthRefreshesProactively checks the rotating refresh token flow.
func TestEnsureOAuthRefreshesProactively(t *testing.T) {
	v := newTestVault(t)
	seedOAuthToken(t, v, "workbuddy", OAuthToken{
		AccessToken: "at_old", RefreshToken: "rt_old",
		ExpiresAt: time.Now().Add(time.Minute).Unix(), UID: "u_1", Realm: "cn",
	})
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /v2/plugin/auth/token/refresh": func(req *fhttp.Request) (*fhttp.Response, error) {
			if got := req.Header.Get("X-Refresh-Token"); got != "rt_old" {
				t.Errorf("refresh token header = %q", got)
			}
			if got := req.Header.Get("X-Auth-Refresh-Source"); got != "plugin" {
				t.Errorf("refresh source = %q", got)
			}
			return textResponse(200, `{"code":0,"data":{"accessToken":"at_new","refreshToken":"rt_new","expiresIn":3600}}`), nil
		},
	}}
	a := directTestAdapter(doer, v, nil)
	tok, err := a.ensureOAuth(context.Background(), upstream.Credential{})
	if err != nil {
		t.Fatalf("ensure: %v", err)
	}
	if tok.AccessToken != "at_new" || tok.RefreshToken != "rt_new" || tok.UID != "u_1" {
		t.Errorf("token = %+v", tok)
	}
	stored := loadTestToken(t, v, "workbuddy")
	if stored.AccessToken != "at_new" || stored.RefreshToken != "rt_new" {
		t.Errorf("stored token = %+v", stored)
	}
}

// TestRefreshDeadSessionKeepsErrExpired maps WorkBuddy's 12153 to the gateway's
// "login expired" path.
func TestRefreshDeadSessionKeepsErrExpired(t *testing.T) {
	v := newTestVault(t)
	seedOAuthToken(t, v, "workbuddy", OAuthToken{
		AccessToken: "at_old", RefreshToken: "rt_dead",
		ExpiresAt: time.Now().Add(time.Minute).Unix(), Realm: "cn",
	})
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /v2/plugin/auth/token/refresh": func(req *fhttp.Request) (*fhttp.Response, error) {
			return textResponse(200, `{"code":12153,"msg":"session dead"}`), nil
		},
	}}
	a := directTestAdapter(doer, v, nil)
	_, err := a.ensureOAuth(context.Background(), upstream.Credential{})
	if !errors.Is(err, session.ErrExpired) {
		t.Fatalf("err = %v, want session.ErrExpired", err)
	}
}

// TestStreamDirect uses the bearer path and never leaks cookies or the gateway's
// internal config headers upstream.
func TestStreamDirect(t *testing.T) {
	v := newTestVault(t)
	seedOAuthToken(t, v, "workbuddy", OAuthToken{
		AccessToken: "at_1", RefreshToken: "rt_1",
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix(),
		UID:       "u_1", EnterpriseID: "e_1", Domain: "corp.example", Realm: "cn",
	})
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /v2/chat/completions": func(req *fhttp.Request) (*fhttp.Response, error) {
			return sseResponse(simpleChatSSE), nil
		},
	}}
	a := directTestAdapter(doer, v, map[string]string{
		"X-Whalegate-Project-Id": "project-1",
		"X-Custom":               "kept",
	})
	var events []*ir.Event
	res, err := a.Stream(context.Background(), testChatRequest(), upstream.Credential{}, func(ev *ir.Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if res.Finish != ir.FinishStop || res.Usage == nil || res.Usage.OutputTokens != 2 {
		t.Errorf("result = %+v usage = %+v", res, res.Usage)
	}
	var text strings.Builder
	for _, ev := range events {
		if ev.Type == ir.EventTextDelta {
			text.WriteString(ev.Delta)
		}
	}
	if text.String() != "Hi" {
		t.Errorf("text = %q", text.String())
	}

	var chat recorded
	for _, r := range doer.requests {
		if r.URL == "https://copilot.example/v2/chat/completions" {
			chat = r
		}
	}
	if chat.Method == "" {
		t.Fatal("chat request was not sent to the configured base")
	}
	if got := chat.Header.Get("Authorization"); got != "Bearer at_1" {
		t.Errorf("authorization = %q", got)
	}
	if got := chat.Header.Get("Cookie"); got != "" {
		t.Errorf("cookie leaked: %q", got)
	}
	if got := chat.Header.Get("X-Whalegate-Project-Id"); got != "" {
		t.Errorf("internal header leaked: %q", got)
	}
	if got := chat.Header.Get("X-Custom"); got != "kept" {
		t.Errorf("custom header = %q", got)
	}
	if got := chat.Header.Get("Origin"); got != oauthOriginCN {
		t.Errorf("origin = %q", got)
	}
	if got := chat.Header.Get("X-User-Id"); got != "u_1" {
		t.Errorf("user id = %q", got)
	}
	if got := chat.Header.Get("X-Enterprise-Id"); got != "e_1" {
		t.Errorf("enterprise id = %q", got)
	}
	if got := chat.Header.Get("X-Conversation-Request-ID"); got == "" {
		t.Error("conversation request id is missing")
	}
	var body map[string]any
	if err := json.Unmarshal(chat.Body, &body); err != nil {
		t.Fatalf("chat body: %v", err)
	}
	if body["model"] != "auto" || body["stream"] != true {
		t.Errorf("chat body = %s", chat.Body)
	}
}

// TestCompleteUsesStreamingUpstream covers WorkBuddy's 11101 rejection of
// non-streaming requests: Complete must still ask upstream for SSE and
// aggregate the events into a normal Result.
func TestCompleteUsesStreamingUpstream(t *testing.T) {
	v := newTestVault(t)
	seedOAuthToken(t, v, "workbuddy", OAuthToken{
		AccessToken: "at_1", RefreshToken: "rt_1",
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix(), UID: "u_1", Realm: "cn",
	})
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /v2/chat/completions": func(req *fhttp.Request) (*fhttp.Response, error) {
			return sseResponse(simpleChatSSE), nil
		},
	}}
	a := directTestAdapter(doer, v, nil)
	res, err := a.Complete(context.Background(), testChatRequest(), upstream.Credential{})
	if err != nil {
		t.Fatalf("complete: %v", err)
	}
	if res.Finish != ir.FinishStop || res.Usage == nil || res.Usage.OutputTokens != 2 {
		t.Errorf("result = %+v usage = %+v", res, res.Usage)
	}
	var chat recorded
	for _, r := range doer.requests {
		if strings.HasSuffix(r.URL, "/v2/chat/completions") {
			chat = r
		}
	}
	var body map[string]any
	if err := json.Unmarshal(chat.Body, &body); err != nil {
		t.Fatalf("chat body: %v", err)
	}
	if body["stream"] != true {
		t.Errorf("upstream stream = %v, want true", body["stream"])
	}
	msgs, _ := body["messages"].([]any)
	if len(msgs) < 2 {
		t.Fatalf("messages = %v, want a system prefix and the user turn", body["messages"])
	}
	first, _ := msgs[0].(map[string]any)
	if first["role"] != "system" {
		t.Errorf("first role = %v, want system", first["role"])
	}
}

// TestStreamRetriesAfter401 refreshes once and replays the turn with the new
// bearer token.
func TestStreamRetriesAfter401(t *testing.T) {
	v := newTestVault(t)
	seedOAuthToken(t, v, "workbuddy", OAuthToken{
		AccessToken: "at_old", RefreshToken: "rt_old",
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix(), UID: "u_1", Realm: "cn",
	})
	var chatCalls int32
	var refreshCalls int32
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /v2/chat/completions": func(req *fhttp.Request) (*fhttp.Response, error) {
			if atomic.AddInt32(&chatCalls, 1) == 1 {
				return textResponse(401, `{"error":"token expired"}`), nil
			}
			return sseResponse(simpleChatSSE), nil
		},
		"POST /v2/plugin/auth/token/refresh": func(req *fhttp.Request) (*fhttp.Response, error) {
			atomic.AddInt32(&refreshCalls, 1)
			if got := req.Header.Get("X-Refresh-Token"); got != "rt_old" {
				t.Errorf("refresh token header = %q", got)
			}
			return textResponse(200, `{"code":0,"data":{"accessToken":"at_new","refreshToken":"rt_new","expiresIn":3600}}`), nil
		},
	}}
	a := directTestAdapter(doer, v, nil)
	if _, err := a.Stream(context.Background(), testChatRequest(), upstream.Credential{}, func(*ir.Event) error { return nil }); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if chatCalls != 2 || refreshCalls != 1 {
		t.Errorf("chat calls = %d, refresh calls = %d", chatCalls, refreshCalls)
	}
	var auths []string
	for _, r := range doer.requests {
		if strings.HasSuffix(r.URL, "/v2/chat/completions") {
			auths = append(auths, r.Header.Get("Authorization"))
		}
	}
	if len(auths) != 2 || auths[0] != "Bearer at_old" || auths[1] != "Bearer at_new" {
		t.Errorf("authorizations = %v", auths)
	}
	if stored := loadTestToken(t, v, "workbuddy"); stored.AccessToken != "at_new" {
		t.Errorf("stored token = %+v", stored)
	}
}

// TestStreamFallsBackToACP covers the migration case: an OAuth token exists but
// its refresh chain is dead, while the old cookie login is still valid.
func TestStreamFallsBackToACP(t *testing.T) {
	v := newTestVault(t)
	if err := v.Save(&session.Session{
		Platform: "workbuddy", Browser: "chrome",
		Cookies: []session.Cookie{{Name: "sid", Value: "abc", Domain: "workbuddy.cn"}},
	}); err != nil {
		t.Fatalf("save cookie session: %v", err)
	}
	// No refresh token: after the 401 the token cannot be repaired.
	seedOAuthToken(t, v, "workbuddy", OAuthToken{
		AccessToken: "at_dead", ExpiresAt: time.Now().Add(24 * time.Hour).Unix(), Realm: "cn",
	})
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /v2/chat/completions": func(req *fhttp.Request) (*fhttp.Response, error) {
			return textResponse(401, `{"error":"token expired"}`), nil
		},
		"POST /console/as/conversations/": func(req *fhttp.Request) (*fhttp.Response, error) {
			if got := req.Header.Get("Cookie"); got != "sid=abc" {
				t.Errorf("ACP cookie = %q", got)
			}
			return textResponse(200, `{"code":0,"data":{"id":"conv_1","session":`+
				`{"sessionId":"sess_1","link":"https://acp.example/acp","token":"tok_1"}}}`), nil
		},
		"POST /acp/bootstrap": func(req *fhttp.Request) (*fhttp.Response, error) {
			return sseResponse(strings.Join([]string{
				`data: {"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"text":"fallback"}}}}`,
				"",
				`data: {"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn"}}`,
				"",
			}, "\n")), nil
		},
	}}
	a := directTestAdapter(doer, v, nil)
	var text strings.Builder
	res, err := a.Stream(context.Background(), testChatRequest(), upstream.Credential{}, func(ev *ir.Event) error {
		if ev.Type == ir.EventTextDelta {
			text.WriteString(ev.Delta)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if text.String() != "fallback" || res.Finish != ir.FinishStop {
		t.Errorf("text = %q result = %+v", text.String(), res)
	}
	var sawACP bool
	for _, r := range doer.requests {
		if strings.HasSuffix(r.URL, "/console/as/conversations/") {
			sawACP = true
		}
	}
	if !sawACP {
		t.Error("ACP fallback was not used")
	}
}

// TestChannelVerificationRetriesConsolePath covers the alternate chat path the
// official client uses for channel-verification accounts.
func TestChannelVerificationRetriesConsolePath(t *testing.T) {
	v := newTestVault(t)
	seedOAuthToken(t, v, "workbuddy", OAuthToken{
		AccessToken: "at_1", ExpiresAt: time.Now().Add(24 * time.Hour).Unix(), Realm: "cn",
	})
	var fallbackCalled bool
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /v2/chat/completions": func(req *fhttp.Request) (*fhttp.Response, error) {
			return textResponse(400, `{"code":11128,"msg":"channel verification required"}`), nil
		},
		"POST /console/chat/completions": func(req *fhttp.Request) (*fhttp.Response, error) {
			fallbackCalled = true
			return sseResponse(simpleChatSSE), nil
		},
	}}
	a := directTestAdapter(doer, v, nil)
	res, err := a.Stream(context.Background(), testChatRequest(), upstream.Credential{}, func(*ir.Event) error { return nil })
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if !fallbackCalled {
		t.Fatal("console chat path was not tried")
	}
	if res.Finish != ir.FinishStop {
		t.Errorf("finish = %q", res.Finish)
	}
}

func TestGlobalRealmDefaults(t *testing.T) {
	a := NewAdapter("workbuddy", "", &fakeDoer{}, nil, nil, "", "")
	if got := a.realm(); got != "global" {
		t.Fatalf("realm = %q, want global", got)
	}
	if got := a.base(); got != defaultBaseURLGlobal {
		t.Errorf("base = %q, want %q", got, defaultBaseURLGlobal)
	}
	if got := a.oauthBase(); got != oauthBaseGlobal {
		t.Errorf("oauthBase = %q, want %q", got, oauthBaseGlobal)
	}
	if got := a.oauthOrigin(); got != oauthOriginGlobal {
		t.Errorf("oauthOrigin = %q, want %q", got, oauthOriginGlobal)
	}
	if got := a.chatUserAgent(); got != chatUserAgentGlobal {
		t.Errorf("chatUserAgent = %q, want %q", got, chatUserAgentGlobal)
	}
	if got := a.ResolvedBaseURL(); got != "https://www.workbuddy.ai" {
		t.Errorf("ResolvedBaseURL = %q", got)
	}
	if got := a.LoginStartURL(); got != "https://www.workbuddy.ai/app" {
		t.Errorf("LoginStartURL = %q", got)
	}
	if got := a.LoginCookieDomains(); len(got) != 1 || got[0] != "workbuddy.ai" {
		t.Errorf("LoginCookieDomains = %v", got)
	}
}

func TestModelsPathUsesConsoleDirectory(t *testing.T) {
	a := NewAdapter("workbuddy", "", &fakeDoer{}, nil, nil, "", "")
	if got := a.modelsPath(nil); got != "/console/enterprises/personal/models" {
		t.Errorf("personal models path = %q", got)
	}
	if got := a.modelsPath(&OAuthToken{EnterpriseID: "e_1"}); got != "/console/enterprises/e_1/models" {
		t.Errorf("enterprise models path = %q", got)
	}
}

func TestOAuthTokenRealmMismatchIsNotAuthorized(t *testing.T) {
	v := newTestVault(t)
	seedOAuthToken(t, v, "workbuddy", OAuthToken{
		AccessToken: "at_cn", RefreshToken: "rt_cn",
		ExpiresAt: time.Now().Add(24 * time.Hour).Unix(), Realm: "cn",
	})
	a := directTestAdapter(&fakeDoer{}, v, map[string]string{
		"X-Whalegate-Realm":     "global",
		"X-Whalegate-Chat-Base": "https://global.example",
	})
	if _, err := a.loadOAuthToken(upstream.Credential{}); !errors.Is(err, session.ErrNoSecret) {
		t.Fatalf("load token error = %v, want ErrNoSecret", err)
	}
	if a.HasOAuthToken("workbuddy") {
		t.Fatal("CN token must not count as authorized for the global realm")
	}
}

func TestParseModelIDsShapes(t *testing.T) {
	cases := []struct {
		name string
		data string
		want []string
	}{
		{
			name: "agents and models",
			data: `{"code":0,"data":{"agents":[{"name":"cli","models":["a","b"]}],"models":[` +
				`{"id":"a","maxOutputTokens":4096},{"id":"b","disabled":true},{"id":"c","maxOutputTokens":4096}]}}`,
			want: []string{"a"},
		},
		{
			name: "plain model list",
			data: `{"code":0,"data":{"models":[{"id":"x","maxOutputTokens":4096},{"id":"nes-embed","maxOutputTokens":4096},{"id":"img","tags":["text-to-image"]}]}}`,
			want: []string{"x"},
		},
		{
			name: "bare ids",
			data: `["m1","m2","completion-x","m2"]`,
			want: []string{"m1", "m2"},
		},
		{
			name: "bare objects",
			data: `[{"id":"m3","maxOutputTokens":4096},{"id":"m4","maxOutputTokens":128}]`,
			want: []string{"m3"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseModelIDs([]byte(tc.data))
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
