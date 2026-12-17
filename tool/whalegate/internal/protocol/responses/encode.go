package responses

import (
	"encoding/json"
	"fmt"
	"time"

	"whalegate/internal/ir"
)

// EncodeRequest converts the IR into final Responses request JSON.
//
// The IR is authoritative for the fields it models, but everything else the
// client sent (include, truncation, prompt_cache_key, service_tier, unknown
// future knobs) is preserved by layering the modelled object over Request.RawBody.
// Dropping those fields is what makes a "compatible" proxy quietly break Codex:
// it validates the echoed request shape against what it asked for.
func EncodeRequest(r *ir.Request) ([]byte, error) {
	w := &Request{
		Model:             r.Model,
		Instructions:      r.Instructions,
		ParallelToolCalls: r.ParallelToolCalls,
		Temperature:       r.Temperature,
		TopP:              r.TopP,
		MaxOutputTokens:   r.MaxOutputTokens,
		Background:        r.Background,
		Store:             r.Store,
		Metadata:          r.Metadata,
		ToolChoice:        EncodeToolChoice(r.ToolChoice),
	}
	stream := r.Stream
	w.Stream = &stream
	if r.Reasoning != nil {
		w.Reasoning = &Reasoning{Effort: r.Reasoning.Effort, Summary: r.Reasoning.Summary}
	}
	if r.Text != nil && r.Text.Format != nil {
		w.Text = &TextConfig{Format: &TextFormat{
			Type: r.Text.Format.Type, Name: r.Text.Format.Name,
			Schema: r.Text.Format.Schema, Strict: r.Text.Format.Strict,
		}}
	}
	// Emit input items as raw JSON: items we model are marshalled, items we do
	// NOT model (additional_tools with nested namespace tool trees,
	// local_shell_call, item_reference, compaction, mcp_*, ...) are re-emitted
	// from their original bytes. Round-tripping the latter through the typed
	// Item struct would silently drop every field it does not declare — which is
	// exactly how an additional_tools item degrades to {"type":"additional_tools"}
	// with no tools payload and makes the upstream 400.
	items := make([]json.RawMessage, 0, len(r.Input))
	for i := range r.Input {
		items = append(items, encodeItemRaw(&r.Input[i]))
	}
	w.Input, _ = json.Marshal(items)

	for _, t := range r.Tools {
		if t.Kind == ir.ToolBuiltin && len(t.Raw) > 0 {
			var raw Tool
			if err := json.Unmarshal(t.Raw, &raw); err == nil {
				w.Tools = append(w.Tools, raw)
				continue
			}
		}
		tool := Tool{Type: string(t.Kind), Name: t.Name, Description: t.Description, Parameters: t.Parameters}
		if t.Format != nil {
			tool.Format = &CustomFormat{Type: t.Format.Type, Syntax: t.Format.Syntax, Definition: t.Format.Definition}
		}
		w.Tools = append(w.Tools, tool)
	}

	overlay, err := marshalToMap(w)
	if err != nil {
		return nil, err
	}
	base := map[string]any{}
	// Only a Responses-shaped client body may be used as the extras base. A chat
	// or Messages body has `messages`/`max_tokens` at the top level; merging it
	// would send parameters this endpoint rejects, breaking the gateway's own
	// chat→Responses translation. SourceProtocol is empty only for requests
	// constructed directly in tests, which are Responses-shaped by convention.
	if len(r.RawBody) > 0 && (r.SourceProtocol == "" || r.SourceProtocol == ir.ProtocolResponses) {
		if err := json.Unmarshal(r.RawBody, &base); err != nil {
			base = map[string]any{}
		}
		// Defence in depth: never forward a foreign shape even if a caller
		// forgets to tag the request.
		if _, foreign := base["messages"]; foreign {
			base = map[string]any{}
		}
	}
	for k, v := range overlay {
		base[k] = v
	}
	return json.Marshal(base)
}

func marshalToMap(v any) (map[string]any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("responses: encode: %w", err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("responses: encode: %w", err)
	}
	return m, nil
}

// encodeItemRaw returns the wire bytes for one input item: verbatim for kinds
// the IR does not model, encoded otherwise.
func encodeItemRaw(it *ir.Item) json.RawMessage {
	switch it.Kind {
	case ir.KindMessage, ir.KindReasoning, ir.KindFunctionCall,
		ir.KindFunctionCallOutput, ir.KindCustomToolCall, ir.KindCustomToolCallOutput:
		b, _ := json.Marshal(encodeItem(it))
		return b
	default:
		if len(it.Raw) > 0 {
			return it.Raw
		}
		b, _ := json.Marshal(encodeItem(it))
		return b
	}
}

