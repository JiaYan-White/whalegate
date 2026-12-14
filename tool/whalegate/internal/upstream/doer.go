// Package upstream holds the outbound adapters that talk to real providers.
//
// Every adapter speaks the gateway's IR in and out; the wire protocol and the
// TLS fingerprint live here. A single shared HTTPDoer is injected so all
// platforms reuse one connection pool and one TLS profile registry.
//
// The HTTP transport is fhttp (github.com/bogdanfinn/fhttp), the fork the
// TLS-impersonating client is built on: it lets us present a real Chrome / Safari
// / Firefox ClientHello so a platform that fingerprints the handshake sees a
// browser, not Go's net/http.
package upstream

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tlsclient "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"

	"whalegate/internal/ir"
)

// HTTPDoer is the minimal HTTP client the adapters need.
type HTTPDoer interface {
	Do(req *fhttp.Request) (*fhttp.Response, error)
}

// Credential is the secret an adapter authenticates with.
type Credential struct {
	APIKey     string
	SessionRef string // opaque handle resolved by the session vault (web platforms)
	// Cookie, when set, is a ready "k=v; k2=v2" cookie header for web platforms.
	Cookie string
	// ExtraHeaders are merged into the request (per-platform static headers).
	ExtraHeaders map[string]string
}

// Result is what an adapter returns after a completed turn.
type Result struct {
	Items  []ir.Item
	Usage  *ir.Usage
	Finish string
}

// UpstreamError is a non-2xx or transport failure with enough context to log.
type UpstreamError struct {
	Status int
	Body   string
	Err    error
}

func (e *UpstreamError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("upstream: %v", e.Err)
	}
	snippet := e.Body
	if len(snippet) > 512 {
		snippet = snippet[:512]
	}
	return fmt.Sprintf("upstream: status %d: %s", e.Status, strings.TrimSpace(snippet))
}

// Unwrap allows errors.Is/As on the underlying error.
func (e *UpstreamError) Unwrap() error { return e.Err }

// NewClient builds a fingerprint-impersonating client for the given profile
// name. An unknown or empty name falls back to Chrome_133.
func NewClient(profile string, timeout time.Duration) (HTTPDoer, error) {
	opts := []tlsclient.HttpClientOption{
		tlsclient.WithClientProfile(lookupProfile(profile)),
		tlsclient.WithTimeoutMilliseconds(int(timeout.Milliseconds())),
		tlsclient.WithDisableHttp3(),
		tlsclient.WithCatchPanics(),
	}
	return tlsclient.NewHttpClient(tlsclient.NewNoopLogger(), opts...)
}

// ProfileNames lists the fingerprint names accepted in config.
func ProfileNames() []string {
	names := make([]string, 0, len(profileTable))
	for k := range profileTable {
		names = append(names, k)
	}
	return names
}

var profileTable = map[string]profiles.ClientProfile{
	"chrome_103":       profiles.Chrome_103,
	"chrome_120":       profiles.Chrome_120,
	"chrome_124":       profiles.Chrome_124,
	"chrome_131":       profiles.Chrome_131,
	"chrome_133":       profiles.Chrome_133,
	"chrome_144":       profiles.Chrome_144,
	"chrome_146":       profiles.Chrome_146,
	"chrome_150":       profiles.Chrome_150,
	"chrome_152":       profiles.Chrome_152,
	"chrome_154":       profiles.Chrome_154,
	"firefox_133":      profiles.Firefox_133,
	"firefox_135":      profiles.Firefox_135,
	"firefox_147":      profiles.Firefox_147,
	"firefox_148":      profiles.Firefox_148,
	"safari_16_0":      profiles.Safari_16_0,
	"safari_27_2":      profiles.Safari_27_2,
	"safari_ios_18_0":  profiles.Safari_IOS_18_0,
	"safari_ios_18_5":  profiles.Safari_IOS_18_5,
	"safari_ios_26_0":  profiles.Safari_IOS_26_0,
	"okhttp_android12": profiles.Okhttp4Android12,
}

func lookupProfile(name string) profiles.ClientProfile {
	key := strings.ToLower(strings.TrimSpace(name))
	if p, ok := profileTable[key]; ok {
		return p
	}
	return profiles.Chrome_133
}

// doJSON sends one request and returns the status plus raw body. The body is
// fully read and closed here.
func doJSON(ctx context.Context, doer HTTPDoer, method, url string, headers map[string]string, body []byte) (int, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return 0, nil, &UpstreamError{Err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := doer.Do(req)
	if err != nil {
		return 0, nil, &UpstreamError{Err: err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, &UpstreamError{Status: resp.StatusCode, Err: err}
	}
	return resp.StatusCode, data, nil
}

func joinURL(base, path string) string {
	base = strings.TrimRight(base, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return base + path
}

// doStream sends a request and hands back the live body for SSE reading. A
// non-200 status still returns a readable body so the caller can log upstream's
// error text before closing it.
func doStream(ctx context.Context, doer HTTPDoer, method, url string, headers map[string]string, body []byte) (int, io.ReadCloser, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return 0, nil, &UpstreamError{Err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := doer.Do(req)
	if err != nil {
		return 0, nil, &UpstreamError{Err: err}
	}
	return resp.StatusCode, resp.Body, nil
}
