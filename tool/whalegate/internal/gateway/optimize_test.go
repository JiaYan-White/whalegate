package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"whalegate/internal/config"
	"whalegate/internal/testutil"
)

func TestRateLimiterTokenBucket(t *testing.T) {
	l := newRateLimiter(60) // burst clamped to 5
	now := time.Now()
	for i := 0; i < 5; i++ {
		if ok, _ := l.allow(now); !ok {
			t.Fatalf("allow #%d failed while burst remained", i)
		}
	}
	if ok, wait := l.allow(now); ok || wait <= 0 {
		t.Fatalf("6th allow = (%v, %v), want refused with positive wait", ok, wait)
	}
	if ok, _ := l.allow(now.Add(2 * time.Second)); !ok {
		t.Fatal("token bucket did not refill after 2s at 60 rpm")
	}
}

func TestAutoRouteFailoverAuthAndState(t *testing.T) {
	var callsA atomic.Int32
	upA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		callsA.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"boom"}`))
	}))
	defer upA.Close()
	upB := fakeResponsesUpstream(t)
	defer upB.Close()

	cfg := baseConfig(
		config.Platform{
			Name: "a", Type: "openai_responses", BaseURL: upA.URL,
			Keys: []string{"KA"}, Models: []string{"m"},
			Accounts: []config.Account{{Label: "main", APIKey: "UPSTREAM"}},
		},
		config.Platform{
			Name: "b", Type: "openai_responses", BaseURL: upB.URL,
			Keys: []string{"KB"}, Models: []string{"m"},
			Accounts: []config.Account{{Label: "main", APIKey: "UPSTREAM"}},
		},
	)
	cfg.Auto = config.AutoConfig{
		Enabled: true, Keys: []string{"AUTO"},
		Platforms: []string{"a", "b"}, Strategy: "failover",
	}
	s := newTestServer(t, cfg)

	do := func(method, path, body, key string) *httptest.ResponseRecorder {
		var r *http.Request
		if body == "" {
			r = httptest.NewRequest(method, path, nil)
		} else {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		}
		if key != "" {
			r.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		return rec
	}

	// A key is required, and platform keys do not open the auto route.
	if rec := do(http.MethodGet, "/auto/v1/models", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("auto without key = %d, want 401", rec.Code)
	}
	if rec := do(http.MethodGet, "/auto/v1/models", "", "KA"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("platform key on auto = %d, want 401", rec.Code)
	}
	if rec := do(http.MethodGet, "/p/a/v1/models", "", "AUTO"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("auto key on platform = %d, want 401", rec.Code)
	}
	models := do(http.MethodGet, "/auto/v1/models", "", "AUTO")
	if models.Code != http.StatusOK || !strings.Contains(models.Body.String(), `"m"`) {
		t.Fatalf("auto models = %d %s", models.Code, models.Body.String())
	}

	// Streaming request: a returns 500, auto must fail over to b before any
	// event is written, so the client sees a normal 200 SSE stream from b.
	rec := do(http.MethodPost, "/auto/v1/responses",
		`{"model":"m","stream":true,"input":"hi"}`, "AUTO")
	if rec.Code != http.StatusOK {
		t.Fatalf("auto stream status = %d body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "你好") || !strings.Contains(rec.Body.String(), "response.completed") {
		t.Fatalf("auto stream did not come from b:\n%s", rec.Body.String())
	}
	if callsA.Load() < 1 {
		t.Fatalf("platform a was not tried (calls=%d)", callsA.Load())
	}
	got := s.reqlog.Recent(1)
	if len(got) != 1 {
		t.Fatalf("reqlog holds %d records, want 1", len(got))
	}
	g := got[0]
	if g.Platform != "auto" || g.RoutePlatform != "b" || g.Model != "m" ||
		g.Status != http.StatusOK || g.Account != "main" || g.InputTokens != 11 || g.OutputTokens != 7 {
		t.Fatalf("auto request record = %+v", g)
	}

	// The failed platform is marked cooling and visible in /api/state.
	state := consoleRequest(t, s, http.MethodGet, "/api/state", "")
	if state.Code != http.StatusOK {
		t.Fatalf("state = %d %s", state.Code, state.Body.String())
	}
	var st stateResponse
	if err := json.Unmarshal(state.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if st.Auto == nil || !st.Auto.Enabled || len(st.Auto.Models) != 1 || st.Auto.Models[0] != "m" {
		t.Fatalf("state auto = %+v", st.Auto)
	}
	if len(st.Platforms) != 2 {
		t.Fatalf("state platforms = %d, want 2", len(st.Platforms))
	}
	for _, row := range st.Platforms {
		if row.Health == nil {
			t.Fatalf("platform %s has no health snapshot", row.Name)
		}
		switch row.Name {
		case "a":
			if row.Health.Status != "cooling" || row.Health.LastError == "" {
				t.Fatalf("platform a health = %+v, want cooling with last_error", row.Health)
			}
		case "b":
			if row.Health.Status != "ok" {
				t.Fatalf("platform b health = %+v, want ok", row.Health)
			}
		}
	}

	// Virtual model "auto" resolves to a concrete model; a is cooling so b is
	// preferred and the record shows the rewritten model.
	rec = do(http.MethodPost, "/auto/v1/responses",
		`{"model":"auto","stream":true,"input":"hi"}`, "AUTO")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "你好") {
		t.Fatalf("virtual auto model = %d %s", rec.Code, rec.Body.String())
	}
	if g := s.reqlog.Recent(1)[0]; g.Model != "m" || g.RoutePlatform != "b" {
		t.Fatalf("virtual auto record = %+v", g)
	}

	// Unknown models are rejected before any upstream call.
	rec = do(http.MethodPost, "/auto/v1/responses",
		`{"model":"nope","stream":true,"input":"hi"}`, "AUTO")
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "model_not_found") {
		t.Fatalf("unknown model = %d %s", rec.Code, rec.Body.String())
	}

	// Console-issued token scoped to "auto" works on /auto/v1 only.
	created := consoleRequest(t, s, http.MethodPost, "/api/tokens", `{"platform":"auto","label":"t"}`)
	if created.Code != http.StatusOK {
		t.Fatalf("create auto token = %d %s", created.Code, created.Body.String())
	}
	var tc tokenCreatedResponse
	if err := json.Unmarshal(created.Body.Bytes(), &tc); err != nil || tc.Key == "" {
		t.Fatalf("decode created token: %v (%s)", err, created.Body.String())
	}
	if rec := do(http.MethodGet, "/auto/v1/models", "", tc.Key); rec.Code != http.StatusOK {
		t.Fatalf("auto-scoped token on auto = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, "/p/b/v1/models", "", tc.Key); rec.Code != http.StatusUnauthorized {
		t.Fatalf("auto-scoped token on platform = %d, want 401", rec.Code)
	}
}

func TestAutoRouteNonStreamFailoverHonorsRetryAfter(t *testing.T) {
	var badCalls atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badCalls.Add(1)
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"slow down"}`))
	}))
	defer bad.Close()
	good := keyedUpstream(t, "SECRET")
	defer good.Close()

	cfg := baseConfig(
		config.Platform{
			Name: "bad", Type: "openai_chat", BaseURL: bad.URL,
			Keys: []string{"K1"}, Models: []string{"m"},
			Accounts: []config.Account{{Label: "main", APIKey: "SECRET"}},
		},
		config.Platform{
			Name: "good", Type: "openai_chat", BaseURL: good.URL,
			Keys: []string{"K2"}, Models: []string{"m"},
			Accounts: []config.Account{{Label: "main", APIKey: "SECRET"}},
		},
	)
	cfg.Auto = config.AutoConfig{Enabled: true, Keys: []string{"AUTO"}}
	s := newTestServer(t, cfg)

	r := httptest.NewRequest(http.MethodPost, "/auto/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"ping"}]}`))
	r.Header.Set("Authorization", "Bearer AUTO")
	r.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "pong") {
		t.Fatalf("auto non-stream failover = %d %s", rec.Code, rec.Body.String())
	}
	if badCalls.Load() != 1 {
		t.Fatalf("bad platform calls = %d, want 1", badCalls.Load())
	}
	if g := s.reqlog.Recent(1)[0]; g.Platform != "auto" || g.RoutePlatform != "good" || g.Status != 200 {
		t.Fatalf("record = %+v", g)
	}
	// Retry-After: 2 shortened the platform cooldown instead of 30s.
	badRoute := s.byName["bad"]
	badRoute.healthMu.Lock()
	until := badRoute.coolUntil
	badRoute.healthMu.Unlock()
	remaining := time.Until(until)
	if remaining <= 0 || remaining > 5*time.Second {
		t.Fatalf("cooldown from Retry-After = %v, want roughly 2s", remaining)
	}
}

