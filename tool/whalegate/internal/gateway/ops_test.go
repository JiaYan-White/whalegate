package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"whalegate/internal/config"
	"whalegate/internal/ir"
)

// P1-21: a console token with rpm=1 may authenticate and use the platform once
// per minute; the second request in the same minute is refused with a 429 and a
// Retry-After header, while the config key keeps working.
func TestTokenRPMIsEnforced(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	created := createToken(t, s, `{"platform":"alpha","key":"wg-rpm-key","limits":{"rpm":1}}`)
	if code := proxyStatus(t, s, "alpha", created.Key); code != http.StatusOK {
		t.Fatalf("first request should pass, got %d", code)
	}
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "/p/alpha/v1/models", nil)
	r.Header.Set("Authorization", "Bearer "+created.Key)
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request = %d body=%s, want 429", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 should carry Retry-After")
	}
	if code := proxyStatus(t, s, "alpha", "CONFIG-KEY-A"); code != http.StatusOK {
		t.Fatalf("config key must stay unlimited, got %d", code)
	}
}

// daily_requests is a day window: once spent, further requests are refused even
// on a new minute.
func TestTokenDailyQuotaIsEnforced(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	created := createToken(t, s, `{"platform":"alpha","key":"wg-day-key","limits":{"daily_requests":1}}`)
	if code := proxyStatus(t, s, "alpha", created.Key); code != http.StatusOK {
		t.Fatalf("first request should pass, got %d", code)
	}
	// Pretend the minute rolled over: a rate window must not matter here.
	s.keyUsage.mu.Lock()
	if v := s.keyUsage.byID[created.ID]; v != nil {
		v.minute = -1
	}
	s.keyUsage.mu.Unlock()
	if code := proxyStatus(t, s, "alpha", created.Key); code != http.StatusTooManyRequests {
		t.Fatalf("daily quota should still refuse, got %d", code)
	}
}

