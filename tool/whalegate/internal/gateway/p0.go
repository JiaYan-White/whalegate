package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"whalegate/internal/ir"
	"whalegate/internal/protocol/responses"
	"whalegate/internal/upstream"
)

// ---------------------------------------------------------------------------
// P0-2 / P1-29: Anthropic /v1/messages/count_tokens
// ---------------------------------------------------------------------------

// countTokensResponse is the Anthropic count_tokens response shape.
type countTokensResponse struct {
	InputTokens int `json:"input_tokens"`
}

// handleCountTokens answers POST /v1/messages/count_tokens. A native Anthropic
// platform forwards the client's body verbatim (preserving cache_control /
// thinking beta fields); every other platform gets a local, clearly-labelled
// estimate so Claude Code's pre-flight check never hard-fails.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request, tgt *routeTarget) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	var wire struct {
		Model    string          `json:"model"`
		System   json.RawMessage `json:"system"`
		Messages json.RawMessage `json:"messages"`
		Tools    json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "count_tokens: invalid JSON: "+err.Error())
		return
	}
	// Native forward, when a single native Anthropic candidate is in play.
	routes := tgt.routes
	if tgt.auto {
		var err error
		routes, err = s.autoPick(&ir.Request{Model: wire.Model})
		if err != nil {
			s.writeTargetError(w, err)
			return
		}
	}
	if len(routes) == 1 {
		if a, ok := routes[0].adapter.(*upstream.AnthropicAdapter); ok {
			accts := routes[0].pool.Acquire()
			if len(accts) > 0 {
				n, err := a.CountTokens(r.Context(), s.credentialFor(routes[0], accts[0]), body)
				if err == nil {
					writeJSON(w, http.StatusOK, countTokensResponse{InputTokens: n})
					return
				}
				s.log.Warn("count_tokens: upstream refused, using local estimate",
					"platform", routes[0].cfg.Name, "err", err)
			}
		}
	}
	// Local estimate: ~4 characters per token, plus a per-message overhead.
	// Anthropic's own endpoint is exact; this is a compatibility fallback.
	estimate := utf8.RuneCount(body) / 4
	var msgs []json.RawMessage
	_ = json.Unmarshal(wire.Messages, &msgs)
	estimate += len(msgs) * 4
	if estimate < 1 {
		estimate = 1
	}
	writeJSON(w, http.StatusOK, countTokensResponse{InputTokens: estimate})
}

// ---------------------------------------------------------------------------
// P0-5: Responses state (store / previous_response_id / GET / cancel)
// ---------------------------------------------------------------------------

// storedResponse is one saved Responses object. Only fields a client needs for
// a GET or a continuation are kept; no client credentials are stored.
type storedResponse struct {
	ID           string           `json:"id"`
	Object       string           `json:"object"`
	CreatedAt    int64            `json:"created_at"`
	Status       string           `json:"status"`
	Model        string           `json:"model"`
	Instructions string           `json:"instructions,omitempty"`
	Output       []responses.Item `json:"output"`
	Usage        *responses.Usage `json:"usage,omitempty"`
	Metadata     json.RawMessage  `json:"metadata,omitempty"`
	Platform     string           `json:"platform,omitempty"`
}

// turnInput is the conversation history a previous_response_id continues from.
type turnInput struct {
	Input        []responses.Item `json:"input"`
	Instructions string           `json:"instructions,omitempty"`
	Model        string           `json:"model,omitempty"`
	Platform     string           `json:"platform,omitempty"`
}

// responseStore is an in-memory, bounded store of recent turns. Responses state
// is a convenience for clients that send store: true and then continue with
// previous_response_id; it never needs to outlive the process.
type responseStore struct {
	mu      sync.RWMutex
	order   []string
	byID    map[string]*storedResponse
	history map[string]*turnInput
	limit   int
}

const responseStoreLimit = 512

func newResponseStore() *responseStore {
	return &responseStore{
		byID: map[string]*storedResponse{}, history: map[string]*turnInput{},
		limit: responseStoreLimit,
	}
}

