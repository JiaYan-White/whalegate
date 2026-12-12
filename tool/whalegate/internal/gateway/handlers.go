package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"whalegate/internal/config"
	"whalegate/internal/ir"
	"whalegate/internal/protocol/anthropic"
	"whalegate/internal/protocol/chat"
	"whalegate/internal/protocol/responses"
	"whalegate/internal/session"
	"whalegate/internal/upstream"
	"whalegate/internal/upstream/web"
)

// handleModels returns the platform's model list: configured models if any,
// otherwise whatever the upstream reports (best effort).
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request, route *platformRoute) {
	models := route.cfg.Models
	if len(models) == 0 {
		accts := route.pool.Acquire()
		if len(accts) > 0 {
			if ids, err := route.adapter.Models(r.Context(), s.credentialFor(route, accts[0])); err == nil {
				models = ids
			} else {
				s.log.Warn("models: upstream list failed", "platform", route.cfg.Name, "err", err)
			}
		}
	}
	out := make([]map[string]any, 0, len(models))
	for _, m := range models {
		out = append(out, map[string]any{
			"id": m, "object": "model", "type": "model",
			"created": time.Now().Unix(), "owned_by": route.cfg.Name,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": out})
}

// readBody reads the request body under the configured cap.
func (s *Server) readBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, s.cfg.Limits.MaxBodyBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "body_too_large", "request body exceeds limit")
		return nil, false
	}
	return body, true
}

// handleResponses serves POST /v1/responses.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request, route *platformRoute) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	req, err := responses.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	req.RawBody = body
	if os.Getenv("WHALEGATE_DUMP_CLIENT") != "" {
		_ = os.WriteFile(os.Getenv("WHALEGATE_DUMP_CLIENT"), body, 0o644)
	}
	reqRecFrom(r.Context()).setModel(req.Model)
	id := newID("resp")

	if !req.Stream {
		s.completeResponses(w, r, route, req, id)
		return
	}
	reqRecFrom(r.Context()).setStream(true)

	if !s.acquireStreamSlot(r.Context()) {
		writeError(w, http.StatusServiceUnavailable, "busy", "too many concurrent streams")
		return
	}
	defer s.releaseStreamSlot()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}

	enc := responses.NewStreamEncoder(w, id, req.Model)
	res, err := s.streamWithFailover(r.Context(), route, req, func(ev *ir.Event) error {
		if e := enc.Write(ev); e != nil {
			return e
		}
		flush()
		return nil
	})
	if err != nil {
		s.log.Error("responses stream failed", "platform", route.cfg.Name, "err", err)
		_ = enc.WriteError(s.streamErrorText(route.cfg.Name, err))
		flush()
		return
	}
	// Close with a terminal event the upstream may not have sent.
	_ = enc.Write(&ir.Event{Type: ir.EventCompleted, Finish: res.Finish, Usage: res.Usage})
	flush()
}

// completeResponses serves a non-streaming Responses request.
func (s *Server) completeResponses(w http.ResponseWriter, r *http.Request, route *platformRoute, req *ir.Request, id string) {
	res, err := s.completeWithFailover(r.Context(), route, req)
	if err != nil {
		s.writeUpstreamError(w, route.cfg.Name, err)
		return
	}
	writeJSON(w, http.StatusOK, responses.ResponseFromItems(id, req.Model, res.Items, res.Usage, "completed"))
}

// handleMessages serves POST /v1/messages (Anthropic dialect).
// handleChatCompletions serves POST /v1/chat/completions (OpenAI Chat dialect).
//
// This is the protocol a client uses when it is not Codex: chat is what almost
// every SDK, UI and "OpenAI-compatible" tool speaks. It is also the protocol the
// gateway translates IR *down* into when the platform behind it is Chat-only.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request, route *platformRoute) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	req, err := chat.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	req.RawBody = body
	if p := os.Getenv("WHALEGATE_DUMP_CLIENT"); p != "" {
		_ = os.WriteFile(p, body, 0o644)
	}
	reqRecFrom(r.Context()).setModel(req.Model)
	id := newID("chatcmpl")
	now := time.Now().Unix()

	if !req.Stream {
		res, err := s.completeWithFailover(r.Context(), route, req)
		if err != nil {
			s.writeUpstreamError(w, route.cfg.Name, err)
			return
		}
		writeJSON(w, http.StatusOK, chat.ResponseFromItems(id, req.Model, now, res.Items, res.Usage, res.Finish))
		return
	}
	reqRecFrom(r.Context()).setStream(true)

	if !s.acquireStreamSlot(r.Context()) {
		writeError(w, http.StatusServiceUnavailable, "busy", "too many concurrent streams")
		return
	}
	defer s.releaseStreamSlot()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}

	enc := chat.NewStreamEncoder(w, id, req.Model, now)
	res, err := s.streamWithFailover(r.Context(), route, req, func(ev *ir.Event) error {
		if e := enc.Write(ev); e != nil {
			return e
		}
		flush()
		return nil
	})
	if err != nil {
		s.log.Error("chat stream failed", "platform", route.cfg.Name, "err", err)
		_ = enc.WriteError(s.streamErrorText(route.cfg.Name, err))
		flush()
		return
	}
	// The upstream may have ended without a terminal frame; close the stream so
	// the client is never left waiting on a dangling SSE connection.
	_ = enc.Write(&ir.Event{Type: ir.EventCompleted, Finish: res.Finish, Usage: res.Usage})
	flush()
}

