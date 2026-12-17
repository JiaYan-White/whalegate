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
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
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
	// RetryAfter is the parsed Retry-After header, when the upstream sent one.
	// It lets the pool honour the provider's own cooldown instead of guessing.
	RetryAfter time.Duration
}

// ParseRetryAfter parses a Retry-After header value: delta-seconds or an
// HTTP-date. It returns 0 when the value is absent, malformed or in the past,
// and caps absurd values at 30 minutes so one hostile header cannot park an
// account for a day.
func ParseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	var d time.Duration
	if secs, err := strconv.ParseFloat(value, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs > 1800 {
			secs = 1800
		}
		d = time.Duration(secs * float64(time.Second))
	} else if t, err := http.ParseTime(value); err == nil {
		d = t.Sub(now)
	} else {
		return 0
	}
	if d <= 0 {
		return 0
	}
	if d > 30*time.Minute {
		d = 30 * time.Minute
	}
	return d
}

// NewStatusError builds an UpstreamError for a non-2xx response, carrying the
// provider's Retry-After hint when present.
func NewStatusError(status int, retryAfter string, body []byte) *UpstreamError {
	return &UpstreamError{
		Status:     status,
		Body:       string(body),
		RetryAfter: ParseRetryAfter(retryAfter, time.Now()),
	}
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
	return NewClientWithProxy(profile, timeout, "")
}

// NewClientWithProxy is NewClient through a proxy URL (http, https or socks5,
// e.g. "http://127.0.0.1:7890"). An empty URL is a direct connection. A proxy
// is needed where the upstream is unreachable without one; the TLS
// fingerprint is preserved (the tunnel carries the same ClientHello).
func NewClientWithProxy(profile string, timeout time.Duration, proxyURL string) (HTTPDoer, error) {
	opts := []tlsclient.HttpClientOption{
		tlsclient.WithClientProfile(lookupProfile(profile)),
		tlsclient.WithTimeoutMilliseconds(int(timeout.Milliseconds())),
		tlsclient.WithDisableHttp3(),
		tlsclient.WithCatchPanics(),
	}
	if proxyURL = strings.TrimSpace(proxyURL); proxyURL != "" {
		opts = append(opts, tlsclient.WithProxyUrl(proxyURL))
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

// Response-size caps for buffered upstream bodies.
//
// A provider is remote, possibly compromised, and certainly capable of
// returning a multi-gigabyte body by accident. An unbounded io.ReadAll here
// would turn one bad response into process-wide memory pressure, so every
// buffered read is capped and failing the cap is an explicit error.
const (
	// MaxResponseBody bounds JSON documents (completions, model lists).
	MaxResponseBody = 8 << 20
	// MaxErrorBody bounds the error text kept for logs and client messages.
	MaxErrorBody = 64 << 10
)

// ErrResponseTooLarge reports a body that exceeded its cap.
var ErrResponseTooLarge = errors.New("upstream: response body too large")

// ReadLimited reads r but fails rather than buffering more than limit bytes.
// The extra byte is how the overflow is detected without trusting Content-Length.
func ReadLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: more than %d bytes", ErrResponseTooLarge, limit)
	}
	return data, nil
}

// ReadErrorBody reads at most MaxErrorBody bytes of a non-2xx body. Error text
// is for humans, never for reconstruction, so truncation is fine here.
func ReadErrorBody(r io.Reader) []byte {
	data, _ := io.ReadAll(io.LimitReader(r, MaxErrorBody))
	return data
}

// doJSON sends one request and returns the status, response headers and raw
// body. The body is fully read (up to MaxResponseBody) and closed here.
func doJSON(ctx context.Context, doer HTTPDoer, method, url string, headers map[string]string, body []byte) (int, fhttp.Header, []byte, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return 0, nil, nil, &UpstreamError{Err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := doer.Do(req)
	if err != nil {
		return 0, nil, nil, &UpstreamError{Err: err}
	}
	defer resp.Body.Close()
	data, err := ReadLimited(resp.Body, MaxResponseBody)
	if err != nil {
		return resp.StatusCode, resp.Header, nil, &UpstreamError{Status: resp.StatusCode, Err: err}
	}
	return resp.StatusCode, resp.Header, data, nil
}

// joinURL joins an upstream base URL with an API path. OpenAI-style base URLs
// are written both ways in the wild — with and without a trailing "/v1" — so a
// base already ending in "/v1" must not produce "/v1/v1/chat/completions".
func joinURL(base, path string) string {
	base = strings.TrimRight(base, "/")
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if strings.HasSuffix(base, "/v1") && strings.HasPrefix(path, "/v1/") {
		path = strings.TrimPrefix(path, "/v1")
	}
	return base + path
}

// doStream sends a request and hands back the response headers plus live body
// for SSE reading. A non-200 status still returns a readable body so the caller
// can log upstream's error text before closing it.
func doStream(ctx context.Context, doer HTTPDoer, method, url string, headers map[string]string, body []byte) (int, fhttp.Header, io.ReadCloser, error) {
	var rdr io.Reader
	if body != nil {
		rdr = strings.NewReader(string(body))
	}
	req, err := fhttp.NewRequestWithContext(ctx, method, url, rdr)
	if err != nil {
		return 0, nil, nil, &UpstreamError{Err: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := doer.Do(req)
	if err != nil {
		return 0, nil, nil, &UpstreamError{Err: err}
	}
	return resp.StatusCode, resp.Header, resp.Body, nil
}
