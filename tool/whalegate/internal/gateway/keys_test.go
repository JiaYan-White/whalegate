package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"whalegate/internal/config"
)

// keyedUpstream answers /v1/chat/completions only when the bearer token is the
// one the console is expected to have stored.
func keyedUpstream(t *testing.T, wantKey string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		if got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); got != wantKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"bad key"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"pong"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
}

// keylessConfig is one API-key platform whose account has no key yet: exactly
// the state a fresh install is in.
func keylessConfig(baseURL string) *config.Config {
	cfg := baseConfig(config.Platform{
		Name: "openrouter", Type: "openai_chat", BaseURL: baseURL,
		Keys:     []string{"LOCAL"},
		Accounts: []config.Account{{Label: "main"}},
	})
	return cfg
}

func consoleRequest(t *testing.T, s *Server, method, target string, body string) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, bytes.NewBufferString(body))
		r.Header.Set("Content-Type", "application/json")
	}
	r.Host = "127.0.0.1:8787"
	// Console routes require a loopback TCP peer as well as a loopback Host;
	// httptest.NewRequest's default 192.0.2.1:1234 is not one.
	r.RemoteAddr = "127.0.0.1:55555"
	// The client-facing key the config declares; console routes ignore it.
	r.Header.Set("Authorization", "Bearer LOCAL")
	// Console state-changing routes require this header; harmless on GET and on
	// the /p/ proxy routes exercised through the same helper.
	r.Header.Set("X-Whalegate", "1")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	return rec
}

func TestKeyPlatformStartsDisabled(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	rec := consoleRequest(t, s, http.MethodGet, "/api/state", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("state code = %d", rec.Code)
	}
	var state stateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if len(state.Platforms) != 1 {
		t.Fatalf("platforms = %d, want 1", len(state.Platforms))
	}
	p := state.Platforms[0]
	if p.HasKey || p.Enabled || p.Status != "unconfigured" {
		t.Fatalf("fresh platform = has_key:%v enabled:%v status:%q; want no key, disabled", p.HasKey, p.Enabled, p.Status)
	}
	if p.KeySource != "none" {
		t.Fatalf("key_source = %q, want none", p.KeySource)
	}
	if !p.CanEditKey {
		t.Fatal("can_edit_key = false, want true for an API-key platform")
	}
	if len(p.AccountLabels) != 1 || p.AccountLabels[0] != "main" {
		t.Fatalf("account_labels = %v, want [main]", p.AccountLabels)
	}

	// And the proxy really refuses to serve it.
	proxy := consoleRequest(t, s, http.MethodPost, "/p/openrouter/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if proxy.Code != http.StatusServiceUnavailable || !strings.Contains(proxy.Body.String(), "platform_unconfigured") {
		t.Fatalf("proxy code = %d body = %s", proxy.Code, proxy.Body.String())
	}
}

