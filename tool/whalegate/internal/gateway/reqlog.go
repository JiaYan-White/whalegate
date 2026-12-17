package gateway

import (
	"context"
	"net/http"
	"sync"
	"time"

	"whalegate/internal/ir"
)

// RequestRecord is one proxied platform request as the console's request table
// shows it.
//
// The JSON names are a frozen contract with the embedded console: they are never
// renamed, and no field carries `omitempty`, because the page reads a zero
// status or an empty model as a value, not as an absent key.
type RequestRecord struct {
	Time     time.Time `json:"time"`
	Method   string    `json:"method"`
	Path     string    `json:"path"`
	Platform string    `json:"platform"`
	// RoutePlatform names the concrete platform that served an auto-routed
	// request; empty for direct /p/<platform> traffic (Platform already says it).
	RoutePlatform string `json:"route_platform"`
	Model         string `json:"model"`
	// UpstreamModel is the model id actually sent upstream when an alias or a
	// platform model_map rewrote the client's name; empty when unchanged.
	UpstreamModel string `json:"upstream_model"`
	Account       string `json:"account"`
	ClientKey     string `json:"client_key"`
	Status        int    `json:"status"`
	DurationMS    int64  `json:"duration_ms"`
	Stream        bool   `json:"stream"`
	InputTokens   int    `json:"input_tokens"`
	OutputTokens  int    `json:"output_tokens"`
	CachedTokens  int    `json:"cached_tokens"`
	Error         string `json:"error"`
	ErrorCode     string `json:"error_code"`
}

// requestLog is a bounded ring of request records, oldest first. It mirrors the
// ring in internal/logbuf so both console tabs behave the same way: a full ring
// drops the oldest record, and Recent returns a copy the caller may keep.
type requestLog struct {
	mu      sync.RWMutex
	size    int
	records []RequestRecord
}

// newRequestLog creates a log holding the last size records.
func newRequestLog(size int) *requestLog {
	if size <= 0 {
		size = 500
	}
	return &requestLog{size: size}
}

// Add appends a record, evicting the oldest once the ring is full.
func (l *requestLog) Add(r RequestRecord) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.records) == l.size {
		copy(l.records, l.records[1:])
		l.records[len(l.records)-1] = r
		return
	}
	l.records = append(l.records, r)
}

// Recent returns the last n records, oldest first.
func (l *requestLog) Recent(n int) []RequestRecord {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if n <= 0 || n > len(l.records) {
		n = len(l.records)
	}
	out := make([]RequestRecord, n)
	copy(out, l.records[len(l.records)-n:])
	return out
}

// Clear drops every record.
func (l *requestLog) Clear() {
	l.mu.Lock()
	l.records = nil
	l.mu.Unlock()
}

// reqRec accumulates what the dispatch path learns about one request while it is
// being served. The handler goroutine writes it and dispatch's deferred
// finaliser reads it, so every access is mutex-guarded.
type reqRec struct {
	mu  sync.Mutex
	rec RequestRecord
}

// setModel records the model the client asked for.
func (q *reqRec) setModel(model string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.rec.Model = model
	q.mu.Unlock()
}

// setUpstreamModel records the rewritten model id an alias produced.
func (q *reqRec) setUpstreamModel(model string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.rec.UpstreamModel = model
	q.mu.Unlock()
}

// setRoutePlatform records the concrete platform chosen for an auto request.
func (q *reqRec) setRoutePlatform(name string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.rec.RoutePlatform = name
	q.mu.Unlock()
}

// setAccount records which upstream account served the request.
func (q *reqRec) setAccount(label string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.rec.Account = label
	q.mu.Unlock()
}

// setStream marks the request as a streamed response.
func (q *reqRec) setStream(stream bool) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.rec.Stream = stream
	q.mu.Unlock()
}

// setUsage copies the upstream token counts. A nil usage is a no-op.
func (q *reqRec) setUsage(u *ir.Usage) {
	if q == nil || u == nil {
		return
	}
	q.mu.Lock()
	q.rec.InputTokens = u.InputTokens
	q.rec.OutputTokens = u.OutputTokens
	q.rec.CachedTokens = u.CachedTokens
	q.mu.Unlock()
}

// setError records the code and message a failure is reported with.
func (q *reqRec) setError(code, msg string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.rec.ErrorCode = code
	q.rec.Error = msg
	q.mu.Unlock()
}

// snapshot copies the accumulated fields. Time, DurationMS and Status are left
// to dispatch, which owns them.
func (q *reqRec) snapshot() RequestRecord {
	if q == nil {
		return RequestRecord{}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.rec
}

// reqRecKeyType keys the per-request recorder in the request context. An
// unexported struct type keeps the key from colliding with any other package's.
type reqRecKeyType struct{}

var reqRecKey reqRecKeyType

// withReqRec returns ctx carrying rec.
func withReqRec(ctx context.Context, rec *reqRec) context.Context {
	return context.WithValue(ctx, reqRecKey, rec)
}

// reqRecFrom returns the recorder carried by ctx, or nil when the request is not
// a proxied one (the console's own /api/test, for instance). Every method on
// *reqRec tolerates a nil receiver, so call sites never have to check.
func reqRecFrom(ctx context.Context) *reqRec {
	if ctx == nil {
		return nil
	}
	rec, _ := ctx.Value(reqRecKey).(*reqRec)
	return rec
}

// statusWriter wraps the response writer so the request log can see the status
// code and whether the header was committed.
//
// It MUST keep implementing http.Flusher: the streaming handlers type-assert for
// one, and a wrapper that hid the flusher would hold every SSE frame back until
// the response ended — the exact thing streaming exists to avoid.
type statusWriter struct {
	http.ResponseWriter
	rec         *reqRec
	status      int
	wroteHeader bool
	// dialect selects the error envelope shape for this proxied request. Empty
	// means Responses, the console's own vocabulary.
	dialect wireDialect
}

var _ http.Flusher = (*statusWriter)(nil)

// Unwrap exposes the underlying writer to middleware that needs it (compression,
// access logging), without losing the dispatch recorder.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// WriteHeader records the first status and forwards it.
func (w *statusWriter) WriteHeader(status int) {
	if !w.wroteHeader {
		w.status = status
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(status)
}

// Write implies a 200 when no header was written yet, exactly as net/http does.
func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(b)
}

// Flush forwards to the underlying writer when it can flush. The SSE handlers
// call this once per frame, so it must reach the real connection.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// setError records the error a writeError call is reporting.
func (w *statusWriter) setError(code, msg string) {
	if w == nil {
		return
	}
	w.rec.setError(code, msg)
}

// clientKeyHint identifies the client key a request presented without ever
// recording it: the log stores the same masked form the console shows. A request
// with no key stores nothing.
func clientKeyHint(r *http.Request) string {
	token := bearerToken(r)
	if token == "" {
		return ""
	}
	return keyHint([]string{token})
}
