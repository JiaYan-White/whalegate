package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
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

// routeTarget is what a protocol handler serves: either one fixed platform
// route, or the aggregated auto route whose candidates are chosen per request.
type routeTarget struct {
	auto   bool
	label  string
	routes []*platformRoute
}

func (t *routeTarget) fallbackLabel() string {
	if t.label != "" {
		return t.label
	}
	if len(t.routes) == 1 && t.routes[0] != nil {
		return t.routes[0].cfg.Name
	}
	return "auto"
}

func routeLabel(route *platformRoute, fallback string) string {
	if route != nil {
		return route.cfg.Name
	}
	return fallback
}

// targetRoutes resolves the candidate list for a decoded request. For auto the
// requested model is validated (and a virtual "auto" model is rewritten to a
// concrete one) before any upstream is contacted.
func (s *Server) targetRoutes(tgt *routeTarget, req *ir.Request) ([]*platformRoute, error) {
	if tgt.auto {
		return s.autoPick(req)
	}
	return tgt.routes, nil
}

// handleModels returns the platform's model list: configured models if any,
// otherwise whatever the upstream reports (best effort).
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request, route *platformRoute) {
	// Cache with stale-while-revalidate: a catalog endpoint must not be on the
	// critical path of every /v1/models call (SDKs poll it constantly).
	models := s.modelsForRoute(route)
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

func writeSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

// handleResponses serves POST /v1/responses for one platform.
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request, route *platformRoute) {
	s.serveResponses(w, r, &routeTarget{label: route.cfg.Name, routes: []*platformRoute{route}})
}

// serveResponses serves POST /v1/responses for a fixed route or auto.
func (s *Server) serveResponses(w http.ResponseWriter, r *http.Request, tgt *routeTarget) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	s.dumpClientBody(r, body)
	// Expand previous_response_id into the full conversation: upstreams do not
	// share our local response ids, so the state must be replayed here.
	body, pinPlatform, err := s.applyPreviousResponse(body)
	if err != nil {
		s.writeTargetError(w, err)
		return
	}
	req, err := responses.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.Background != nil && *req.Background {
		// Explicit, actionable refusal instead of forwarding a flag an upstream
		// may silently ignore (leaving the client polling an id we never made).
		writeError(w, http.StatusBadRequest, "background_not_supported",
			"background mode is not supported; send a normal (streaming) request")
		return
	}
	req.RawBody = body
	s.noteModel(r, tgt, req)
	routes, err := s.targetRoutes(tgt, req)
	if err != nil {
		s.writeTargetError(w, err)
		return
	}
	if pinPlatform != "" {
		for _, candidate := range routes {
			if candidate.cfg.Name == pinPlatform {
				routes = []*platformRoute{candidate}
				break
			}
		}
	}
	reqRecFrom(r.Context()).setModel(req.Model)
	id := newID("resp")
	// The key's budget is charged only once a route exists; a refusal below
	// (no account slot, no upstream contact) refunds it again.
	if len(routes) > 0 && !s.reserveFor(w, r, tokenIDFrom(r.Context())) {
		return
	}
	// Responses defaults to store: true; Codex explicitly sends false, in which
	// case nothing is kept locally.
	store := req.Store == nil || *req.Store
	reqItems := requestItemsForStorage(body)
	metadata := metadataForStorage(body)

	if !req.Stream {
		if !s.acquireRequestSlot(r.Context()) {
			writeError(w, http.StatusServiceUnavailable, "busy", "too many concurrent requests")
			return
		}
		defer s.releaseRequestSlot()
		res, used, err := s.completeAcross(r.Context(), tgt, routes, req)
		if err != nil {
			// A turn refused before any upstream call (every candidate already
			// rate-limited) hands its reserved allowance back, so the client's
			// retry does not drain the key's daily budget.
			s.refundIfNeverSent(r.Context(), res, err)
			s.writeUpstreamError(w, routeLabel(used, tgt.fallbackLabel()), err)
			return
		}
		out := responses.ItemsFromIR(res.Items)
		if store {
			s.saveTurn(id, req.Model, routeLabel(used, tgt.fallbackLabel()), req.Instructions,
				reqItems, out, usageFromIR(res.Usage), metadata)
		}
		writeJSON(w, http.StatusOK, responses.ResponseFromItemsWith(
			id, req.Model, req.Instructions, res.Items, res.Usage, "completed", metadata))
		return
	}
	reqRecFrom(r.Context()).setStream(true)

	if !s.acquireStreamSlot(r.Context()) {
		writeError(w, http.StatusServiceUnavailable, "busy", "too many concurrent streams")
		return
	}
	defer s.releaseStreamSlot()

	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	enc := responses.NewStreamEncoder(w, id, req.Model)
	started := false
	emit := func(ev *ir.Event) error {
		if !started {
			started = true
			writeSSEHeaders(w)
		}
		if e := enc.Write(ev); e != nil {
			return e
		}
		flush()
		return nil
	}
	res, used, err := s.streamAcross(r.Context(), tgt, routes, req, emit)
	label := routeLabel(used, tgt.fallbackLabel())
	if err != nil {
		if started {
			s.log.Error("responses stream failed", "platform", label, "err", err)
			_ = enc.WriteError(s.streamErrorText(label, err))
			flush()
			return
		}
		s.writeUpstreamError(w, label, err)
		return
	}
	if !started {
		started = true
		writeSSEHeaders(w)
	}
	// Close with a terminal event the upstream may not have sent.
	_ = enc.Write(&ir.Event{Type: ir.EventCompleted, Finish: res.Finish, Usage: res.Usage})
	flush()
	if store {
		s.saveTurn(id, req.Model, label, req.Instructions, reqItems,
			responses.ItemsFromIR(res.Items), usageFromIR(res.Usage), metadata)
	}
}