// P1-23: PATCH edits label/disabled/expiry/limits; a disabled token no longer
// authenticates, and re-enabling restores it.
func TestTokenPatchDisableAndLimits(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	created := createToken(t, s, `{"platform":"alpha","key":"wg-patch-key"}`)
	url := "/api/tokens?id=" + created.ID

	rec := consoleRequest(t, s, http.MethodPatch, url,
		`{"label":"laptop","disabled":true,"expires_in_days":30,"limits":{"tpm":1000}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH = %d body=%s", rec.Code, rec.Body.String())
	}
	var view tokenView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Label != "laptop" || !view.Disabled || view.Limits == nil || view.Limits.TPM != 1000 {
		t.Fatalf("unexpected view: %+v", view)
	}
	if view.ExpiresAt == "" {
		t.Error("expires_at should be set")
	}
	if code := proxyStatus(t, s, "alpha", created.Key); code != http.StatusUnauthorized {
		t.Fatalf("disabled token = %d, want 401", code)
	}

	rec = consoleRequest(t, s, http.MethodPatch, url, `{"disabled":false,"clear_expiry":true,"limits":{}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH re-enable = %d body=%s", rec.Code, rec.Body.String())
	}
	if code := proxyStatus(t, s, "alpha", created.Key); code != http.StatusOK {
		t.Fatalf("re-enabled token = %d", code)
	}
	tokens, _ := listTokens(t, s)
	var found bool
	for _, tk := range tokens {
		if tk.ID != created.ID {
			continue
		}
		found = true
		if tk.Limits != nil || tk.ExpiresAt != "" {
			t.Fatalf("limits/expiry should be cleared: %+v", tk)
		}
	}
	if !found {
		t.Fatal("patched token missing from list")
	}
}

func TestTokenPatchRejectsConfigTokensAndBadLimits(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	cfgID := configTokenID("alpha", "CONFIG-KEY-A")
	if rec := consoleRequest(t, s, http.MethodPatch, "/api/tokens?id="+cfgID, `{"disabled":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("config token PATCH = %d, want 400", rec.Code)
	}
	created := createToken(t, s, `{"platform":"alpha","key":"wg-neg-key"}`)
	if rec := consoleRequest(t, s, http.MethodPatch, "/api/tokens?id="+created.ID, `{"limits":{"rpm":-1}}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("negative limit = %d, want 400", rec.Code)
	}
	if rec := consoleRequest(t, s, http.MethodPatch, "/api/tokens?id=nope", `{"label":"x"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id = %d, want 404", rec.Code)
	}
}

// Revoke-all removes every console token but leaves config keys alone.
func TestTokenRevokeAll(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	a := createToken(t, s, `{"platform":"alpha","key":"wg-rev-a"}`)
	createToken(t, s, `{"platform":"beta","key":"wg-rev-b"}`)
	rec := consoleRequest(t, s, http.MethodPost, "/api/tokens/revoke-all", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke-all = %d body=%s", rec.Code, rec.Body.String())
	}
	if code := proxyStatus(t, s, "alpha", a.Key); code != http.StatusUnauthorized {
		t.Fatalf("revoked token = %d, want 401", code)
	}
	if code := proxyStatus(t, s, "alpha", "CONFIG-KEY-A"); code != http.StatusOK {
		t.Fatalf("config key = %d, want 200", code)
	}
	// Revoked rows stay (disabled) and the config keys still list alongside.
	rows, _ := listTokens(t, s)
	for _, tk := range rows {
		if tk.Source == "store" && !tk.Disabled {
			t.Fatalf("row %s still enabled after revoke-all", tk.ID)
		}
	}
}

// Expired tokens never authenticate, even while still stored.
func TestTokenExpiry(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	now := time.Now()
	if err := s.tokens.add(tokenEntry{ID: "exp1", Platform: "alpha", Key: "wg-expired", Created: now, ExpiresAt: now.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if code := proxyStatus(t, s, "alpha", "wg-expired"); code != http.StatusUnauthorized {
		t.Fatalf("expired token = %d, want 401", code)
	}
}

// The router resolves aliases: a global alias may retarget a model and pin auto
// to a platform.
func TestModelAliasResolution(t *testing.T) {
	cfg := baseConfig(
		config.Platform{
			Name: "alpha", Type: "openai_responses", BaseURL: "http://127.0.0.1:1",
			Keys: []string{"KA"}, Models: []string{"beta/m1"},
			Accounts: []config.Account{{Label: "main", APIKey: "upstream"}},
		},
		config.Platform{
			Name: "beta", Type: "openai_responses", BaseURL: "http://127.0.0.1:1",
			Keys: []string{"KB"}, Models: []string{"m1"},
			Accounts: []config.Account{{Label: "main", APIKey: "upstream"}},
		},
	)
	cfg.Auto = config.AutoConfig{Enabled: true, Keys: []string{"AUTO"}}
	cfg.ModelMap = map[string]string{
		"gpt-4o": "m1",
		"sneaky": "beta/m1",
		"chain":  "gpt-4o",
	}
	s := newTestServer(t, cfg)

	req := &ir.Request{Model: "gpt-4o"}
	if got, pin := s.resolveAutoModel(req); got != "gpt-4o" || pin != nil || req.Model != "m1" {
		t.Fatalf("alias: requested=%q pin=%v model=%q", got, pin, req.Model)
	}
	req = &ir.Request{Model: "chain"}
	s.resolveAutoModel(req)
	if req.Model != "m1" {
		t.Fatalf("chained alias model = %q, want m1", req.Model)
	}
	req = &ir.Request{Model: "sneaky"}
	_, pin := s.resolveAutoModel(req)
	if req.Model != "m1" || pin == nil || pin.cfg.Name != "beta" {
		t.Fatalf("pinned alias: model=%q pin=%v", req.Model, pin)
	}
}

// Cycle safety: a pair of aliases that point at each other must terminate.
func TestModelAliasCycleTerminates(t *testing.T) {
	m, err := compileModelMap(map[string]string{"a": "b", "b": "a"}, "test")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := m.lookup("a")
	if got != "a" && got != "b" {
		t.Fatalf("cycle escaped its members: %q", got)
	}
}

// Metrics and the diagnostic bundle are reachable and carry no secrets.
func TestConsoleMetricsAndDiag(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	rec := consoleRequest(t, s, http.MethodGet, "/api/metrics", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "whalegate_up 1") || !strings.Contains(body, `whalegate_route_ttfb_ms{platform="alpha"}`) {
		t.Fatalf("unexpected metrics:\n%s", body)
	}
	rec = consoleRequest(t, s, http.MethodGet, "/api/diag", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("diag = %d", rec.Code)
	}
	if !strings.Contains(rec.Header().Get("Content-Disposition"), "whalegate-diag.json") {
		t.Error("diag should download as whalegate-diag.json")
	}
	if strings.Contains(rec.Body.String(), "upstream") {
		t.Errorf("diag leaked an upstream key:\n%s", rec.Body.String())
	}
	proxyStatus(t, s, "alpha", "CONFIG-KEY-A")
	rec = consoleRequest(t, s, http.MethodGet, "/api/requests?source=persisted", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/p/alpha/v1/models") {
		t.Fatalf("persisted requests = %d body=%s", rec.Code, rec.Body.String())
	}
}

// P1-18: quality ordering places a route with a lower measured TTFB first.
func TestOrderByQuality(t *testing.T) {
	now := time.Now()
	a := &platformRoute{cfg: &config.Platform{Name: "a"}}
	b := &platformRoute{cfg: &config.Platform{Name: "b"}}
	a.stats = routeStats{ttfbMS: 900, errRate: 0, samples: 5, lastSeen: now}
	b.stats = routeStats{ttfbMS: 120, errRate: 0, samples: 5, lastSeen: now}
	got := orderByQuality(now, []*platformRoute{a, b})
	if got[0] != b || got[1] != a {
		t.Fatalf("order = %s,%s", got[0].cfg.Name, got[1].cfg.Name)
	}
	redacted := redactSecrets("calling with sk-abcdef123456789 and ok")
	if strings.Contains(redacted, "abcdef123456789") {
		t.Fatalf("not redacted: %s", redacted)
	}
}

// A quota is charged only for work that a client's retry will not repeat:
// a platform rate-limit (refused locally, no upstream call) leaves the key's
// allowance untouched, so a blocked retry loop cannot drain a daily budget.
func TestRateLimitedTurnDoesNotChargeKey(t *testing.T) {
	s := newTestServer(t, tokenTestConfig())
	created := createToken(t, s, `{"platform":"alpha","key":"wg-refund-key","limits":{"daily_requests":5}}`)

	s.byName["alpha"].cfg.RPM = 1
	// The bucket starts with a burst, so drain it first: the next call is refused.
	s.byName["alpha"].limiter = newRateLimiter(1)
	for i := 0; i < 5; i++ {
		if ok, _ := s.byName["alpha"].limiter.allow(time.Now()); !ok {
			break
		}
	}

	// The platform's own cap refuses before any upstream call.
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/p/alpha/v1/responses", strings.NewReader(`{"model":"m1"}`))
	r.Header.Set("Authorization", "Bearer "+created.Key)
	r.Header.Set("Content-Type", "application/json")
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("platform rate limit should answer 429, got %d body=%s", rec.Code, rec.Body.String())
	}

	s.keyUsage.mu.Lock()
	used := 0
	if v := s.keyUsage.byID[created.ID]; v != nil {
		used = v.requests
	}
	s.keyUsage.mu.Unlock()
	if used != 0 {
		t.Fatalf("a locally refused turn charged %d against the key, want 0", used)
	}
}
