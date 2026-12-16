package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"whalegate/internal/config"
	"whalegate/internal/ir"
)

func TestRequestLogRingKeepsNewest(t *testing.T) {
	l := newRequestLog(3)
	for i := 1; i <= 5; i++ {
		l.Add(RequestRecord{Method: http.MethodGet, Path: fmt.Sprintf("/p/x/v1/%d", i), Status: 200})
	}
	got := l.Recent(10)
	if len(got) != 3 {
		t.Fatalf("len(Recent(10)) = %d, want 3", len(got))
	}
	if got[0].Path != "/p/x/v1/3" || got[2].Path != "/p/x/v1/5" {
		t.Fatalf("ring kept the wrong records: %q .. %q", got[0].Path, got[2].Path)
	}
}

func TestRequestLogDefaultsLimitAndClear(t *testing.T) {
	l := newRequestLog(0)
	if l.size != 500 {
		t.Fatalf("newRequestLog(0).size = %d, want 500", l.size)
	}
	for i := 0; i < 10; i++ {
		l.Add(RequestRecord{Status: 200, Model: fmt.Sprintf("m%d", i)})
	}
	if got := l.Recent(2); len(got) != 2 || got[0].Model != "m8" || got[1].Model != "m9" {
		t.Fatalf("Recent(2) = %+v, want the two newest in time order", got)
	}
	if got := l.Recent(0); len(got) != 10 {
		t.Fatalf("Recent(0) = %d records, want all 10", len(got))
	}
	l.Clear()
	if got := l.Recent(10); len(got) != 0 {
		t.Fatalf("after Clear, Recent = %d records, want 0", len(got))
	}
}

func TestReqRecIsNilSafe(t *testing.T) {
	var q *reqRec
	q.setModel("m")
	q.setAccount("a")
	q.setStream(true)
	q.setUsage(&ir.Usage{InputTokens: 1, OutputTokens: 2, CachedTokens: 3})
	q.setError("boom", "went wrong")
	if got := q.snapshot(); got != (RequestRecord{}) {
		t.Fatalf("nil reqRec snapshot = %+v, want the zero value", got)
	}
	if reqRecFrom(context.Background()) != nil {
		t.Fatal("reqRecFrom on a context without a record must return nil")
	}
}

func TestReqRecContextRoundTrip(t *testing.T) {
	q := &reqRec{}
	ctx := withReqRec(context.Background(), q)
	if got := reqRecFrom(ctx); got != q {
		t.Fatalf("reqRecFrom returned %p, want %p", got, q)
	}
	q.setModel("gpt-test")
	q.setStream(true)
	q.setUsage(&ir.Usage{InputTokens: 11, OutputTokens: 7})
	out := q.snapshot()
	if out.Model != "gpt-test" || !out.Stream || out.InputTokens != 11 || out.OutputTokens != 7 {
		t.Fatalf("snapshot = %+v", out)
	}
}

func TestStatusWriterRecordsStatusAndForwardsFlush(t *testing.T) {
	rec := httptest.NewRecorder()
	sw := &statusWriter{ResponseWriter: rec, rec: &reqRec{}}
	var flusher http.Flusher = sw
	flusher.Flush()
	if !rec.Flushed {
		t.Fatal("Flush did not reach the underlying ResponseWriter")
	}
	sw.WriteHeader(http.StatusTeapot)
	sw.WriteHeader(http.StatusOK)
	if sw.status != http.StatusTeapot {
		t.Fatalf("status = %d, want the first status (418)", sw.status)
	}

	plain := httptest.NewRecorder()
	sw2 := &statusWriter{ResponseWriter: plain, rec: &reqRec{}}
	if _, err := sw2.Write([]byte("hi")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if sw2.status != http.StatusOK {
		t.Fatalf("implicit status = %d, want 200", sw2.status)
	}
}

func TestDispatchRecordsSuccessfulStream(t *testing.T) {
	up := fakeResponsesUpstream(t)
	defer up.Close()
	s := newTestServer(t, baseConfig(config.Platform{
		Name:     "openai",
		Type:     "openai_responses",
		BaseURL:  up.URL,
		Keys:     []string{"GOOD"},
		Accounts: []config.Account{{Label: "main", APIKey: "UPSTREAM"}},
	}))

	req := httptest.NewRequest(http.MethodPost, "/p/openai/v1/responses",
		strings.NewReader(`{"model":"gpt-test","stream":true,"input":"hi"}`))
	req.Header.Set("Authorization", "Bearer GOOD")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("dispatch status = %d, body = %s", rec.Code, rec.Body.String())
	}

	got := s.reqlog.Recent(10)
	if len(got) != 1 {
		t.Fatalf("reqlog holds %d records, want 1: %+v", len(got), got)
	}
	g := got[0]
	if g.Time.IsZero() {
		t.Error("record has no timestamp")
	}
	if g.DurationMS < 0 {
		t.Errorf("duration_ms = %d, want >= 0", g.DurationMS)
	}
	if g.Method != http.MethodPost || g.Path != "/p/openai/v1/responses" || g.Platform != "openai" {
		t.Errorf("method/path/platform = %s %s %s", g.Method, g.Path, g.Platform)
	}
	if g.Status != http.StatusOK {
		t.Errorf("status = %d, want 200", g.Status)
	}
	if g.Model != "gpt-test" {
		t.Errorf("model = %q, want gpt-test", g.Model)
	}
	if !g.Stream {
		t.Error("stream = false, want true")
	}
	if g.Account != "main" {
		t.Errorf("account = %q, want main", g.Account)
	}
	if g.InputTokens != 11 || g.OutputTokens != 7 {
		t.Errorf("usage = %d/%d, want 11/7", g.InputTokens, g.OutputTokens)
	}
	if g.ClientKey == "" {
		t.Error("client_key is empty, want a masked hint")
	}
	if strings.Contains(g.ClientKey, "GOOD") {
		t.Errorf("client_key leaks the token: %q", g.ClientKey)
	}
	if g.Error != "" || g.ErrorCode != "" {
		t.Errorf("successful request recorded error %q/%q", g.ErrorCode, g.Error)
	}
}

