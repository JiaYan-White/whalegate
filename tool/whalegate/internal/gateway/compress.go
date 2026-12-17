package gateway

import (
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// P2-37: response compression.
//
// The proxy speaks JSON over loopback, and a 200k-token catalog or a long
// request listing compresses 10x. The console page and its API already stream
// small bodies, so this only kicks in above compressMinBytes. Two rules matter
// for correctness:
//
//   - SSE must never be wrapped: gzip buffers until its window fills, which
//     would turn a live stream into a stutter. text/event-stream is excluded
//     outright, and the writer flushes through on every Flush call anyway.
//   - A response the handler chose not to compress (already encoded, 204, a
//     plain-text metrics dump) must go out untouched, so the decision is made
//     lazily on the first WriteHeader/Write once Content-Type is known.

const compressMinBytes = 1024

// gzipPool reuses encoder allocations across requests.
var gzipPool = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(nil, gzip.BestSpeed)
	return w
}}

// withCompression wraps next with on-the-fly gzip for compressible bodies.
func withCompression(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !acceptsGzip(r) || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		// A stream is a POST to a generation endpoint, same URL as the
		// non-streaming form, so the path is the only signal before the handler
		// runs. Bypassing the wrapper keeps the SSE path byte-identical to
		// uncompressed, with no buffering at all.
		if strings.Contains(r.Header.Get("Accept"), "text/event-stream") || isStreamEndpoint(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		cw := &compressWriter{ResponseWriter: w}
		defer cw.close()
		next.ServeHTTP(cw, r)
	})
}

// isStreamEndpoint reports whether path is a generation endpoint that may
// answer with SSE. The console API (all /api/*) is never one.
func isStreamEndpoint(path string) bool {
	return strings.HasSuffix(path, "/responses") ||
		strings.HasSuffix(path, "/chat/completions") ||
		strings.HasSuffix(path, "/messages")
}

func acceptsGzip(r *http.Request) bool {
	for _, part := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		enc := part
		q := 1.0
		if i := strings.IndexByte(part, ';'); i >= 0 {
			enc = part[:i]
			if j := strings.Index(part[i:], "q="); j >= 0 {
				if v, err := strconv.ParseFloat(part[i+j+2:], 64); err == nil {
					q = v
				}
			}
		}
		if strings.EqualFold(strings.TrimSpace(enc), "gzip") && q > 0 {
			return true
		}
	}
	return false
}

type compressWriter struct {
	http.ResponseWriter
	gz          *gzip.Writer
	decided     bool
	compress    bool
	status      int
	wroteHeader bool
}

func (c *compressWriter) Header() http.Header { return c.ResponseWriter.Header() }

// Unwrap exposes the wrapped writer. Error envelopes and the request recorder
// walk the chain with Unwrap() to reach *statusWriter; without this the walk
// stops at the gzip layer and every non-streaming error is written in the
// wrong protocol's envelope (an Anthropic client would get a Responses error).
func (c *compressWriter) Unwrap() http.ResponseWriter { return c.ResponseWriter }

// decide runs once, when the status is known, and may still be revised by the
// content type set just before WriteHeader.
func (c *compressWriter) decide() {
	c.decided = true
	h := c.Header()
	if h.Get("Content-Encoding") != "" || h.Get("Content-Length") == "0" {
		return
	}
	ct := h.Get("Content-Type")
	// Unknown content type: allow it, handlers that stream JSON set one.
	c.compress = compressibleType(ct)
	if c.compress {
		h.Del("Content-Length")
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
		c.gz = gzipPool.Get().(*gzip.Writer)
		c.gz.Reset(c.ResponseWriter)
	}
}

func compressibleType(ct string) bool {
	ct = strings.ToLower(ct)
	switch {
	case strings.HasPrefix(ct, "text/event-stream"):
		return false
	case strings.Contains(ct, "image/"), strings.Contains(ct, "font/"),
		strings.Contains(ct, "zip"), strings.Contains(ct, "octet-stream"):
		return false
	}
	return true
}

func (c *compressWriter) WriteHeader(status int) {
	if c.wroteHeader {
		return
	}
	c.wroteHeader = true
	c.status = status
	if !c.decided {
		c.decide()
	}
	// 204/304 have no body; compressing them would only add headers.
	if c.compress && (status == http.StatusNoContent || status == http.StatusNotModified) {
		c.compress = false
		c.Header().Del("Content-Encoding")
	}
	c.ResponseWriter.WriteHeader(status)
}

func (c *compressWriter) Write(p []byte) (int, error) {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}
	if !c.compress {
		return c.ResponseWriter.Write(p)
	}
	return c.gz.Write(p)
}

// Flush keeps SSE-ish and long polling handlers correct even if they end up
// inside the wrapper.
func (c *compressWriter) Flush() {
	if c.gz != nil {
		_ = c.gz.Flush()
	}
	if f, ok := c.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (c *compressWriter) close() {
	if c.gz == nil {
		return
	}
	_ = c.gz.Close()
	gzipPool.Put(c.gz)
	c.gz = nil
}