func (s *responseStore) put(resp *storedResponse, turn *turnInput) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.byID[resp.ID]; !exists {
		s.order = append(s.order, resp.ID)
	}
	cp := *resp
	cp.Output = append([]responses.Item(nil), resp.Output...)
	s.byID[resp.ID] = &cp
	if turn != nil {
		h := *turn
		h.Input = append([]responses.Item(nil), turn.Input...)
		s.history[resp.ID] = &h
	}
	for len(s.order) > s.limit {
		old := s.order[0]
		s.order = s.order[1:]
		delete(s.byID, old)
		delete(s.history, old)
	}
}

func (s *responseStore) get(id string) *storedResponse {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v := s.byID[id]
	if v == nil {
		return nil
	}
	cp := *v
	return &cp
}

func (s *responseStore) continuation(id string) *turnInput {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v := s.history[id]
	if v == nil {
		return nil
	}
	cp := *v
	cp.Input = append([]responses.Item(nil), v.Input...)
	return &cp
}

// saveTurn records a completed response and the conversation that produced it.
func (s *Server) saveTurn(id, model, platform, instructions string,
	reqItems []responses.Item, out []responses.Item, usage *responses.Usage, metadata json.RawMessage) {
	if s.respStore == nil {
		return
	}
	s.respStore.put(&storedResponse{
		ID: id, Object: "response", CreatedAt: time.Now().Unix(), Status: "completed",
		Model: model, Instructions: instructions, Output: out, Usage: usage,
		Metadata: metadata, Platform: platform,
	}, &turnInput{
		Input:        append(append([]responses.Item(nil), reqItems...), out...),
		Instructions: instructions, Model: model, Platform: platform,
	})
}

// applyPreviousResponse expands previous_response_id in a Responses-shaped body
// so the upstream receives the full conversation it cannot know about. It also
// returns the previous turn's platform so a continuation can be pinned to it.
func (s *Server) applyPreviousResponse(body []byte) ([]byte, string, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return body, "", nil
	}
	prevRaw, ok := doc["previous_response_id"]
	if !ok {
		return body, "", nil
	}
	var prev string
	if err := json.Unmarshal(prevRaw, &prev); err != nil || prev == "" || s.respStore == nil {
		return body, "", nil
	}
	turn := s.respStore.continuation(prev)
	if turn == nil {
		return nil, "", &routeSelectError{http.StatusNotFound, "response_not_found",
			"previous_response_id " + prev + " 不在本机最近的会话记录里"}
	}
	var input []json.RawMessage
	if raw, ok := doc["input"]; ok {
		var one string
		if json.Unmarshal(raw, &one) == nil {
			input = append(input, mustJSON(map[string]any{
				"type": "message", "role": "user", "content": one,
			}))
		} else {
			var many []json.RawMessage
			if err := json.Unmarshal(raw, &many); err == nil {
				input = many
			}
		}
	}
	items := make([]json.RawMessage, 0, len(turn.Input)+len(input))
	for i := range turn.Input {
		items = append(items, mustJSON(&turn.Input[i]))
	}
	items = append(items, input...)
	doc["input"] = mustJSON(items)
	delete(doc, "previous_response_id")
	if turn.Instructions != "" {
		if _, ok := doc["instructions"]; !ok {
			doc["instructions"] = mustJSON(turn.Instructions)
		}
	}
	return mustJSON(doc), turn.Platform, nil
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return b
}

// handleResponseGet serves GET /v1/responses/{id}.
func (s *Server) handleResponseGet(w http.ResponseWriter, r *http.Request, id string) {
	id = strings.TrimSpace(strings.TrimSuffix(id, "/"))
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "unknown_path", "not found")
		return
	}
	if s.respStore == nil {
		writeError(w, http.StatusNotFound, "response_not_found", "response storage is unavailable")
		return
	}
	resp := s.respStore.get(id)
	if resp == nil {
		writeError(w, http.StatusNotFound, "response_not_found", "no stored response with id "+id)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleResponseAction serves POST /v1/responses/{id}/cancel explicitly:
// background mode isn't implemented, so a cancel is answered instead of being
// mistaken for a generation request and 404'd by the upstream.
func (s *Server) handleResponseAction(w http.ResponseWriter, r *http.Request, rest string) {
	if !strings.HasSuffix(rest, "/cancel") {
		writeError(w, http.StatusNotFound, "unknown_path", "not found")
		return
	}
	id := strings.TrimSuffix(rest, "/cancel")
	if s.respStore == nil || s.respStore.get(id) == nil {
		writeError(w, http.StatusNotFound, "response_not_found", "no stored response with id "+id)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": id, "object": "response", "status": "completed",
	})
}

