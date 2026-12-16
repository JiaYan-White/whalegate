package gateway

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConsoleRejectsCrossOriginPost(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	// A hostile page on another origin must not drive the console, even though
	// it can reach the loopback listener.
	r := httptest.NewRequest(http.MethodPost, "/api/keys", bytes.NewBufferString(`{"platform":"openrouter","api_key":"evil"}`))
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:55555"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-Whalegate", "1")
	r.Header.Set("Origin", "https://evil.example.com")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "bad_origin") {
		t.Fatalf("cross-origin POST = %d body=%s, want 403 bad_origin", rec.Code, rec.Body.String())
	}

	// A loopback Origin is accepted.
	r2 := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	r2.Host = "127.0.0.1:8787"
	r2.RemoteAddr = "127.0.0.1:55555"
	r2.Header.Set("Origin", "http://127.0.0.1:8787")
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, r2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("loopback-origin GET = %d, want 200", rec2.Code)
	}
}

func TestConsoleRejectsPostWithoutHeader(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	// The CSRF guard: a form/text-plain POST cannot set a custom header, so a
	// request without X-Whalegate is refused before it reaches a handler.
	r := httptest.NewRequest(http.MethodPost, "/api/keys", bytes.NewBufferString(`{"platform":"openrouter","api_key":"evil"}`))
	r.Host = "127.0.0.1:8787"
	r.RemoteAddr = "127.0.0.1:55555"
	r.Header.Set("Content-Type", "text/plain")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "missing_console_header") {
		t.Fatalf("headerless POST = %d body=%s, want 403 missing_console_header", rec.Code, rec.Body.String())
	}

	// GET needs no header: the page polls /api/state constantly.
	r2 := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	r2.Host = "localhost:8787"
	r2.RemoteAddr = "127.0.0.1:55555"
	rec2 := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec2, r2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("headerless GET = %d, want 200", rec2.Code)
	}
}

// A request from another machine can forge Host but not RemoteAddr. Binding the
// proxy to 0.0.0.0 for a phone must not expose the console and its local keys.
func TestConsoleRejectsNonLoopbackPeer(t *testing.T) {
	up := keyedUpstream(t, "SECRET")
	defer up.Close()
	s := newTestServer(t, keylessConfig(up.URL))

	r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	r.Host = "127.0.0.1:8787"          // spoofed, as a LAN client would
	r.RemoteAddr = "192.168.1.20:5555" // the real peer
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "loopback_only") {
		t.Fatalf("LAN peer with loopback Host = %d body=%s, want 403 loopback_only", rec.Code, rec.Body.String())
	}
}

func TestLoopbackHostAndOrigin(t *testing.T) {
	hosts := map[string]bool{
		"127.0.0.1:8787": true, "localhost:8787": true, "[::1]:8787": true, "::1": true,
		"127.0.0.1": true, "evil.example.com:8787": false, "10.0.0.5:8787": false, "": false,
	}
	for h, want := range hosts {
		if got := loopbackHost(h); got != want {
			t.Errorf("loopbackHost(%q) = %v, want %v", h, got, want)
		}
	}
	origins := map[string]bool{
		"http://127.0.0.1:8787": true, "http://localhost:3000": true, "http://[::1]:8787": true,
		"https://evil.example.com": false, "null": false, "": false, "127.0.0.1": false,
	}
	for o, want := range origins {
		if got := loopbackOrigin(o); got != want {
			t.Errorf("loopbackOrigin(%q) = %v, want %v", o, got, want)
		}
	}
}
