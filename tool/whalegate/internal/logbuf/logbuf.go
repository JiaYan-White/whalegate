// Package logbuf keeps the recent log lines in memory so the console can show
// them.
//
// The point is that a windowed application has no terminal: once the console
// window is the only surface, anything logged to stderr is invisible, so the log
// has to be readable from inside the application or not at all.
package logbuf

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Record is one log line as the console shows it.
type Record struct {
	Time  time.Time         `json:"time"`
	Level string            `json:"level"`
	Msg   string            `json:"msg"`
	Attrs map[string]string `json:"attrs,omitempty"`
}

// Buffer is a bounded ring of records with live subscribers.
type Buffer struct {
	mu      sync.RWMutex
	records []Record
	size    int
	subs    map[int]chan Record
	nextSub int
}

// New creates a buffer holding the last size records.
func New(size int) *Buffer {
	if size <= 0 {
		size = 500
	}
	return &Buffer{size: size, subs: map[int]chan Record{}}
}

// add appends a record and publishes it to subscribers.
//
// Publication is non-blocking: a slow or abandoned subscriber must never make the
// logger itself stall, which would freeze every request behind a full channel.
func (b *Buffer) add(r Record) {
	b.mu.Lock()
	if len(b.records) == b.size {
		copy(b.records, b.records[1:])
		b.records[len(b.records)-1] = r
	} else {
		b.records = append(b.records, r)
	}
	subs := make([]chan Record, 0, len(b.subs))
	for _, ch := range b.subs {
		subs = append(subs, ch)
	}
	b.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- r:
		default:
			// Drop for this subscriber; it will still see the ring on reload.
		}
	}
}

// Recent returns the last n records, oldest first.
func (b *Buffer) Recent(n int) []Record {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if n <= 0 || n > len(b.records) {
		n = len(b.records)
	}
	out := make([]Record, n)
	copy(out, b.records[len(b.records)-n:])
	return out
}

// Subscribe returns a channel of new records plus an unsubscribe function.
func (b *Buffer) Subscribe() (<-chan Record, func()) {
	b.mu.Lock()
	id := b.nextSub
	b.nextSub++
	ch := make(chan Record, 64)
	b.subs[id] = ch
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, id)
		b.mu.Unlock()
	}
}

// Handler is a slog.Handler that records into a Buffer and forwards to an inner
// handler (stderr, a file) when one is supplied.
type Handler struct {
	inner slog.Handler
	buf   *Buffer
	attrs []slog.Attr
}

// NewHandler wraps an inner handler, recording everything it receives.
func NewHandler(inner slog.Handler, buf *Buffer) *Handler {
	return &Handler{inner: inner, buf: buf}
}

// Enabled reports true so every level reaches the buffer.
func (h *Handler) Enabled(_ context.Context, l slog.Level) bool { return true }

// Handle records the entry and forwards it.
func (h *Handler) Handle(ctx context.Context, r slog.Record) error {
	rec := Record{
		Time:  r.Time,
		Level: levelName(r.Level),
		Msg:   r.Message,
	}
	if len(h.attrs) > 0 || r.NumAttrs() > 0 {
		rec.Attrs = map[string]string{}
		for _, a := range h.attrs {
			rec.Attrs[a.Key] = a.Value.String()
		}
		r.Attrs(func(a slog.Attr) bool {
			rec.Attrs[a.Key] = a.Value.String()
			return true
		})
	}
	h.buf.add(rec)
	if h.inner != nil && h.inner.Enabled(ctx, r.Level) {
		return h.inner.Handle(ctx, r)
	}
	return nil
}

// WithAttrs returns a handler with extra attributes.
func (h *Handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := &Handler{inner: h.inner, buf: h.buf}
	next.attrs = append(append([]slog.Attr{}, h.attrs...), attrs...)
	if h.inner != nil {
		next.inner = h.inner.WithAttrs(attrs)
	}
	return next
}

// WithGroup returns a handler in a named group.
func (h *Handler) WithGroup(name string) slog.Handler {
	next := &Handler{buf: h.buf, attrs: h.attrs}
	if h.inner != nil {
		next.inner = h.inner.WithGroup(name)
	}
	return next
}

func levelName(l slog.Level) string {
	switch {
	case l <= slog.LevelDebug:
		return "debug"
	case l <= slog.LevelInfo:
		return "info"
	case l <= slog.LevelWarn:
		return "warn"
	default:
		return "error"
	}
}
