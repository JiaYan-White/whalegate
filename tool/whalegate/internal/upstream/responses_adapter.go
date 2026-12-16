package upstream

import (
	"context"
	"encoding/json"
	"io"
	"os"

	"whalegate/internal/ir"
	"whalegate/internal/protocol/responses"
)

// ResponsesAdapter talks to an OpenAI Responses-compatible endpoint
// (official OpenAI, or any relay that implements /v1/responses).
type ResponsesAdapter struct {
	BaseURL    string
	Doer       HTTPDoer
	Headers    map[string]string
	Path       string // defaults to /v1/responses
	ModelsPath string // defaults to /v1/models
}

// Name identifies the adapter in logs.
func (a *ResponsesAdapter) Name() string { return "openai_responses" }

func (a *ResponsesAdapter) path() string {
	if a.Path != "" {
		return a.Path
	}
	return "/v1/responses"
}

func (a *ResponsesAdapter) modelsPath() string {
	if a.ModelsPath != "" {
		return a.ModelsPath
	}
	return "/v1/models"
}

func (a *ResponsesAdapter) headers(cred Credential) map[string]string {
	h := map[string]string{}
	for k, v := range a.Headers {
		h[k] = v
	}
	for k, v := range cred.ExtraHeaders {
		h[k] = v
	}
	if cred.APIKey != "" {
		h["Authorization"] = "Bearer " + cred.APIKey
	}
	h["Accept"] = "text/event-stream"
	return h
}

// Stream performs a streaming turn.
func (a *ResponsesAdapter) Stream(ctx context.Context, req *ir.Request, cred Credential, emit func(*ir.Event) error) (*Result, error) {
	stream := true
	req.Stream = stream
	body, err := responses.EncodeRequest(req)
	if err != nil {
		return nil, err
	}
	if p := os.Getenv("WHALEGATE_DUMP"); p != "" {
		_ = os.WriteFile(p, body, 0o644)
	}
	headers := a.headers(cred)
	status, header, reader, err := doStream(ctx, a.Doer, "POST", joinURL(a.BaseURL, a.path()), headers, body)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		data := ReadErrorBody(reader)
		reader.Close()
		return nil, NewStatusError(status, header.Get("Retry-After"), data)
	}
	defer reader.Close()

	sr := responses.NewStreamReader(reader)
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
		if ev.Finish != "" {
			res.Finish = ev.Finish
		}
		if ev.Item != nil {
			res.Items = upsertItem(res.Items, ev.Item)
		}
		if emit != nil {
			if err := emit(ev); err != nil {
				return res, err
			}
		}
	}
	return res, nil
}

// Complete performs a non-streaming turn.
func (a *ResponsesAdapter) Complete(ctx context.Context, req *ir.Request, cred Credential) (*Result, error) {
	req.Stream = false
	body, err := responses.EncodeRequest(req)
	if err != nil {
		return nil, err
	}
	headers := a.headers(cred)
	status, header, data, err := doJSON(ctx, a.Doer, "POST", joinURL(a.BaseURL, a.path()), headers, body)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, NewStatusError(status, header.Get("Retry-After"), data)
	}
	items, usage, finish, err := responses.DecodeResponse(data)
	if err != nil {
		return nil, err
	}
	return &Result{Items: items, Usage: usage, Finish: finish}, nil
}

// Models lists the models advertised by the upstream.
func (a *ResponsesAdapter) Models(ctx context.Context, cred Credential) ([]string, error) {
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

// upsertItem keeps the latest full version of an item, preserving order.
func upsertItem(items []ir.Item, item *ir.Item) []ir.Item {
	for i := range items {
		if items[i].ID != "" && items[i].ID == item.ID {
			items[i] = *item
			return items
		}
	}
	return append(items, *item)
}
