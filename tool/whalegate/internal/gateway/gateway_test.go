package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"whalegate/internal/config"
	"whalegate/internal/testutil"
)

// fakeResponsesUpstream emits a Responses-style SSE stream: one assistant
// message with two text deltas, then response.completed with usage.
func fakeResponsesUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/responses" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer UPSTREAM" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		frames := []string{
			`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`,
			`{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant"}}`,
			`{"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}`,
			`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"你好"}`,
			`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"，鲸鱼"}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"你好，鲸鱼"}]}}`,
			`{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[{"type":"message","id":"msg_1","role":"assistant","content":[{"type":"output_text","text":"你好，鲸鱼"}]}],"usage":{"input_tokens":11,"output_tokens":7,"total_tokens":18}}}`,
		}
		for _, f := range frames {
			fmt.Fprintf(w, "event: x\ndata: %s\n\n", f)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}
	}))
}

// fakeAnthropicUpstream emits an Anthropic-style SSE stream.
func fakeAnthropicUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("x-api-key"); got != "AK" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		frames := []string{
			`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":9}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"深海"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"回声"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}`,
			`{"type":"message_stop"}`,
		}
		for _, f := range frames {
			fmt.Fprintf(w, "event: x\ndata: %s\n\n", f)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
		}
	}))
}