func encodeItem(it *ir.Item) Item {
	out := Item{
		ID:               it.ID,
		CallID:           it.CallID,
		Name:             it.Name,
		Arguments:        it.Arguments,
		Input:            it.Input,
		Output:           it.Output,
		EncryptedContent: it.EncryptedContent,
	}
	switch it.Kind {
	case ir.KindMessage:
		out.Type = "message"
		out.Role = string(it.Role)
		out.Content, _ = json.Marshal(encodeParts(it.Content))
	case ir.KindReasoning:
		out.Type = "reasoning"
		for _, p := range it.Summary {
			out.Summary = append(out.Summary, SummaryPart{Type: "summary_text", Text: p.Text})
		}
		if len(it.Content) > 0 {
			out.Content, _ = json.Marshal(encodeParts(it.Content))
		}
	case ir.KindFunctionCall:
		out.Type = "function_call"
	case ir.KindFunctionCallOutput:
		out.Type = "function_call_output"
	case ir.KindCustomToolCall:
		out.Type = "custom_tool_call"
	case ir.KindCustomToolCallOutput:
		out.Type = "custom_tool_call_output"
	}
	// Unknown kinds carry their original wire JSON and must be re-emitted
	// verbatim; this is what keeps local_shell_call / item_reference /
	// compaction / mcp_* items from degrading into an empty type string.
	if out.Type == "" && len(it.Raw) > 0 {
		var passthrough Item
		if err := json.Unmarshal(it.Raw, &passthrough); err == nil {
			return passthrough
		}
	}
	return out
}

func encodeParts(parts []ir.Part) []Part {
	out := make([]Part, 0, len(parts))
	for _, p := range parts {
		wp := Part{Text: p.Text, Detail: p.Detail, Refusal: p.Refusal}
		switch p.Type {
		case ir.PartInputText:
			wp.Type = "input_text"
		case ir.PartOutputText:
			wp.Type = "output_text"
		case ir.PartSummaryText:
			wp.Type = "summary_text"
		case ir.PartImage:
			wp.Type = "input_image"
			b, _ := json.Marshal(map[string]string{"url": p.ImageURL})
			wp.ImageURL = b
		case ir.PartRefusal:
			wp.Type = "refusal"
		default:
			wp.Type = string(p.Type)
		}
		out = append(out, wp)
	}
	return out
}

// ItemsFromIR exposes the wire item shape of IR items for callers that need to
// store or replay a response outside the encoder (gateway response store).
func ItemsFromIR(items []ir.Item) []Item {
	out := make([]Item, 0, len(items))
	for i := range items {
		out = append(out, encodeItem(&items[i]))
	}
	return out
}

// ResponseFromItems assembles a completed non-streaming Response.
func ResponseFromItems(id, model string, items []ir.Item, usage *ir.Usage, status string) *Response {
	return ResponseFromItemsWith(id, model, "", items, usage, status, nil)
}

// ResponseFromItemsWith is ResponseFromItems plus created_at, instructions and
// metadata; the stored-response GET path uses it to replay a saved object.
func ResponseFromItemsWith(id, model, instructions string, items []ir.Item, usage *ir.Usage, status string, metadata json.RawMessage) *Response {
	resp := &Response{
		ID:           id,
		Object:       "response",
		Status:       status,
		Model:        model,
		Instructions: instructions,
		Metadata:     metadata,
		Output:       make([]Item, 0, len(items)),
	}
	if resp.CreatedAt == 0 {
		resp.CreatedAt = time.Now().Unix()
	}
	for i := range items {
		resp.Output = append(resp.Output, encodeItem(&items[i]))
	}
	if usage != nil {
		resp.Usage = &Usage{
			InputTokens:  usage.InputTokens,
			OutputTokens: usage.OutputTokens,
			TotalTokens:  usage.InputTokens + usage.OutputTokens,
		}
		if usage.CachedTokens > 0 {
			resp.Usage.InputTokensDetails = &InputTokenDetails{CachedTokens: usage.CachedTokens}
		}
		if usage.ReasoningTokens > 0 {
			resp.Usage.OutputTokensDetails = &OutputTokenDetails{ReasoningTokens: usage.ReasoningTokens}
		}
	}
	return resp
}

// SSEFrame renders one SSE frame: "event: <type>\ndata: <json>\n\n".
func SSEFrame(evType string, payload any) ([]byte, error) {
	b, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("responses: marshal event: %w", err)
	}
	buf := make([]byte, 0, len(b)+len(evType)+16)
	buf = append(buf, "event: "...)
	buf = append(buf, evType...)
	buf = append(buf, '\n')
	buf = append(buf, "data: "...)
	buf = append(buf, b...)
	buf = append(buf, '\n', '\n')
	return buf, nil
}
