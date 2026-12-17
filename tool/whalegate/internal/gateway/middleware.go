package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"runtime/debug"
	"sync"
	"time"
)

// requestIDKeyType keys the per-request id in the context.
type requestIDKeyType struct{}

var requestIDKey requestIDKeyType

func withRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}

// requestIDFrom returns the id assigned by the middleware, or "" on console and
// unit-test traffic that never passed through it.
func requestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey).(string)
	return id
}

func newRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("req_%d", time.Now().UnixNano())
	}
	return "req_" + hex.EncodeToString(b[:])
}

// withRecoverAndRequestID assigns a short, non-secret id to every request,
// echoes it in X-Request-Id (also readable by CORS clients), and turns a panic
// in a handler into a 500 plus one logged stack trace instead of killing the
// process. A panic after the response headers were committed cannot change the
// status; the stack is still logged.
func (s *Server) withRecoverAndRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if !validRequestID(id) {
			id = newRequestID()
		}
		w.Header().Set("X-Request-Id", id)
		r = r.WithContext(withRequestID(r.Context(), id))
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic serving request",
					"request_id", id, "method", r.Method, "path", r.URL.Path,
					"panic", fmt.Sprint(v), "stack", string(debug.Stack()))
				writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// validRequestID keeps client-supplied ids printable, short and free of header
// injection / log-forging characters.
func validRequestID(id string) bool {
	if id == "" || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			continue
		}
		return false
	}
	return true
}

// authFailureLimiter slows down key-guessing from a non-loopback peer. It is a
// bounded token bucket per IP with a fixed allowance; loopback callers are never
// throttled (the user's own machine, including the console, must not lock itself
// out after a few typos).
type authFailureLimiter struct {
	mu   sync.Mutex
	byIP map[string]*authFailureBucket
}

type authFailureBucket struct {
	tokens float64
	last   time.Time
}

const (
	authFailureBurst = 10
	authFailureRate  = 0.5 // tokens per second: ~30 attempts per minute sustained
	authFailureBlock = time.Minute
)

func newAuthFailureLimiter() *authFailureLimiter {
	return &authFailureLimiter{byIP: map[string]*authFailureBucket{}}
}

func peerIP(remote string) string {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		return remote
	}
	return host
}

// allow reports whether another auth failure from this peer may be answered
// normally. Loopback peers always pass.
func (l *authFailureLimiter) allow(remote string) bool {
	ip := peerIP(remote)
	if parsed := net.ParseIP(ip); parsed != nil && parsed.IsLoopback() {
		return true
	}
	return l.consume(ip, time.Now())
}

func (l *authFailureLimiter) consume(ip string, now time.Time) bool {
	if l == nil {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.byIP[ip]
	if b == nil {
		b = &authFailureBucket{tokens: authFailureBurst, last: now}
		l.byIP[ip] = b
	}
	elapsed := now.Sub(b.last).Seconds()
	if elapsed > 0 {
		b.tokens += elapsed * authFailureRate
		if b.tokens > authFailureBurst {
			b.tokens = authFailureBurst
		}
		b.last = now
	}
	// Keep the map bounded: forget idle peers, then cap the count defensively.
	if len(l.byIP) > 1024 {
		for k, v := range l.byIP {
			if now.Sub(v.last) > authFailureBlock {
				delete(l.byIP, k)
			}
		}
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// throttleAuthFailure answers 429 with a Retry-After when a remote peer has
// failed authentication too often. Called only on the auth-failure path.
func (s *Server) throttleAuthFailure(w http.ResponseWriter, r *http.Request) bool {
	if s.authFails != nil && !s.authFails.allow(r.RemoteAddr) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "too many failed authentication attempts")
		return true
	}
	return false
}
