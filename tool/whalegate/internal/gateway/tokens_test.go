package gateway

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"whalegate/internal/config"
	"whalegate/internal/testutil"
)

// tokenTestConfig is two key-gated platforms that answer /v1/models from the
// config alone, so the auth tests never touch an upstream.
func tokenTestConfig() *config.Config {
	return baseConfig(
		config.Platform{
			Name: "alpha", Type: "openai_responses", BaseURL: "http://127.0.0.1:1",
			Keys: []string{"CONFIG-KEY-A"}, Models: []string{"m1"},
			Accounts: []config.Account{{Label: "main", APIKey: "upstream"}},
		},
		config.Platform{
			Name: "beta", Type: "openai_responses", BaseURL: "http://127.0.0.1:1",
			Keys: []string{"CONFIG-KEY-B"}, Models: []string{"m1"},
			Accounts: []config.Account{{Label: "main", APIKey: "upstream"}},
		},
	)
}

// proxyStatus asks a platform for its model list with the given client key: 200
// means authenticate accepted the key, 401 means it did not.
func proxyStatus(t *testing.T, s *Server, platform, key string) int {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/p/"+platform+"/v1/models", nil)
	if key != "" {
		r.Header.Set("Authorization", "Bearer "+key)
	}
	s.Handler().ServeHTTP(rec, r)
	return rec.Code
}

// listTokens decodes GET /api/tokens, also returning the raw body so a test can
// assert what it does not contain.
func listTokens(t *testing.T, s *Server) ([]tokenView, string) {
	t.Helper()
	rec := consoleRequest(t, s, http.MethodGet, "/api/tokens", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/tokens = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp tokensResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode tokens: %v body=%s", err, rec.Body.String())
	}
	return resp.Tokens, rec.Body.String()
}

// findToken returns the row with id, or nil.
func findToken(rows []tokenView, id string) *tokenView {
	for i := range rows {
		if rows[i].ID == id {
			return &rows[i]
		}
	}
	return nil
}

// createToken posts a token and decodes the create response.
func createToken(t *testing.T, s *Server, body string) tokenCreatedResponse {
	t.Helper()
	rec := consoleRequest(t, s, http.MethodPost, "/api/tokens", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/tokens %s = %d body=%s", body, rec.Code, rec.Body.String())
	}
	var created tokenCreatedResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created: %v body=%s", err, rec.Body.String())
	}
	return created
}

func TestTokenCRUDAndPlaintextOnlyInCreateResponse(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())

	// POST with no key: the server generates one.
	created := createToken(t, s, `{"platform":"alpha","label":"laptop"}`)
	if !created.OK || created.ID == "" || created.Platform != "alpha" {
		t.Fatalf("created = %+v", created)
	}
	if !strings.HasPrefix(created.Key, "wg-") {
		t.Fatalf("generated key = %q, want a wg- prefix", created.Key)
	}
	if created.Hint != keyHint([]string{created.Key}) || created.Created == "" {
		t.Fatalf("created hint=%q created=%q", created.Hint, created.Created)
	}

	rows, raw := listTokens(t, s)
	row := findToken(rows, created.ID)
	if row == nil {
		t.Fatalf("created token missing from GET: %s", raw)
	}
	if row.Source != "store" || row.Platform != "alpha" || row.Hint != created.Hint || row.Created == "" {
		t.Fatalf("row = %+v", *row)
	}
	if strings.Contains(raw, created.Key) {
		t.Fatalf("GET /api/tokens leaked the plaintext key: %s", raw)
	}

	// POST with an explicit key: returned verbatim, hinted afterwards.
	explicit := createToken(t, s, `{"platform":"beta","key":"sk-explicit-123456"}`)
	if explicit.Key != "sk-explicit-123456" || explicit.Hint != "sk-e…3456" {
		t.Fatalf("explicit = %+v", explicit)
	}
	if explicit.ID == created.ID {
		t.Fatal("two tokens share one id")
	}

	// DELETE the generated one; the explicit one must stay.
	rec := consoleRequest(t, s, http.MethodDelete, "/api/tokens?id="+created.ID, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE = %d body=%s", rec.Code, rec.Body.String())
	}
	var deleted tokenDeletedResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &deleted); err != nil || !deleted.OK || deleted.ID != created.ID {
		t.Fatalf("delete response = %s (err %v)", rec.Body.String(), err)
	}
	rows, _ = listTokens(t, s)
	if findToken(rows, created.ID) != nil {
		t.Fatal("deleted token still listed")
	}
	if findToken(rows, explicit.ID) == nil {
		t.Fatal("deleting one token removed another")
	}
}