func newTestServer(t *testing.T, cfg *config.Config) *Server {
	t.Helper()
	// Override the shared doer to plain http so httptest (http, not https) works
	// without TLS; the fingerprint matters only for real upstreams.
	// Keep the encrypted store inside the test's temp dir: a key-gated platform
	// now opens a vault, and the default location is the real user config dir.
	if cfg.SessionDir == "" {
		cfg.SessionDir = testutil.TempDir(t)
	}
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func baseConfig(platforms ...config.Platform) *config.Config {
	c := &config.Config{Listen: "127.0.0.1:0"}
	c.Platforms = platforms
	c.Auth.CORSOrigins = []string{"http://localhost"}
	c.Limits.MaxConcurrentStreams = 4
	c.Limits.MaxBodyBytes = 1 << 20
	return c
}

func TestUnconfiguredPlatformIsVisibleButUnavailable(t *testing.T) {
	cfg := baseConfig(config.Platform{
		Name: "missing", Type: "openai_chat", BaseURL: "https://example.invalid/v1",
		Keys: []string{"LOCAL"}, Disabled: true, DisabledReason: "account \"main\" has no api_key",
	})
	s := newTestServer(t, cfg)

	state := httptest.NewRecorder()
	stateReq := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	stateReq.Host = "127.0.0.1:8787"
	stateReq.RemoteAddr = "127.0.0.1:55555"
	s.Handler().ServeHTTP(state, stateReq)
	if state.Code != http.StatusOK || !strings.Contains(state.Body.String(), `"status":"unconfigured"`) || !strings.Contains(state.Body.String(), `"enabled":false`) {
		t.Fatalf("console state status=%d body=%s", state.Code, state.Body.String())
	}

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/p/missing/v1/models", nil)
	r.Header.Set("Authorization", "Bearer LOCAL")
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "platform_unconfigured") {
		t.Fatalf("models status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// WorkBuddy is a native web-session platform now. Without a saved login it must
// be "ready" in the console and answer 401 login_required, not 501: the adapter
// exists and only the user's cookie jar is missing.
func TestWorkBuddyIsAReadyWebPlatform(t *testing.T) {
	cfg := baseConfig(config.Platform{
		Name: "workbuddy", Type: "workbuddy", Keys: []string{"LOCAL"},
		Accounts: []config.Account{{Label: "login-required"}},
	})
	s := newTestServer(t, cfg)

	state := httptest.NewRecorder()
	stateReq := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	stateReq.Host = "127.0.0.1:8787"
	stateReq.RemoteAddr = "127.0.0.1:55555"
	s.Handler().ServeHTTP(state, stateReq)
	if state.Code != http.StatusOK || strings.Contains(state.Body.String(), `"status":"unimplemented"`) {
		t.Fatalf("console state status=%d body=%s", state.Code, state.Body.String())
	}
	if !strings.Contains(state.Body.String(), `"is_web":true`) {
		t.Fatalf("workbuddy is not reported as a web platform: %s", state.Body.String())
	}

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/p/workbuddy/v1/chat/completions",
		strings.NewReader(`{"model":"workbuddy-default","messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer LOCAL")
	r.Header.Set("Content-Type", "application/json")
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), "login_required") {
		t.Fatalf("chat status=%d body=%s", rec.Code, rec.Body.String())
	}

	test := httptest.NewRecorder()
	testReq := httptest.NewRequest(http.MethodPost, "/api/test?platform=workbuddy", nil)
	testReq.Host = "127.0.0.1:8787"
	testReq.RemoteAddr = "127.0.0.1:55555"
	testReq.Header.Set("X-Whalegate", "1")
	s.Handler().ServeHTTP(test, testReq)
	if test.Code != http.StatusOK || !strings.Contains(test.Body.String(), "not logged in") {
		t.Fatalf("console test status=%d body=%s", test.Code, test.Body.String())
	}
}

func TestRootRedirectsToConsole(t *testing.T) {
	cfg := baseConfig(config.Platform{
		Name: "missing", Type: "openai_chat", BaseURL: "https://example.invalid/v1",
		Keys: []string{"LOCAL"}, Disabled: true, DisabledReason: "no api_key",
	})
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Host = "127.0.0.1:8787"
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/console/" {
		t.Fatalf("root status=%d location=%q, want 302 to /console/", rec.Code, rec.Header().Get("Location"))
	}

	// The console itself must still serve, or the redirect points at a 404.
	page := httptest.NewRecorder()
	pr := httptest.NewRequest(http.MethodGet, "/console/", nil)
	pr.Host = "127.0.0.1:8787"
	s.Handler().ServeHTTP(page, pr)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "<html") {
		t.Fatalf("console status=%d, want 200 with the embedded page", page.Code)
	}

	// Everything that is not the root keeps answering with the platform error.
	other := httptest.NewRecorder()
	or := httptest.NewRequest(http.MethodGet, "/nope", nil)
	or.Host = "127.0.0.1:8787"
	s.Handler().ServeHTTP(other, or)
	if other.Code != http.StatusNotFound || !strings.Contains(other.Body.String(), "unknown_path") {
		t.Fatalf("unknown path status=%d body=%s", other.Code, other.Body.String())
	}
}

func TestResponsesStreamEndToEnd(t *testing.T) {
	up := fakeResponsesUpstream(t)
	defer up.Close()

	cfg := baseConfig(config.Platform{
		Name:     "openai",
		Type:     "openai_responses",
		BaseURL:  up.URL,
		Keys:     []string{"GOOD"},
		Accounts: []config.Account{{Label: "main", APIKey: "UPSTREAM"}},
		Strategy: "round_robin",
	})
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	body := `{"model":"gpt-test","stream":true,"input":"hi"}`
	r := httptest.NewRequest("POST", "/p/openai/v1/responses", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer GOOD")
	s.Handler().ServeHTTP(rec, r)

	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	for _, want := range []string{"response.created", "response.output_text.delta", "你好", "response.completed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream missing %q\n%s", want, out)
		}
	}
	// The terminal frame must carry usage.
	if !strings.Contains(out, `"total_tokens":18`) {
		t.Fatalf("completed frame missing usage:\n%s", out)
	}
}

func TestResponsesNonStreamEndToEnd(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_9","output":[{"type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}`))
	}))
	defer up.Close()

	cfg := baseConfig(config.Platform{
		Name: "openai", Type: "openai_responses", BaseURL: up.URL,
		Keys: []string{"GOOD"}, Accounts: []config.Account{{Label: "main", APIKey: "UPSTREAM"}},
	})
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/p/openai/v1/responses", strings.NewReader(`{"model":"m","input":"hi"}`))
	r.Header.Set("Authorization", "Bearer GOOD")
	s.Handler().ServeHTTP(rec, r)

	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Output []struct {
			Content []struct{ Text string } `json:"content"`
		} `json:"output"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Output) == 0 || len(resp.Output[0].Content) == 0 || resp.Output[0].Content[0].Text != "ok" {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestAnthropicStreamEndToEnd(t *testing.T) {
	up := fakeAnthropicUpstream(t)
	defer up.Close()

	cfg := baseConfig(config.Platform{
		Name: "claude", Type: "anthropic", BaseURL: up.URL,
		Keys: []string{"CK"}, Accounts: []config.Account{{Label: "main", APIKey: "AK"}},
		Strategy: "failover",
	})
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/p/claude/v1/messages", strings.NewReader(`{"model":"claude-x","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}],"system":"be nice"}`))
	r.Header.Set("x-api-key", "CK")
	s.Handler().ServeHTTP(rec, r)

	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	for _, want := range []string{"message_start", "content_block_delta", "深海", "message_stop"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream missing %q\n%s", want, out)
		}
	}
	// Anthropic frames must not contain the IR-only event names.
	if strings.Contains(out, "response.output_text.delta") {
		t.Fatalf("leaked Responses event into Anthropic stream:\n%s", out)
	}
}