func TestDispatchRecordsNonStreamUsage(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, baseConfig(config.Platform{
		Name:     "openrouter",
		Type:     "openai_chat",
		BaseURL:  up.URL,
		Keys:     []string{"LOCAL"},
		Accounts: []config.Account{{Label: "main", APIKey: "SECRET"}},
	}))

	req := httptest.NewRequest(http.MethodPost, "/p/openrouter/v1/chat/completions",
		strings.NewReader(`{"model":"m1","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer LOCAL")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("dispatch status = %d, body = %s", rec.Code, rec.Body.String())
	}

	got := s.reqlog.Recent(1)
	if len(got) != 1 {
		t.Fatalf("reqlog holds %d records, want 1", len(got))
	}
	g := got[0]
	if g.Stream {
		t.Error("stream = true, want false")
	}
	if g.Model != "m1" || g.Account != "main" || g.Status != http.StatusOK {
		t.Errorf("model/account/status = %q/%q/%d", g.Model, g.Account, g.Status)
	}
	if g.InputTokens != 1 || g.OutputTokens != 1 {
		t.Errorf("usage = %d/%d, want 1/1", g.InputTokens, g.OutputTokens)
	}
}

func TestDispatchRecordsErrorStatus(t *testing.T) {
	s := newTestServer(t, baseConfig(config.Platform{
		Name:     "p1",
		Type:     "openai_chat",
		BaseURL:  "https://example.invalid/v1",
		Keys:     []string{"LOCAL"},
		Accounts: []config.Account{{Label: "main", APIKey: "K"}},
	}))

	req := httptest.NewRequest(http.MethodGet, "/p/p1/v1/models", nil)
	req.Header.Set("Authorization", "Bearer WRONG")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	got := s.reqlog.Recent(1)
	if len(got) != 1 {
		t.Fatalf("reqlog holds %d records, want 1", len(got))
	}
	g := got[0]
	if g.Status != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", g.Status)
	}
	if g.ErrorCode != "invalid_api_key" {
		t.Errorf("error_code = %q, want invalid_api_key", g.ErrorCode)
	}
	if g.Error == "" {
		t.Error("error message is empty")
	}
}

func TestConsoleRequestsAreNotLogged(t *testing.T) {
	s := newTestServer(t, baseConfig())
	rec := consoleRequest(t, s, http.MethodGet, "/api/state", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("console /api/state = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := s.reqlog.Recent(10); len(got) != 0 {
		t.Fatalf("console traffic leaked into reqlog: %+v", got)
	}
}

func TestRequestsEndpointListAndClear(t *testing.T) {
	up := fakeResponsesUpstream(t)
	defer up.Close()
	s := newTestServer(t, baseConfig(config.Platform{
		Name:     "openai",
		Type:     "openai_responses",
		BaseURL:  up.URL,
		Keys:     []string{"GOOD"},
		Accounts: []config.Account{{Label: "main", APIKey: "UPSTREAM"}},
	}))

	req := httptest.NewRequest(http.MethodPost, "/p/openai/v1/responses",
		strings.NewReader(`{"model":"gpt-test","stream":true,"input":"hi"}`))
	req.Header.Set("Authorization", "Bearer GOOD")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("dispatch status = %d, body = %s", rec.Code, rec.Body.String())
	}

	rec = consoleRequest(t, s, http.MethodGet, "/api/requests?n=1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/requests = %d, body = %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Records []RequestRecord `json:"records"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /api/requests: %v (body %s)", err, rec.Body.String())
	}
	if len(body.Records) != 1 {
		t.Fatalf("records = %d, want 1", len(body.Records))
	}
	if body.Records[0].Path != "/p/openai/v1/responses" || body.Records[0].Model != "gpt-test" {
		t.Fatalf("record = %+v", body.Records[0])
	}

	rec = consoleRequest(t, s, http.MethodDelete, "/api/requests", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("DELETE /api/requests = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := s.reqlog.Recent(10); len(got) != 0 {
		t.Fatalf("after DELETE, reqlog holds %d records", len(got))
	}

	rec = consoleRequest(t, s, http.MethodGet, "/api/requests", "")
	if !strings.Contains(rec.Body.String(), `"records":[]`) {
		t.Fatalf("empty list = %s, want an empty array (never null)", rec.Body.String())
	}
}

func TestRequestsEndpointRejectsOtherMethods(t *testing.T) {
	s := newTestServer(t, baseConfig())
	rec := consoleRequest(t, s, http.MethodPost, "/api/requests", "{}")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/requests = %d, want 405", rec.Code)
	}
}

func TestRequestsEndpointIsLoopbackOnly(t *testing.T) {
	s := newTestServer(t, baseConfig())
	req := httptest.NewRequest(http.MethodGet, "/api/requests", nil)
	req.Host = "evil.example:8787"
	req.RemoteAddr = "127.0.0.1:55555"
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("off-host /api/requests = %d, want 403", rec.Code)
	}
}
