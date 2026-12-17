package upstream

import (
	"context"
	"encoding/json"
	"os"

	"whalegate/internal/ir"
	"whalegate/internal/protocol/anthropic"
)

// AnthropicAdapter talks to the Anthropic Messages API (/v1/messages).
type AnthropicAdapter struct {
	BaseURL string
	Version string // anthropic-version header; defaults to 2023-06-01
	Doer    HTTPDoer
	Headers map[string]string
}

// Name identifies the adapter in logs.
func (a *AnthropicAdapter) Name() string { return "anthropic" }

func (a *AnthropicAdapter) headers(cred Credential) map[string]string {
	h := map[string]string{"anthropic-version": a.Version}
	if h["anthropic-version"] == "" {
		h["anthropic-version"] = "2023-06-01"
	}
	for k, v := range a.Headers {
		h[k] = v
	}
	for k, v := range cred.ExtraHeaders {
		h[k] = v
	}
	if cred.APIKey != "" {
		h["x-api-key"] = cred.APIKey
	}
	h["Accept"] = "text/event-stream"
	return h
}

// Stream performs a streaming turn, translating Anthropic SSE into IR events.
func (a *AnthropicAdapter) Stream(ctx context.Context, req *ir.Request, cred Credential, emit func(*ir.Event) error) (*Result, error) {
	wire, err := anthropic.EncodeRequest(req, req.Model)
	if err != nil {
		return nil, err
	}
	wire.Stream = true
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}
	if p := os.Getenv("WHALEGATE_DUMP"); p != "" {
		_ = os.WriteFile(p, body, 0o644)
	}
	status, header, reader, err := doStream(ctx, a.Doer, "POST", joinURL(a.BaseURL, "/v1/messages"), a.headers(cred), body)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		data := ReadErrorBody(reader)
		reader.Close()
		return nil, NewStatusError(status, header.Get("Retry-After"), data)
	}
	defer reader.Close()

	items, usage, stopReason, err := anthropic.DecodeStream(reader, emit)
	res := &Result{Items: items, Usage: usage, Finish: anthropicFinish(stopReason)}
	if err != nil {
		return res, err
	}
	return res, nil
}

// Complete performs a non-streaming turn.
func (a *AnthropicAdapter) Complete(ctx context.Context, req *ir.Request, cred Credential) (*Result, error) {
	wire, err := anthropic.EncodeRequest(req, req.Model)
	if err != nil {
		return nil, err
	}
	wire.Stream = false
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, err
	}
	if p := os.Getenv("WHALEGATE_DUMP"); p != "" {
		_ = os.WriteFile(p, body, 0o644)
	}
	h := a.headers(cred)
	delete(h, "Accept")
	status, header, data, err := doJSON(ctx, a.Doer, "POST", joinURL(a.BaseURL, "/v1/messages"), h, body)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, NewStatusError(status, header.Get("Retry-After"), data)
	}
	items, usage, finish, err := anthropic.DecodeResponse(data)
	if err != nil {
		return nil, err
	}
	return &Result{Items: items, Usage: usage, Finish: finish}, nil
}

// Models lists models. Anthropic has no /v1/models on older keys, so an error
// here is non-fatal and callers fall back to the configured model list.
func (a *AnthropicAdapter) Models(ctx context.Context, cred Credential) ([]string, error) {
	h := a.headers(cred)
	delete(h, "Accept")
	status, header, data, err := doJSON(ctx, a.Doer, "GET", joinURL(a.BaseURL, "/v1/models"), h, nil)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, NewStatusError(status, header.Get("Retry-After"), data)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// CountTokens forwards /v1/messages/count_tokens to a native Anthropic
// upstream, including cache_control / thinking beta fields the gateway does not
// model. It returns the provider's own input_tokens estimate.
func (a *AnthropicAdapter) CountTokens(ctx context.Context, cred Credential, body []byte) (int, error) {
	h := a.headers(cred)
	delete(h, "Accept")
	status, header, data, err := doJSON(ctx, a.Doer, "POST", joinURL(a.BaseURL, "/v1/messages/count_tokens"), h, body)
	if err != nil {
		return 0, err
	}
	if status != 200 {
		return 0, NewStatusError(status, header.Get("Retry-After"), data)
	}
	var out struct {
		InputTokens int `json:"input_tokens"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return 0, err
	}
	return out.InputTokens, nil
}

func anthropicFinish(stop string) string {
	switch stop {
	case "tool_use":
		return ir.FinishToolCalls
	case "max_tokens":
		return ir.FinishLength
	case "refusal":
		return ir.FinishContent
	default:
		return ir.FinishStop
	}
}