func TestAnthropicClientToResponsesUpstream(t *testing.T) {
	// DSH speaks Anthropic in; the platform is an official Responses upstream.
	up := fakeResponsesUpstream(t)
	defer up.Close()

	cfg := baseConfig(config.Platform{
		Name: "openai", Type: "openai_responses", BaseURL: up.URL,
		Keys: []string{"GOOD"}, Accounts: []config.Account{{Label: "main", APIKey: "UPSTREAM"}},
	})
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/p/openai/v1/messages", strings.NewReader(`{"model":"m","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("x-api-key", "GOOD")
	s.Handler().ServeHTTP(rec, r)

	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	for _, want := range []string{"message_start", "text_delta", "你好", "message_stop"} {
		if !strings.Contains(out, want) {
			t.Fatalf("cross-protocol stream missing %q\n%s", want, out)
		}
	}
}

func TestAuthIsolatedPerPlatform(t *testing.T) {
	up := fakeResponsesUpstream(t)
	defer up.Close()

	cfg := baseConfig(
		config.Platform{Name: "a", Type: "openai_responses", BaseURL: up.URL, Keys: []string{"KEYA"}, Accounts: []config.Account{{Label: "m", APIKey: "UPSTREAM"}}},
		config.Platform{Name: "b", Type: "openai_responses", BaseURL: up.URL, Keys: []string{"KEYB"}, Accounts: []config.Account{{Label: "m", APIKey: "UPSTREAM"}}},
	)
	s := newTestServer(t, cfg)

	// KEYA must not open platform b.
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/p/b/v1/responses", strings.NewReader(`{"model":"m","input":"hi","stream":true}`))
	r.Header.Set("Authorization", "Bearer KEYA")
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("platform b accepted platform a's key: status=%d", rec.Code)
	}

	// No key at all must be rejected.
	rec = httptest.NewRecorder()
	r = httptest.NewRequest("POST", "/p/a/v1/responses", strings.NewReader(`{"model":"m","input":"hi","stream":true}`))
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing key accepted: status=%d", rec.Code)
	}
}