// usageFromIR converts IR accounting to the Responses usage shape for storage.
func usageFromIR(u *ir.Usage) *responses.Usage {
	if u == nil {
		return nil
	}
	out := &responses.Usage{
		InputTokens: u.InputTokens, OutputTokens: u.OutputTokens,
		TotalTokens: u.InputTokens + u.OutputTokens,
	}
	if u.CachedTokens > 0 {
		out.InputTokensDetails = &responses.InputTokenDetails{CachedTokens: u.CachedTokens}
	}
	if u.ReasoningTokens > 0 {
		out.OutputTokensDetails = &responses.OutputTokenDetails{ReasoningTokens: u.ReasoningTokens}
	}
	return out
}

// requestItemsForStorage extracts the wire "input" items of a Responses body.
func requestItemsForStorage(body []byte) []responses.Item {
	var doc struct {
		Input json.RawMessage `json:"input"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	var one string
	if json.Unmarshal(doc.Input, &one) == nil {
		return []responses.Item{{Type: "message", Role: "user", Content: mustJSON([]map[string]any{
			{"type": "input_text", "text": one},
		})}}
	}
	var items []responses.Item
	if json.Unmarshal(doc.Input, &items) != nil {
		return nil
	}
	return items
}

func metadataForStorage(body []byte) json.RawMessage {
	var doc struct {
		Metadata json.RawMessage `json:"metadata"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	return doc.Metadata
}

// handleChatCompletions serves POST /v1/chat/completions for one platform.
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request, route *platformRoute) {
	s.serveChatCompletions(w, r, &routeTarget{label: route.cfg.Name, routes: []*platformRoute{route}})
}

