package upstream

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"

	"whalegate/internal/ir"
	"whalegate/internal/protocol/chat"
)

// ChatAdapter talks to any OpenAI Chat Completions endpoint (OpenAI, Kilo,
// Cloudflare Workers AI, NVIDIA NIM in chat mode, Ark, OpenRouter, Zhipu,
// Qianfan, ModelScope, ...).
//
// Auth is provider-specific, so the header shape is configurable:
//
//   - Authorization: Bearer <key>   (the default; OpenAI-compatible)
//   - x-api-key: <key>              (Anthropic-style relays)
//   - none                          (Kilo's anonymous gateway)
//
// A platform that needs an extra static header (Cloudflare's account routing,
// for instance) declares it through Headers / base_url instead.
type ChatAdapter struct {
	BaseURL    string
	Doer       HTTPDoer
	Headers    map[string]string
	Path       string // defaults to /v1/chat/completions
	ModelsPath string // defaults to /v1/models
	AuthHeader string // defaults to "Authorization"; "none" disables the key
	AuthScheme string // defaults to "Bearer "; "" sends the raw key
}

// Name identifies the adapter in logs.
func (a *ChatAdapter) Name() string { return "openai_chat" }

func (a *ChatAdapter) basePath() string {
	if a.Path != "" {
		return a.Path
	}
	return "/v1/chat/completions"
}

func (a *ChatAdapter) modelsPath() string {
	if a.ModelsPath != "" {
		return a.ModelsPath
	}
	return "/v1/models"
}

func (a *ChatAdapter) headers(cred Credential) map[string]string {
	h := map[string]string{}
	for k, v := range a.Headers {
		h[k] = v
	}
	for k, v := range cred.ExtraHeaders {
		h[k] = v
	}
	switch strings.ToLower(a.AuthHeader) {
	case "none":
		// Anonymous upstream: send no credential at all.
	case "":
		if cred.APIKey != "" {
			h["Authorization"] = a.AuthScheme + cred.APIKey
		}
	case "x-api-key":
		if cred.APIKey != "" {
			h["x-api-key"] = cred.APIKey
		}
	default:
		if cred.APIKey != "" {
			h[a.AuthHeader] = a.AuthScheme + cred.APIKey
		}
	}
	h["Accept"] = "text/event-stream"
	return h
}

// Stream performs a streaming turn.
func (a *ChatAdapter) Stream(ctx context.Context, req *ir.Request, cred Credential, emit func(*ir.Event) error) (*Result, error) {
	req.Stream = true
	body, err := chat.EncodeRequest(req)
	if err != nil {
		return nil, err
	}
	if p := os.Getenv("WHALEGATE_DUMP"); p != "" {
		_ = os.WriteFile(p, body, 0o644)
	}
	headers := a.headers(cred)
	status, header, reader, err := doStream(ctx, a.Doer, "POST", joinURL(a.BaseURL, a.basePath()), headers, body)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		data := ReadErrorBody(reader)
		reader.Close()
		return nil, NewStatusError(status, header.Get("Retry-After"), data)
	}
	defer reader.Close()

	sr := chat.NewStreamReader(reader)
	res := &Result{Finish: ir.FinishStop}
	for {
		ev, err := sr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return res, err
		}
		if ev.Usage != nil {
			res.Usage = ev.Usage
		}
		switch ev.Type {
		case ir.EventItemAdded:
			if ev.Item != nil {
				res.Items = upsertItem(res.Items, ev.Item)
			}
		case ir.EventItemDone:
			if ev.Item != nil {
				res.Items = upsertItem(res.Items, ev.Item)
			}
		case ir.EventCompleted:
			res.Finish = ev.Finish
		case ir.EventFailed:
			return res, &UpstreamError{Body: ev.Error}
		}
		if emit != nil {
			if err := emit(ev); err != nil {
				return res, err
			}
		}
		if ev.Type == ir.EventCompleted || ev.Type == ir.EventFailed {
			break
		}
	}
	if res.Finish == "" {
		res.Finish = sr.Finish()
	}
	return res, nil
}

// Complete performs a non-streaming turn.
func (a *ChatAdapter) Complete(ctx context.Context, req *ir.Request, cred Credential) (*Result, error) {
	req.Stream = false
	body, err := chat.EncodeRequest(req)
	if err != nil {
		return nil, err
	}
	headers := a.headers(cred)
	delete(headers, "Accept")
	status, header, data, err := doJSON(ctx, a.Doer, "POST", joinURL(a.BaseURL, a.basePath()), headers, body)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, NewStatusError(status, header.Get("Retry-After"), data)
	}
	items, usage, finish, err := chat.DecodeResponse(data)
	if err != nil {
		return nil, err
	}
	return &Result{Items: items, Usage: usage, Finish: finish}, nil
}

// Models lists the models advertised by the upstream.
func (a *ChatAdapter) Models(ctx context.Context, cred Credential) ([]string, error) {
	h := a.headers(cred)
	delete(h, "Accept")
	status, header, data, err := doJSON(ctx, a.Doer, "GET", joinURL(a.BaseURL, a.modelsPath()), h, nil)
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