func TestFailoverOn401(t *testing.T) {
	var calls int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Authorization") == "Bearer BAD" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"r","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer up.Close()

	cfg := baseConfig(config.Platform{
		Name: "p", Type: "openai_responses", BaseURL: up.URL, Keys: []string{"K"},
		Accounts: []config.Account{{Label: "bad", APIKey: "BAD"}, {Label: "good", APIKey: "OK"}},
		Strategy: "failover",
	})
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/p/p/v1/responses", strings.NewReader(`{"model":"m","input":"hi"}`))
	r.Header.Set("Authorization", "Bearer K")
	s.Handler().ServeHTTP(rec, r)

	if rec.Code != 200 {
		t.Fatalf("failover did not recover: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if calls < 2 {
		t.Fatalf("expected retry across accounts, calls=%d", calls)
	}
}

// A chat client may point at a Responses platform; the gateway translates the
// body. Client-only fields such as messages/max_tokens/stream_options must not
// be merged back into the Responses request.
func TestChatBodyDoesNotLeakIntoResponsesUpstream(t *testing.T) {
	var upstreamBody map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, &upstreamBody); err != nil {
			t.Errorf("upstream body is not JSON: %v (%s)", err, body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"resp_1","status":"completed","output":[]}`))
	}))
	defer up.Close()

	cfg := baseConfig(config.Platform{
		Name: "p", Type: "openai_responses", BaseURL: up.URL, Keys: []string{"K"},
		Accounts: []config.Account{{Label: "m", APIKey: "UPSTREAM"}},
	})
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/p/p/v1/chat/completions", strings.NewReader(
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":5,"stream_options":{"include_usage":true}}`))
	r.Header.Set("Authorization", "Bearer K")
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	for _, foreign := range []string{"messages", "max_tokens", "stream_options"} {
		if _, ok := upstreamBody[foreign]; ok {
			t.Fatalf("chat field %q leaked into the Responses upstream body: %#v", foreign, upstreamBody)
		}
	}
	if _, ok := upstreamBody["input"]; !ok {
		t.Fatalf("translated request has no `input`: %#v", upstreamBody)
	}
	if _, ok := upstreamBody["max_output_tokens"]; !ok {
		t.Fatalf("translated request lost max_output_tokens: %#v", upstreamBody)
	}
}

func TestModels(t *testing.T) {
	cfg := baseConfig(config.Platform{
		Name: "p", Type: "openai_responses", BaseURL: "http://127.0.0.1:1",
		Keys: []string{"K"}, Accounts: []config.Account{{Label: "m", APIKey: "x"}},
		Models: []string{"m1", "m2"},
	})
	s := newTestServer(t, cfg)

	rec := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/p/p/v1/models", nil)
	r.Header.Set("Authorization", "Bearer K")
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != 200 {
		t.Fatalf("status=%d", rec.Code)
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte("m1")) || !bytes.Contains(rec.Body.Bytes(), []byte("m2")) {
		t.Fatalf("models missing: %s", rec.Body.String())
	}
}

func TestConcurrencyCap(t *testing.T) {
	// A slow upstream that blocks until released; the second request should be
	// held by the semaphore rather than both streaming.
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("event: x\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r\"}}\n\n"))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-release
	}))
	defer up.Close()
	defer close(release)

	cfg := baseConfig(config.Platform{
		Name: "p", Type: "openai_responses", BaseURL: up.URL, Keys: []string{"K"},
		Accounts: []config.Account{{Label: "m", APIKey: "x"}},
	})
	cfg.Limits.MaxConcurrentStreams = 1
	s := newTestServer(t, cfg)

	done := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			rec := httptest.NewRecorder()
			r := httptest.NewRequest("POST", "/p/p/v1/responses", strings.NewReader(`{"model":"m","input":"hi","stream":true}`))
			r.Header.Set("Authorization", "Bearer K")
			s.Handler().ServeHTTP(rec, r)
			done <- rec.Code
		}()
	}
	// Give the first request time to grab the slot.
	time.Sleep(200 * time.Millisecond)
	select {
	case code := <-done:
		t.Fatalf("both requests proceeded despite cap: got code %d", code)
	case <-time.After(150 * time.Millisecond):
	}
	release <- struct{}{}
	release <- struct{}{}
	<-done
	<-done
}