func TestAutoDisabledReturnsNotFound(t *testing.T) {
	s := newTestServer(t, baseConfig())
	r := httptest.NewRequest(http.MethodGet, "/auto/v1/models", nil)
	r.Header.Set("Authorization", "Bearer whatever")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "auto_disabled") {
		t.Fatalf("disabled auto = %d %s", rec.Code, rec.Body.String())
	}
}

func TestPlatformRPMLimitReturns429WithRetryAfter(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	cfg := baseConfig(config.Platform{
		Name: "p", Type: "openai_chat", BaseURL: up.URL,
		Keys: []string{"LOCAL"}, Models: []string{"m"}, RPM: 1,
		Accounts: []config.Account{{Label: "main", APIKey: "SECRET"}},
	})
	s := newTestServer(t, cfg)
	send := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/p/p/v1/chat/completions",
			strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"ping"}]}`))
		r.Header.Set("Authorization", "Bearer LOCAL")
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		return rec
	}
	if rec := send(); rec.Code != http.StatusOK {
		t.Fatalf("first request = %d %s", rec.Code, rec.Body.String())
	}
	rec := send()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second request = %d %s, want 429", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "platform_rate_limited") {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 response is missing Retry-After")
	}
}

func TestPlatformConcurrentStreamLimit(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer up.Close()
	cfg := baseConfig(config.Platform{
		Name: "p", Type: "openai_chat", BaseURL: up.URL,
		Keys: []string{"LOCAL"}, Models: []string{"m"}, MaxConcurrentStreams: 1,
		Accounts: []config.Account{{Label: "main", APIKey: "SECRET"}},
	})
	s := newTestServer(t, cfg)

	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		r := httptest.NewRequest(http.MethodPost, "/p/p/v1/chat/completions",
			strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer LOCAL")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		done <- rec
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first stream never reached the upstream")
	}

	r2 := httptest.NewRequest(http.MethodPost, "/p/p/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	r2.Header.Set("Authorization", "Bearer LOCAL")
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, r2)
	if rec2.Code != http.StatusTooManyRequests || !strings.Contains(rec2.Body.String(), "platform_busy") {
		t.Fatalf("second concurrent stream = %d %s, want 429 platform_busy", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("Retry-After") == "" {
		t.Fatal("platform_busy response is missing Retry-After")
	}
	close(release)
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hi") {
			t.Fatalf("first stream = %d %s", rec.Code, rec.Body.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first stream did not finish after release")
	}
}

func TestStreamFirstByteTimeout(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		// Send headers but never a single SSE event; the gateway should cancel.
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer up.Close()
	cfg := baseConfig(config.Platform{
		Name: "slow", Type: "openai_chat", BaseURL: up.URL,
		Keys: []string{"LOCAL"}, Models: []string{"m"},
		FirstByteTimeout: config.Duration(80 * time.Millisecond),
		Accounts:         []config.Account{{Label: "main", APIKey: "SECRET"}},
	})
	s := newTestServer(t, cfg)

	r := httptest.NewRequest(http.MethodPost, "/p/slow/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	r.Header.Set("Authorization", "Bearer LOCAL")
	rec := httptest.NewRecorder()
	start := time.Now()
	s.Handler().ServeHTTP(rec, r)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("first-byte timeout took %v, want under 1s", elapsed)
	}
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d body = %s, want 502", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "no first byte") {
		t.Fatalf("body = %s, want first-byte explanation", rec.Body.String())
	}
}

func TestUsageStatsPersistAcrossRestart(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	dir := testutil.TempDir(t)
	cfg := baseConfig(config.Platform{
		Name: "p", Type: "openai_chat", BaseURL: up.URL,
		Keys: []string{"LOCAL"}, Models: []string{"m"},
		Accounts: []config.Account{{Label: "main", APIKey: "SECRET"}},
	})
	cfg.SessionDir = dir
	s := newTestServer(t, cfg)
	r := httptest.NewRequest(http.MethodPost, "/p/p/v1/chat/completions",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"ping"}]}`))
	r.Header.Set("Authorization", "Bearer LOCAL")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("request = %d %s", rec.Code, rec.Body.String())
	}

	statsRec := consoleRequest(t, s, http.MethodGet, "/api/stats?days=3", "")
	if statsRec.Code != http.StatusOK {
		t.Fatalf("GET /api/stats = %d %s", statsRec.Code, statsRec.Body.String())
	}
	var stats statsResponse
	if err := json.Unmarshal(statsRec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode stats: %v", err)
	}
	if stats.Days != 3 || len(stats.Series) != 3 {
		t.Fatalf("stats days/series = %d/%d, want 3/3", stats.Days, len(stats.Series))
	}
	if stats.Totals.Requests != 1 || stats.Totals.OK != 1 ||
		stats.Totals.InputTokens != 1 || stats.Totals.OutputTokens != 1 {
		t.Fatalf("stats totals = %+v", stats.Totals)
	}
	if stats.Platforms["p"].Requests != 1 || stats.Series[2].Requests != 1 {
		t.Fatalf("platform/series stats = %+v / %+v", stats.Platforms, stats.Series[2])
	}
	// Embedded bucket fields must be flattened in JSON for the console page.
	raw := consoleRequest(t, s, http.MethodGet, "/api/stats?days=1", "")
	if !strings.Contains(raw.Body.String(), `"date":`) || !strings.Contains(raw.Body.String(), `"requests":1`) {
		t.Fatalf("stats JSON shape = %s", raw.Body.String())
	}

	s.stats.Close()
	usagePath := filepath.Join(dir, "usage.json")
	if data, err := os.ReadFile(usagePath); err != nil || !strings.Contains(string(data), `"p"`) {
		t.Fatalf("usage.json after Close: err=%v data=%s", err, data)
	}

	// A fresh server on the same session dir sees the persisted totals.
	cfg2 := baseConfig(config.Platform{
		Name: "p", Type: "openai_chat", BaseURL: up.URL,
		Keys: []string{"LOCAL"}, Models: []string{"m"},
		Accounts: []config.Account{{Label: "main", APIKey: "SECRET"}},
	})
	cfg2.SessionDir = dir
	s2 := newTestServer(t, cfg2)
	loaded := consoleRequest(t, s2, http.MethodGet, "/api/stats?days=7", "")
	var stats2 statsResponse
	if err := json.Unmarshal(loaded.Body.Bytes(), &stats2); err != nil {
		t.Fatalf("decode reloaded stats: %v", err)
	}
	if stats2.Totals.Requests != 1 || stats2.Totals.InputTokens != 1 {
		t.Fatalf("reloaded totals = %+v, want persisted 1 request", stats2.Totals)
	}
	s2.stats.Close()

	if rec := consoleRequest(t, s, http.MethodPost, "/api/stats", "{}"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/stats = %d, want 405", rec.Code)
	}
	off := httptest.NewRequest(http.MethodGet, "/api/stats", nil)
	off.Host = "evil.example:8787"
	off.RemoteAddr = "127.0.0.1:55555"
	offRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(offRec, off)
	if offRec.Code != http.StatusForbidden {
		t.Fatalf("off-host /api/stats = %d, want 403", offRec.Code)
	}
}

