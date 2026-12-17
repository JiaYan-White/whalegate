package gateway

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func gzipHandler(body, ct string) http.Handler {
	return withCompression(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ct)
		_, _ = io.WriteString(w, body)
	}))
}

func TestCompressionRoundTrip(t *testing.T) {
	body := strings.Repeat(`{"id":"x"},`, 500)
	r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	gzipHandler(body, "application/json").ServeHTTP(rec, r)
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("not compressed: %v", rec.Header())
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Error("Vary missing")
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(zr)
	if string(got) != body {
		t.Fatalf("round trip mismatch: %d bytes", len(got))
	}
}

func TestCompressionSkipsStreamsAndNegotiation(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/p/x/v1/responses", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	gzipHandler("data: {}\n\n", "text/event-stream").ServeHTTP(rec, r)
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatal("stream endpoint must not be compressed")
	}

	r = httptest.NewRequest(http.MethodGet, "/api/state", nil)
	r.Header.Set("Accept-Encoding", "br")
	rec = httptest.NewRecorder()
	gzipHandler("plain", "application/json").ServeHTTP(rec, r)
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != "plain" {
		t.Fatal("no gzip negotiation should pass the body through untouched")
	}

	// q=0 refuses gzip even though it is listed.
	r = httptest.NewRequest(http.MethodGet, "/api/state", nil)
	r.Header.Set("Accept-Encoding", "gzip;q=0")
	rec = httptest.NewRecorder()
	gzipHandler("plain", "application/json").ServeHTTP(rec, r)
	if rec.Header().Get("Content-Encoding") != "" {
		t.Fatal("gzip;q=0 must be honoured")
	}
}

func TestCompressionKeepsAlreadyEncodedBodies(t *testing.T) {
	h := withCompression(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "br")
		_, _ = io.WriteString(w, "encoded")
	}))
	r := httptest.NewRequest(http.MethodGet, "/api/state", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	if rec.Header().Get("Content-Encoding") != "br" || rec.Body.String() != "encoded" {
		t.Fatalf("already-encoded body was re-wrapped: %v %q", rec.Header(), rec.Body.String())
	}
}