func TestTokenAuthTakesEffectImmediately(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())

	if code := proxyStatus(t, s, "alpha", "CONFIG-KEY-A"); code != http.StatusOK {
		t.Fatalf("config key rejected: %d", code)
	}
	if code := proxyStatus(t, s, "alpha", "not-a-key"); code != http.StatusUnauthorized {
		t.Fatalf("bogus key accepted: %d", code)
	}

	created := createToken(t, s, `{"platform":"alpha","key":"wg-alpha-live-key-01"}`)

	// Added: accepted on the very next request, no restart.
	if code := proxyStatus(t, s, "alpha", created.Key); code != http.StatusOK {
		t.Fatalf("new token rejected without a restart: %d", code)
	}
	// Platform-scoped: it must not open another platform.
	if code := proxyStatus(t, s, "beta", created.Key); code != http.StatusUnauthorized {
		t.Fatalf("alpha token accepted by beta: %d", code)
	}
	// last_used is recorded on the successful request.
	rows, _ := listTokens(t, s)
	if row := findToken(rows, created.ID); row == nil || row.LastUsed == "" {
		t.Fatalf("last_used not recorded: %+v", row)
	}

	// Removed: rejected on the very next request.
	if rec := consoleRequest(t, s, http.MethodDelete, "/api/tokens?id="+created.ID, ""); rec.Code != http.StatusOK {
		t.Fatalf("DELETE = %d body=%s", rec.Code, rec.Body.String())
	}
	if code := proxyStatus(t, s, "alpha", created.Key); code != http.StatusUnauthorized {
		t.Fatalf("deleted token still accepted: %d", code)
	}
	// The config key keeps working throughout.
	if code := proxyStatus(t, s, "alpha", "CONFIG-KEY-A"); code != http.StatusOK {
		t.Fatalf("config key broken after a token delete: %d", code)
	}
}

func TestGlobalTokenWorksOnEveryPlatform(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())

	created := createToken(t, s, `{"platform":"","key":"wg-global-key-0001"}`)
	if created.Platform != "" {
		t.Fatalf("platform = %q, want empty for a global token", created.Platform)
	}
	for _, platform := range []string{"alpha", "beta"} {
		if code := proxyStatus(t, s, platform, created.Key); code != http.StatusOK {
			t.Fatalf("global token rejected by %s: %d", platform, code)
		}
	}
	rows, _ := listTokens(t, s)
	row := findToken(rows, created.ID)
	if row == nil || row.Platform != "" || row.Source != "store" {
		t.Fatalf("global row = %+v", row)
	}
}