// ---------------------------------------------------------------------------
// P0-13: constrain WHALEGATE_DUMP_CLIENT
// ---------------------------------------------------------------------------

// dumpClientBody writes a raw client body for debugging only when the request
// came from loopback and the output stays inside <session_dir>/dumps. An
// arbitrary path (or a remote client choosing where to write) is refused; a
// bare name gets a timestamped prefix so successive requests never overwrite.
func (s *Server) dumpClientBody(r *http.Request, body []byte) {
	spec := strings.TrimSpace(os.Getenv("WHALEGATE_DUMP_CLIENT"))
	if spec == "" || !loopbackHost(r.RemoteAddr) {
		return
	}
	dir, err := s.sessionDir()
	if err != nil {
		return
	}
	base := filepath.Join(dir, "dumps")
	var path string
	if filepath.IsAbs(spec) || strings.ContainsAny(spec, "/\\") {
		clean := filepath.Clean(spec)
		prefix := strings.ToLower(filepath.Clean(base) + string(filepath.Separator))
		if !strings.HasPrefix(strings.ToLower(clean), prefix) {
			s.log.Warn("WHALEGATE_DUMP_CLIENT ignored: path outside the data dir")
			return
		}
		path = clean
	} else {
		path = filepath.Join(base, time.Now().Format("20060102-150405.000000000")+"-"+spec)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return
	}
	if err := os.WriteFile(path, body, 0o600); err != nil {
		s.log.Warn("WHALEGATE_DUMP_CLIENT write failed", "err", err)
	}
}

// ---------------------------------------------------------------------------
// P2-36: pass-through endpoints (embeddings / images / model detail)
// ---------------------------------------------------------------------------

// passthroughAdapter is an optional capability: forward one JSON body to a
// fixed path and hand back the provider's response verbatim.
type passthroughAdapter interface {
	Passthrough(ctx context.Context, path string, cred upstream.Credential, body []byte) (int, []byte, error)
}

// handlePassthrough forwards /v1/embeddings and /v1/images/generations to a
// compatible upstream when its adapter supports it, and answers 501 otherwise.
func (s *Server) handlePassthrough(w http.ResponseWriter, r *http.Request, route *platformRoute, name string) {
	body, ok := s.readBody(w, r)
	if !ok {
		return
	}
	pa, ok := route.adapter.(passthroughAdapter)
	if !ok {
		writeError(w, http.StatusNotImplemented, "not_implemented",
			"this platform does not support /v1/"+name)
		return
	}
	accts := route.pool.Acquire()
	if len(accts) == 0 {
		writeError(w, http.StatusServiceUnavailable, "no_accounts", "no account is configured for this platform")
		return
	}
	status, data, err := pa.Passthrough(r.Context(), "/v1/"+name, s.credentialFor(route, accts[0]), body)
	if err != nil {
		s.writeUpstreamError(w, route.cfg.Name, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// handleModelGet serves GET /v1/models/{id} from the configured or discovered
// catalog. There is no upstream "retrieve model" call in the adapter interface,
// so this is a local lookup by design.
func (s *Server) handleModelGet(w http.ResponseWriter, r *http.Request, route *platformRoute, id string) {
	id = strings.TrimSpace(strings.TrimSuffix(id, "/"))
	if id == "" || strings.Contains(id, "/") {
		writeError(w, http.StatusNotFound, "unknown_path", "not found")
		return
	}
	models := route.cfg.Models
	if len(models) == 0 {
		if d := s.models.get(route.cfg.Name); d != nil {
			models = d.Models
		}
	}
	for _, m := range models {
		if m == id {
			writeJSON(w, http.StatusOK, map[string]any{
				"id": m, "object": "model", "type": "model",
				"created": time.Now().Unix(), "owned_by": route.cfg.Name,
			})
			return
		}
	}
	writeError(w, http.StatusNotFound, "model_not_found", "no model named "+id)
}