func TestRouteSupportsModelUsesDiscoveredCatalog(t *testing.T) {
	s := &Server{models: newModelCache()}
	r := &platformRoute{cfg: &config.Platform{Name: "p"}}
	// Before discovery an empty list stays permissive, so auto still works.
	if !s.routeSupportsModel(r, "anything") {
		t.Fatal("empty config before discovery should be permissive")
	}
	s.models.set("p", []string{"m1"}, nil)
	if !s.routeSupportsModel(r, "m1") {
		t.Fatal("discovered model was not accepted")
	}
	if s.routeSupportsModel(r, "m2") {
		t.Fatal("undiscovered model should be rejected once the catalog is known")
	}
	// A static list remains authoritative.
	r.cfg.Models = []string{"declared"}
	if !s.routeSupportsModel(r, "declared") || s.routeSupportsModel(r, "m1") {
		t.Fatal("configured models should override the discovered list")
	}
}

func TestModelDiscoveryRefreshAndState(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer SECRET" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"zeta"},{"id":"alpha"},{"id":"alpha"}]}`))
	}))
	defer up.Close()
	cfg := baseConfig(config.Platform{
		Name: "p", Type: "openai_chat", BaseURL: up.URL,
		Keys: []string{"LOCAL"}, Models: []string{"declared"},
		Accounts: []config.Account{{Label: "main", APIKey: "SECRET"}},
	})
	s := newTestServer(t, cfg)

	rec := consoleRequest(t, s, http.MethodPost, "/api/models/refresh?platform=p", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh = %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		OK     bool     `json:"ok"`
		Models []string `json:"models"`
		Count  int      `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode refresh: %v (%s)", err, rec.Body.String())
	}
	if !out.OK || out.Count != 2 || len(out.Models) != 2 || out.Models[0] != "alpha" || out.Models[1] != "zeta" {
		t.Fatalf("refresh response = %+v", out)
	}

	state := consoleRequest(t, s, http.MethodGet, "/api/state", "")
	var st stateResponse
	if err := json.Unmarshal(state.Body.Bytes(), &st); err != nil {
		t.Fatalf("decode state: %v", err)
	}
	if len(st.Platforms) != 1 || st.Platforms[0].Discovered == nil {
		t.Fatalf("state platform discovered = %+v", st.Platforms)
	}
	d := st.Platforms[0].Discovered
	if len(d.Models) != 2 || d.Models[0] != "alpha" || d.FetchedAt == "" || d.Error != "" {
		t.Fatalf("discovered = %+v", d)
	}

	if rec := consoleRequest(t, s, http.MethodPost, "/api/models/refresh?platform=nope", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("refresh unknown platform = %d, want 404", rec.Code)
	}
	if rec := consoleRequest(t, s, http.MethodPost, "/api/models/refresh", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("refresh without platform = %d, want 400", rec.Code)
	}
	// State-changing console route still requires the local header.
	noHeader := httptest.NewRequest(http.MethodPost, "/api/models/refresh?platform=p", nil)
	noHeader.Host = "127.0.0.1:8787"
	noHeader.RemoteAddr = "127.0.0.1:55555"
	noHeaderRec := httptest.NewRecorder()
	s.Handler().ServeHTTP(noHeaderRec, noHeader)
	if noHeaderRec.Code != http.StatusForbidden {
		t.Fatalf("refresh without X-Whalegate = %d, want 403", noHeaderRec.Code)
	}
}