func TestSaveKeyEnablesPlatformWithoutRestart(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	rec := consoleRequest(t, s, http.MethodPost, "/api/keys",
		`{"platform":"openrouter","api_key":"SECRET"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("save key code = %d body = %s", rec.Code, rec.Body.String())
	}
	var ks keyStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &ks); err != nil {
		t.Fatalf("decode keyStatus: %v", err)
	}
	if !ks.OK || !ks.HasKey || !ks.Enabled || ks.Status != "ready" {
		t.Fatalf("keyStatus = %+v; want ok/has_key/enabled/ready", ks)
	}
	if ks.Account != "main" {
		t.Fatalf("account = %q, want main", ks.Account)
	}

	// The very next request must go through — no restart, no reload.
	proxy := consoleRequest(t, s, http.MethodPost, "/p/openrouter/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if proxy.Code != http.StatusOK {
		t.Fatalf("proxy after save code = %d body = %s", proxy.Code, proxy.Body.String())
	}
	if !strings.Contains(proxy.Body.String(), "pong") {
		t.Fatalf("proxy body = %s, want the upstream answer", proxy.Body.String())
	}

	// And the console reports it as configured.
	state := consoleRequest(t, s, http.MethodGet, "/api/state", "")
	var st stateResponse
	if err := json.Unmarshal(state.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if p := st.Platforms[0]; !p.HasKey || !p.Enabled || p.KeySource != "vault" || p.Status != "ready" {
		t.Fatalf("platform after save = %+v; want has_key/vault/ready", p)
	}
}

func TestDeleteKeyDisablesPlatformAgain(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	if rec := consoleRequest(t, s, http.MethodPost, "/api/keys",
		`{"platform":"openrouter","api_key":"SECRET"}`); rec.Code != http.StatusOK {
		t.Fatalf("save key code = %d", rec.Code)
	}

	rec := consoleRequest(t, s, http.MethodDelete, "/api/keys?platform=openrouter&account=main", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("delete key code = %d body = %s", rec.Code, rec.Body.String())
	}
	var ks keyStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &ks); err != nil {
		t.Fatalf("decode keyStatus: %v", err)
	}
	if !ks.OK || ks.HasKey || ks.Enabled || ks.Status != "unconfigured" {
		t.Fatalf("after delete = %+v; want not-ok-disabled", ks)
	}

	proxy := consoleRequest(t, s, http.MethodPost, "/p/openrouter/v1/chat/completions",
		`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	if proxy.Code != http.StatusServiceUnavailable {
		t.Fatalf("proxy after delete code = %d, want 503", proxy.Code)
	}
}

func TestConfigKeyWinsOverVault(t *testing.T) {
	up := keyedUpstream(t, "FROMFILE")
	defer up.Close()
	cfg := baseConfig(config.Platform{
		Name: "openrouter", Type: "openai_chat", BaseURL: up.URL,
		Keys:     []string{"LOCAL"},
		Accounts: []config.Account{{Label: "main", APIKey: "FROMFILE"}},
	})
	s := newTestServer(t, cfg)

	// A platform already keyed from the file is enabled and not editable into
	// the vault by accident.
	state := consoleRequest(t, s, http.MethodGet, "/api/state", "")
	var st stateResponse
	if err := json.Unmarshal(state.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if p := st.Platforms[0]; !p.HasKey || !p.Enabled || p.KeySource != "config" {
		t.Fatalf("platform = %+v; want has_key/config/enabled", p)
	}
}

func TestKeysListNeverReturnsPlaintext(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	const secret = "sk-live-do-not-leak"
	if rec := consoleRequest(t, s, http.MethodPost, "/api/keys",
		`{"platform":"openrouter","api_key":"`+secret+`"}`); rec.Code != http.StatusOK {
		t.Fatalf("save key code = %d", rec.Code)
	}

	rec := consoleRequest(t, s, http.MethodGet, "/api/keys", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("list code = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secret) {
		t.Fatalf("list leaked the key: %s", rec.Body.String())
	}
	var body struct {
		Secrets []secretView `json:"secrets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(body.Secrets) != 1 || body.Secrets[0].Platform != "openrouter" || body.Secrets[0].Account != "main" {
		t.Fatalf("secrets = %+v, want one openrouter/main row", body.Secrets)
	}
	if body.Secrets[0].Updated == "" {
		t.Fatal("updated timestamp is empty")
	}
}

func TestSaveKeyRejectsBadRequests(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	cases := []struct {
		name string
		body string
		code int
	}{
		{"empty key", `{"platform":"openrouter","api_key":"   "}`, http.StatusBadRequest},
		{"unknown platform", `{"platform":"nope","api_key":"x"}`, http.StatusNotFound},
		{"unknown account", `{"platform":"openrouter","account":"ghost","api_key":"x"}`, http.StatusBadRequest},
		{"malformed json", `{`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := consoleRequest(t, s, http.MethodPost, "/api/keys", tc.body)
			if rec.Code != tc.code {
				t.Fatalf("code = %d body = %s; want %d", rec.Code, rec.Body.String(), tc.code)
			}
			var e struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
				t.Fatalf("decode error body: %v", err)
			}
			if e.Error.Code == "" {
				t.Fatalf("error code is empty: %s", rec.Body.String())
			}
		})
	}
}

func TestSaveKeyRejectsWebAndAnonymousPlatforms(t *testing.T) {
	// A web platform needs no key; an anonymous one sends no credential at all.
	cfg := baseConfig(
		config.Platform{
			Name: "doubao_web", Type: "doubao_web",
			Accounts: []config.Account{{Label: "browser", SessionRef: "doubao_web"}},
		},
		config.Platform{
			Name: "pollinations", Type: "openai_chat", BaseURL: "https://example.invalid/v1",
			Anonymous: true, Keys: []string{"LOCAL"},
			Accounts: []config.Account{{Label: "anonymous"}},
		},
	)
	s := newTestServer(t, cfg)

	state := consoleRequest(t, s, http.MethodGet, "/api/state", "")
	var st stateResponse
	if err := json.Unmarshal(state.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	for _, p := range st.Platforms {
		if p.CanEditKey {
			t.Errorf("platform %s: can_edit_key = true, want false", p.Name)
		}
	}

	for _, name := range []string{"doubao_web", "pollinations"} {
		rec := consoleRequest(t, s, http.MethodPost, "/api/keys",
			`{"platform":"`+name+`","api_key":"x"}`)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: code = %d body = %s; want 400", name, rec.Code, rec.Body.String())
		}
	}
}

func TestKeysRequiresLoopbackHost(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	r := httptest.NewRequest(http.MethodGet, "/api/keys", nil)
	r.Host = "evil.example.com"
	r.RemoteAddr = "127.0.0.1:55555"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code == http.StatusOK {
		t.Fatalf("non-loopback Host served /api/keys: %d %s", rec.Code, rec.Body.String())
	}
}

func TestKeysMethodNotAllowed(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))
	rec := consoleRequest(t, s, http.MethodPut, "/api/keys", `{}`)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /api/keys = %d, want 405", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); !strings.Contains(allow, "POST") {
		t.Fatalf("Allow header = %q", allow)
	}
}

// TestServerKeepsWorkingWithoutVault guards the anonymous-only config: no vault
// is opened, and the key API must say so rather than panic.
func TestKeyAPIWithoutVault(t *testing.T) {
	cfg := baseConfig(config.Platform{
		Name: "pollinations", Type: "openai_chat", BaseURL: "https://example.invalid/v1",
		Anonymous: true, Keys: []string{"LOCAL"},
		Accounts: []config.Account{{Label: "anonymous"}},
	})
	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.vault != nil {
		t.Fatal("vault opened for an anonymous-only config")
	}
	rec := consoleRequest(t, s, http.MethodGet, "/api/keys", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"secrets":[]`) {
		t.Fatalf("list without vault = %d %s", rec.Code, rec.Body.String())
	}
}