// serveChatCompletions serves POST /v1/chat/completions (OpenAI Chat dialect).
//
// This is the protocol a client uses when it is not Codex: chat is what almost
// every SDK, UI and "OpenAI-compatible" tool speaks. It is also the protocol the
// gateway translates IR *down* into when the platform behind it is Chat-only.
func (s *Server) serveChatCompletions(w http.ResponseWriter, r *http.Request, tgt *routeTarget) {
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
	s.dumpClientBody(r, body)
	s.noteModel(r, tgt, req)
	routes, err := s.targetRoutes(tgt, req)
	if err != nil {
		s.writeTargetError(w, err)
		return
	}
	reqRecFrom(r.Context()).setModel(req.Model)
	id := newID("chatcmpl")
	now := time.Now().Unix()

	if !req.Stream {
		if !s.acquireRequestSlot(r.Context()) {
			writeError(w, http.StatusServiceUnavailable, "busy", "too many concurrent requests")
			return
		}
		defer s.releaseRequestSlot()
		res, used, err := s.completeAcross(r.Context(), tgt, routes, req)
		if err != nil {
			// A turn refused before any upstream call (every candidate already
			// rate-limited) hands its reserved allowance back, so the client's
			// retry does not drain the key's daily budget.
			s.refundIfNeverSent(r.Context(), res, err)
			s.writeUpstreamError(w, routeLabel(used, tgt.fallbackLabel()), err)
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

	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	enc := chat.NewStreamEncoder(w, id, req.Model, now)
	started := false
	emit := func(ev *ir.Event) error {
		if !started {
			started = true
			writeSSEHeaders(w)
		}
		if e := enc.Write(ev); e != nil {
			return e
		}
		flush()
		return nil
	}
	res, used, err := s.streamAcross(r.Context(), tgt, routes, req, emit)
	label := routeLabel(used, tgt.fallbackLabel())
	if err != nil {
		if started {
			s.log.Error("chat stream failed", "platform", label, "err", err)
			_ = enc.WriteError(s.streamErrorText(label, err))
			flush()
			return
		}
		s.writeUpstreamError(w, label, err)
		return
	}
	if !started {
		started = true
		writeSSEHeaders(w)
	}
	// The upstream may have ended without a terminal frame; close the stream so
	// the client is never left waiting on a dangling SSE connection.
	_ = enc.Write(&ir.Event{Type: ir.EventCompleted, Finish: res.Finish, Usage: res.Usage})
	flush()
}

// handleMessages serves POST /v1/messages for one platform.
func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request, route *platformRoute) {
	s.serveMessages(w, r, &routeTarget{label: route.cfg.Name, routes: []*platformRoute{route}})
}

// serveMessages serves POST /v1/messages (Anthropic dialect).
func (s *Server) serveMessages(w http.ResponseWriter, r *http.Request, tgt *routeTarget) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	req, err := anthropic.DecodeRequest(body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	req.RawBody = body
	s.dumpClientBody(r, body)
	s.noteModel(r, tgt, req)
	routes, err := s.targetRoutes(tgt, req)
	if err != nil {
		s.writeTargetError(w, err)
		return
	}
	reqRecFrom(r.Context()).setModel(req.Model)
	id := newID("msg")

	if !req.Stream {
		if !s.acquireRequestSlot(r.Context()) {
			writeError(w, http.StatusServiceUnavailable, "busy", "too many concurrent requests")
			return
		}
		defer s.releaseRequestSlot()
		res, used, err := s.completeAcross(r.Context(), tgt, routes, req)
		if err != nil {
			// A turn refused before any upstream call (every candidate already
			// rate-limited) hands its reserved allowance back, so the client's
			// retry does not drain the key's daily budget.
			s.refundIfNeverSent(r.Context(), res, err)
			s.writeUpstreamError(w, routeLabel(used, tgt.fallbackLabel()), err)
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

	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	enc := anthropic.NewStreamEncoder(w, id, req.Model)
	started := false
	emit := func(ev *ir.Event) error {
		if !started {
			started = true
			writeSSEHeaders(w)
		}
		if e := enc.Write(ev); e != nil {
			return e
		}
		flush()
		return nil
	}
	res, used, err := s.streamAcross(r.Context(), tgt, routes, req, emit)
	label := routeLabel(used, tgt.fallbackLabel())
	if err != nil {
		if started {
			s.log.Error("messages stream failed", "platform", label, "err", err)
			_ = enc.WriteError(s.streamErrorText(label, err))
			flush()
			return
		}
		s.writeUpstreamError(w, label, err)
		return
	}
	if !started {
		started = true
		writeSSEHeaders(w)
	}
	_ = enc.Write(&ir.Event{Type: ir.EventCompleted, Finish: res.Finish, Usage: res.Usage})
	flush()
}

// refundIfNeverSent gives back the client key's request allowance when the
// turn failed without a single call reaching an upstream (every candidate was
// refused locally by its rpm cap). The client will retry; charging that retry
// would let a handful of rate-limited candidates drain a daily allowance.
func (s *Server) refundIfNeverSent(ctx context.Context, res *upstream.Result, err error) {
	id := tokenIDFrom(ctx)
	if s.keyUsage == nil || id == "" || !neverReachedUpstream(res, err) {
		return
	}
	s.keyUsage.refundRequest(id)
}

// autoCanTryNext reports whether an error from one platform means the auto
// router should move on to the next candidate.
func autoCanTryNext(tgt *routeTarget, err error) bool {
	if err == nil || !tgt.auto {
		return false
	}
	var ple *platformLimitError
	if errors.As(err, &ple) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, web.ErrNotLoggedIn) || errors.Is(err, session.ErrExpired) {
		return true
	}
	var ue *upstream.UpstreamError
	if errors.As(err, &ue) {
		if retryable(err) {
			return true
		}
		// Pass-through platforms (empty models list) can reject a model this
		// provider does not offer; another candidate may still have it.
		if ue.Status == http.StatusNotFound {
			return true
		}
	}
	return false
}

// streamAcross tries each candidate route until one starts streaming. Failover
// between routes is only possible before the first event reaches the client;
// once started, a mid-stream error is returned rather than retried.
func (s *Server) streamAcross(ctx context.Context, tgt *routeTarget, routes []*platformRoute, req *ir.Request, emit func(*ir.Event) error) (*upstream.Result, *platformRoute, error) {
	var lastErr error
	var lastRoute *platformRoute
	for _, route := range routes {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			break
		}
		release, lerr := route.acquireStream(ctx)
		if lerr != nil {
			lastErr, lastRoute = lerr, route
			continue
		}
		emitted := false
		attrs := newAttemptAttrs()
		res, err := s.streamOnRoute(ctx, route, req, emit, &emitted, attrs)
		release()
		s.observeAttempt(route, err, attrs, time.Now())
		if err == nil {
			route.recordSuccess()
			if res != nil {
				s.chargeTurnUsage(ctx, res.Usage)
			}
			return res, route, nil
		}
		lastErr, lastRoute = err, route
		if ctx.Err() == nil {
			route.recordFailure(err)
		}
		if emitted || ctx.Err() != nil || len(routes) == 1 || !autoCanTryNext(tgt, err) {
			s.refundIfNeverSent(ctx, nil, err)
			return res, route, err
		}
		s.log.Warn("auto route failed, trying next platform",
			"platform", route.cfg.Name, "model", req.Model, "err", err)
	}
	if lastErr == nil {
		lastErr = errors.New("no routes available")
	}
	s.refundIfNeverSent(ctx, nil, lastErr)
	return nil, lastRoute, lastErr
}

// streamOnRoute tries each account of one platform, with the first-byte timer
// cancelled as soon as the first event arrives. attrs, when non-nil, records
// when that first event arrived for the route's latency statistics.
func (s *Server) streamOnRoute(ctx context.Context, route *platformRoute, req *ir.Request, emit func(*ir.Event) error, emitted *bool, attrs *attemptAttrs) (*upstream.Result, error) {
	reqRecFrom(ctx).setRoutePlatform(route.cfg.Name)
	accts := route.pool.Acquire()
	if len(accts) == 0 {
		return nil, errors.New("no accounts available")
	}
	timeout := route.firstByteTimeout
	if timeout <= 0 {
		timeout = defaultFirstByteTimeout
	}
	var lastErr error
	for _, acct := range accts {
		if ctx.Err() != nil {
			lastErr = ctx.Err()
			break
		}
		if route.dailyQuotaReached(acct.Label) {
			s.log.Warn("account reached its daily quota, trying next", "platform", route.cfg.Name, "account", acct.Label)
			continue
		}
		reqRecFrom(ctx).setAccount(acct.Label)
		attrs.markStart()
		attemptCtx, cancel := context.WithCancel(ctx)
		timer := time.AfterFunc(timeout, cancel)
		res, err := route.adapter.Stream(attemptCtx, req, s.credentialFor(route, acct), func(ev *ir.Event) error {
			timer.Stop()
			*emitted = true
			attrs.markFirstByte()
			return emit(ev)
		})
		timer.Stop()
		timedOut := attemptCtx.Err() != nil && ctx.Err() == nil
		cancel()
		if err == nil {
			route.pool.Warm(acct.Label)
			rec := reqRecFrom(ctx)
			rec.setAccount(acct.Label)
			rec.setUsage(res.Usage)
			route.noteAccount(acct.Label, true, res.Usage, nil)
			return res, nil
		}
		if timedOut && !*emitted {
			err = &upstream.UpstreamError{Err: fmt.Errorf("no first byte within %s", timeout)}
		}
		lastErr = err
		if *emitted || ctx.Err() != nil {
			route.noteAccount(acct.Label, false, res.Usage, err)
			return res, err
		}
		if retryable(err) {
			route.noteAccount(acct.Label, false, nil, err)
			route.pool.Cool(acct.Label, cooldownFor(err))
			s.log.Warn("account failed, trying next", "platform", route.cfg.Name, "account", acct.Label, "err", err)
			continue
		}
		route.noteAccount(acct.Label, false, nil, err)
		return res, err
	}
	if lastErr == nil {
		lastErr = errors.New("no accounts available")
	}
	return nil, lastErr
}

// completeAcross tries candidate routes for a non-streaming turn. Unlike a
// stream, the whole request can be retried on the next platform safely.
func (s *Server) completeAcross(ctx context.Context, tgt *routeTarget, routes []*platformRoute, req *ir.Request) (*upstream.Result, *platformRoute, error) {
	var lastErr error
	var lastRoute *platformRoute
	for _, route := range routes {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			break
		}
		release, lerr := route.acquireRequest(ctx)
		if lerr != nil {
			lastErr, lastRoute = lerr, route
			continue
		}
		attrs := newAttemptAttrs()
		res, err := s.completeOnRoute(ctx, route, req, attrs)
		release()
		s.observeAttempt(route, err, attrs, time.Now())
		if err == nil {
			route.recordSuccess()
			if res != nil {
				s.chargeTurnUsage(ctx, res.Usage)
			}
			return res, route, nil
		}
		lastErr, lastRoute = err, route
		if ctx.Err() == nil {
			route.recordFailure(err)
		}
		if ctx.Err() != nil || len(routes) == 1 || !autoCanTryNext(tgt, err) {
			s.refundIfNeverSent(ctx, nil, err)
			return nil, route, err
		}
		s.log.Warn("auto route failed, trying next platform",
			"platform", route.cfg.Name, "model", req.Model, "err", err)
	}
	if lastErr == nil {
		lastErr = errors.New("no routes available")
	}
	s.refundIfNeverSent(ctx, nil, lastErr)
	return nil, lastRoute, lastErr
}