func TestConfigTokenIsListedButNotDeletable(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	rows, _ := listTokens(t, s)

	var alpha *tokenView
	for i := range rows {
		if rows[i].Source == "config" && rows[i].Platform == "alpha" {
			alpha = &rows[i]
		}
	}
	if alpha == nil {
		t.Fatalf("config key for alpha not listed: %+v", rows)
	}
	if alpha.Hint != "CONF…EY-A" {
		t.Fatalf("config hint = %q, want CONF…EY-A", alpha.Hint)
	}
	if alpha.Created != "" {
		t.Fatalf("config row should omit created: %+v", *alpha)
	}

	rec := consoleRequest(t, s, http.MethodDelete, "/api/tokens?id="+alpha.ID, "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "config_managed") {
		t.Fatalf("DELETE config token = %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "config.yaml") {
		t.Fatalf("config_managed message does not point at the config file: %s", rec.Body.String())
	}
	rows, _ = listTokens(t, s)
	if findToken(rows, alpha.ID) == nil {
		t.Fatal("config token disappeared after a refused delete")
	}
	if code := proxyStatus(t, s, "alpha", "CONFIG-KEY-A"); code != http.StatusOK {
		t.Fatalf("config key stopped working: %d", code)
	}
}

func TestGlobalConfigTokenIsListedAndProtected(t *testing.T) {
	cfg := tokenTestConfig()
	cfg.Auth.Token = "GLOBAL-CONFIG-TOKEN"
	s := newTestServer(t, cfg)

	rows, _ := listTokens(t, s)
	var global *tokenView
	for i := range rows {
		if rows[i].Source == "config" && rows[i].Platform == "" {
			global = &rows[i]
		}
	}
	if global == nil {
		t.Fatalf("auth.token not listed: %+v", rows)
	}
	if global.Hint != keyHint([]string{"GLOBAL-CONFIG-TOKEN"}) {
		t.Fatalf("global config hint = %q", global.Hint)
	}
	rec := consoleRequest(t, s, http.MethodDelete, "/api/tokens?id="+global.ID, "")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "config_managed") {
		t.Fatalf("DELETE global config token = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestTokenStoreSurvivesRestart(t *testing.T) {
	dir := testutil.TempDir(t)

	cfg1 := tokenTestConfig()
	cfg1.SessionDir = dir
	first := newTestServer(t, cfg1)
	created := createToken(t, first, `{"platform":"alpha","key":"wg-persisted-key-01"}`)
	if code := proxyStatus(t, first, "alpha", created.Key); code != http.StatusOK {
		t.Fatalf("token unusable before restart: %d", code)
	}

	// A second server over the same session dir is what a restart looks like.
	cfg2 := tokenTestConfig()
	cfg2.SessionDir = dir
	second := newTestServer(t, cfg2)

	rows, _ := listTokens(t, second)
	row := findToken(rows, created.ID)
	if row == nil || row.Source != "store" {
		t.Fatalf("token did not survive reload: %+v", rows)
	}
	if row.Hint != created.Hint {
		t.Fatalf("hint changed across restart: %q != %q", row.Hint, created.Hint)
	}
	if code := proxyStatus(t, second, "alpha", created.Key); code != http.StatusOK {
		t.Fatalf("persisted token rejected after restart: %d", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "tokens.json")); err != nil {
		t.Fatalf("tokens.json missing from the session dir: %v", err)
	}
	// An unused token must not persist a zero timestamp (omitempty does not work
	// on time.Time, so the field uses omitzero).
	raw, err := os.ReadFile(filepath.Join(dir, "tokens.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "0001-01-01") {
		t.Fatalf("a zero last_used was persisted: %s", raw)
	}
}

// A fixed "<path>.tmp" temp file made every later write fail once one stale
// leftover existed, and made two instances in one session dir fight over the
// same name. Write on top of a leftover that cannot be opened and confirm the
// store still saves.
func TestTokenStoreIgnoresAStaleTempLeftover(t *testing.T) {
	dir := testutil.TempDir(t)
	cfg := tokenTestConfig()
	cfg.SessionDir = dir
	s := newTestServer(t, cfg)

	// What a crashed Windows run leaves behind: the temp path exists as a
	// directory, so any attempt to open it as a file is refused.
	stale := filepath.Join(dir, "tokens.json.tmp")
	if err := os.Mkdir(stale, 0o700); err != nil {
		t.Fatal(err)
	}

	created := createToken(t, s, `{"platform":"alpha","key":"wg-survives-stale-tmp"}`)
	if created.ID == "" {
		t.Fatal("no token id returned")
	}
	if code := proxyStatus(t, s, "alpha", created.Key); code != http.StatusOK {
		t.Fatalf("token unusable after a stale temp leftover: %d", code)
	}

	// The real file must be the only thing written; no temp files linger.
	// "sessions" is the vault directory the server also creates.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		switch e.Name() {
		case "tokens.json", "sessions", "tokens.json.tmp",
			// The persisted request log (P1-26) also lives in the session dir.
			reqLogFileName:
		default:
			t.Fatalf("unexpected leftover file %q", e.Name())
		}
	}
}

func TestTokenPlaintextNeverLeavesTheCreateResponse(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	const secret = "sk-should-never-appear-9999"

	created := createToken(t, s, `{"platform":"alpha","key":"`+secret+`"}`)
	if created.Key != secret {
		t.Fatalf("create response key = %q", created.Key)
	}

	for _, path := range []string{"/api/tokens", "/api/state", "/api/logs", "/api/requests"} {
		rec := consoleRequest(t, s, http.MethodGet, path, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("GET %s leaked the plaintext token: %s", path, rec.Body.String())
		}
	}
	rows, raw := listTokens(t, s)
	if row := findToken(rows, created.ID); row == nil || row.Hint != keyHint([]string{secret}) {
		t.Fatalf("hint not shown for the stored token: %+v", rows)
	}
	if !strings.Contains(raw, keyHint([]string{secret})) {
		t.Fatalf("listing lacks the hint: %s", raw)
	}
}

func TestTokenRequestErrors(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())

	cases := []struct {
		name   string
		method string
		target string
		body   string
		status int
		code   string
	}{
		{"unknown platform", http.MethodPost, "/api/tokens", `{"platform":"nope","key":"k"}`, http.StatusBadRequest, "invalid_request"},
		{"short hand-typed key", http.MethodPost, "/api/tokens", `{"key":"abc"}`, http.StatusBadRequest, "invalid_request"},
		{"bad json", http.MethodPost, "/api/tokens", `{`, http.StatusBadRequest, "invalid_request"},
		{"delete without id", http.MethodDelete, "/api/tokens", "", http.StatusBadRequest, "invalid_request"},
		{"delete unknown id", http.MethodDelete, "/api/tokens?id=tok_nope", "", http.StatusNotFound, "not_found"},
	}
	for _, tc := range cases {
		rec := consoleRequest(t, s, tc.method, tc.target, tc.body)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), `"code":"`+tc.code+`"`) {
			t.Fatalf("%s: status=%d body=%s (want %d %s)", tc.name, rec.Code, rec.Body.String(), tc.status, tc.code)
		}
	}

	// PUT is not part of the API.
	if rec := consoleRequest(t, s, http.MethodPut, "/api/tokens", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /api/tokens = %d", rec.Code)
	}
	// The token surface stays loopback-only, like the other console routes.
	r := httptest.NewRequest(http.MethodGet, "/api/tokens", nil)
	r.Host = "192.168.1.9:8787"
	r.RemoteAddr = "127.0.0.1:55555"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-loopback GET /api/tokens = %d", rec.Code)
	}
}

// A corrupt tokens.json must not take the gateway down or be silently
// overwritten: the config keys keep working and the broken file is left for the
// user to inspect.
func TestCorruptTokenStoreIsReportedNotSilentlyReset(t *testing.T) {
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := tokenTestConfig()
	cfg.SessionDir = dir

	s, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), "test")
	if err != nil {
		t.Fatalf("New with a corrupt token store: %v", err)
	}
	if code := proxyStatus(t, s, "alpha", "CONFIG-KEY-A"); code != http.StatusOK {
		t.Fatalf("config key rejected with a corrupt token store: %d", code)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "{not json" {
		t.Fatalf("corrupt store was overwritten: %q", raw)
	}
}