// handleMessages serves POST /v1/messages (Anthropic dialect).
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request, route *platformRoute) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	req, err := anthropic.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	reqRecFrom(r.Context()).setModel(req.Model)
	id := newID("msg")

	if !req.Stream {
		res, err := s.completeWithFailover(r.Context(), route, req)
		if err != nil {
			s.writeUpstreamError(w, route.cfg.Name, err)
			return
		}
		writeJSON(w, http.StatusOK, anthropic.ResponseFromItems(id, res.Items, res.Usage, anthropicStopReason(res.Finish)))
		return
	}
	reqRecFrom(r.Context()).setStream(true)

	if !s.acquireStreamSlot(r.Context()) {
		writeError(w, http.StatusServiceUnavailable, "busy", "too many concurrent streams")
		return
	}
	defer s.releaseStreamSlot()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}

	enc := anthropic.NewStreamEncoder(w, id, req.Model)
	res, err := s.streamWithFailover(r.Context(), route, req, func(ev *ir.Event) error {
		if e := enc.Write(ev); e != nil {
			return e
		}
		flush()
		return nil
	})
	if err != nil {
		s.log.Error("messages stream failed", "platform", route.cfg.Name, "err", err)
		_ = enc.WriteError(s.streamErrorText(route.cfg.Name, err))
		flush()
		return
	}
	_ = enc.Write(&ir.Event{Type: ir.EventCompleted, Finish: res.Finish, Usage: res.Usage})
	flush()
}

// streamWithFailover tries each account in pool order until one starts
// streaming. Once the first event has been emitted to the client a retry is
// impossible, so a mid-stream failure is returned rather than retried.
func (s *Server) streamWithFailover(ctx context.Context, route *platformRoute, req *ir.Request, emit func(*ir.Event) error) (*upstream.Result, error) {
	accts := route.pool.Acquire()
	var lastErr error
	for _, acct := range accts {
		emitted := false
		guard := func(ev *ir.Event) error {
			emitted = true
			return emit(ev)
		}
		res, err := route.adapter.Stream(ctx, req, s.credentialFor(route, acct), guard)
		if err == nil {
			route.pool.Warm(acct.Label)
			rec := reqRecFrom(ctx)
			rec.setAccount(acct.Label)
			rec.setUsage(res.Usage)
			return res, nil
		}
		if emitted || ctx.Err() != nil {
			return res, err
		}
		lastErr = err
		if retryable(err) {
			route.pool.Cool(acct.Label, cooldownFor(err))
			s.log.Warn("account failed, trying next", "platform", route.cfg.Name, "account", acct.Label, "err", err)
			continue
		}
		return res, err
	}
	if lastErr == nil {
		lastErr = errors.New("no accounts available")
	}
	return nil, lastErr
}

// completeWithFailover is the non-streaming analogue: safe to retry freely.
func (s *Server) completeWithFailover(ctx context.Context, route *platformRoute, req *ir.Request) (*upstream.Result, error) {
	accts := route.pool.Acquire()
	var lastErr error
	for _, acct := range accts {
		res, err := route.adapter.Complete(ctx, req, s.credentialFor(route, acct))
		if err == nil {
			route.pool.Warm(acct.Label)
			rec := reqRecFrom(ctx)
			rec.setAccount(acct.Label)
			rec.setUsage(res.Usage)
			return res, nil
		}
		lastErr = err
		if retryable(err) && ctx.Err() == nil {
			route.pool.Cool(acct.Label, cooldownFor(err))
			continue
		}
		return nil, err
	}
	if lastErr == nil {
		lastErr = errors.New("no accounts available")
	}
	return nil, lastErr
}

// writeUpstreamError maps an upstream failure to a client-facing error.
//
// platform 只用于把话说明白（"pollinations 限流了"比"upstream: status 429"有用）；
// 具体的归类规则在 explain.go，那边有单测。
func (s *Server) writeUpstreamError(w http.ResponseWriter, platform string, err error) {
	// A missing or dead web login is a user-actionable state, not a gateway
	// fault: answer 401 with a message that says what to do, so the client and
	// the console both surface "sign in" instead of a generic 502.
	if errors.Is(err, session.ErrNoSession) || errors.Is(err, session.ErrEmptySession) ||
		errors.Is(err, web.ErrNotLoggedIn) {
		writeError(w, http.StatusUnauthorized, "login_required",
			"this platform is not logged in; open the whalegate console and sign in")
		return
	}
	if errors.Is(err, session.ErrExpired) {
		writeError(w, http.StatusUnauthorized, "login_expired",
			"the saved login for this platform expired; sign in again in the console")
		return
	}
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) {
		status := ue.Status
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		code, msg := explainUpstream(platform, ue)
		writeError(w, status, code, msg)
		return
	}
	code, msg := explainGeneric(err)
	writeError(w, http.StatusBadGateway, code, msg)
}

func retryable(err error) bool {
	var ue *upstream.UpstreamError
	if !errors.As(err, &ue) {
		return false
	}
	if ue.Err != nil {
		return true // transport failure
	}
	// 401/403: a dead or revoked key in the pool must not stop the next account
	// from being tried. 429 and 5xx are transient.
	return ue.Status == 401 || ue.Status == 403 || ue.Status == 429 || (ue.Status >= 500 && ue.Status <= 599)
}

func cooldownFor(err error) time.Duration {
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) && ue.Status == 429 {
		return 30 * time.Second
	}
	return 10 * time.Second
}

func anthropicStopReason(finish string) string {
	switch finish {
	case ir.FinishToolCalls:
		return "tool_use"
	case ir.FinishLength:
		return "max_tokens"
	case ir.FinishContent:
		return "refusal"
	default:
		return "end_turn"
	}
}

// newID returns a prefixed random id.
func newID(prefix string) string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

var _ = config.Account{}
var _ = json.Marshal