// completeOnRoute tries each account of one platform for a non-streaming turn.
func (s *Server) completeOnRoute(ctx context.Context, route *platformRoute, req *ir.Request, attrs *attemptAttrs) (*upstream.Result, error) {
	reqRecFrom(ctx).setRoutePlatform(route.cfg.Name)
	accts := route.pool.Acquire()
	if len(accts) == 0 {
		return nil, errors.New("no accounts available")
	}
	var lastErr error
	for _, acct := range accts {
		if ctx.Err() != nil {
			lastErr = ctx.Err()
			break
		}
		if route.dailyQuotaReached(acct.Label) {
			s.log.Warn("account reached its daily quota, trying next", "platform", route.cfg.Name, "account", acct.Label)
			continue
		}
		reqRecFrom(ctx).setAccount(acct.Label)
		attrs.markStart()
		res, err := route.adapter.Complete(ctx, req, s.credentialFor(route, acct))
		if err == nil {
			attrs.markFirstByte()
			route.pool.Warm(acct.Label)
			rec := reqRecFrom(ctx)
			rec.setAccount(acct.Label)
			rec.setUsage(res.Usage)
			route.noteAccount(acct.Label, true, res.Usage, nil)
			return res, nil
		}
		lastErr = err
		route.noteAccount(acct.Label, false, nil, err)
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

// streamWithFailover is the single-route entry point kept for callers that
// already hold a route (and for tests).
func (s *Server) streamWithFailover(ctx context.Context, route *platformRoute, req *ir.Request, emit func(*ir.Event) error) (*upstream.Result, error) {
	tgt := &routeTarget{label: route.cfg.Name, routes: []*platformRoute{route}}
	res, _, err := s.streamAcross(ctx, tgt, tgt.routes, req, emit)
	return res, err
}

// completeWithFailover is the single-route non-streaming analogue.
func (s *Server) completeWithFailover(ctx context.Context, route *platformRoute, req *ir.Request) (*upstream.Result, error) {
	tgt := &routeTarget{label: route.cfg.Name, routes: []*platformRoute{route}}
	res, _, err := s.completeAcross(ctx, tgt, tgt.routes, req)
	return res, err
}

// writeTargetError writes an error produced while selecting a route (before
// any upstream call).
func (s *Server) writeTargetError(w http.ResponseWriter, err error) {
	var rse *routeSelectError
	if errors.As(err, &rse) {
		writeError(w, rse.status, rse.code, rse.message)
		return
	}
	s.writeUpstreamError(w, "", err)
}

// writeUpstreamError maps an upstream failure to a client-facing error.
//
// platform 只用于把话说明白（"pollinations 限流了"比"upstream: status 429"有用）；
// 具体的归类规则在 explain.go，那边有单测。
func (s *Server) writeUpstreamError(w http.ResponseWriter, platform string, err error) {
	var ple *platformLimitError
	if errors.As(err, &ple) {
		secs := int(math.Ceil(ple.RetryAfter.Seconds()))
		if secs < 1 {
			secs = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		writeError(w, http.StatusTooManyRequests, ple.Code, ple.Message)
		return
	}
	var rse *routeSelectError
	if errors.As(err, &rse) {
		writeError(w, rse.status, rse.code, rse.message)
		return
	}
	var unimplemented *web.UnimplementedError
	if errors.As(err, &unimplemented) {
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"this platform is not implemented yet: "+unimplemented.Detail)
		return
	}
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
		if ue.RetryAfter > 0 {
			secs := int(math.Ceil(ue.RetryAfter.Seconds()))
			if secs < 1 {
				secs = 1
			}
			w.Header().Set("Retry-After", strconv.Itoa(secs))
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
