package responses

import (
	"encoding/json"
	"fmt"
	"strings"

	"whalegate/internal/ir"
)

// DecodeRequest parses a Responses request body into the protocol-neutral IR.
func DecodeRequest(body []byte) (*ir.Request, error) {
	var r Request
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("responses: invalid request json: %w", err)
	}
	out := &ir.Request{
		Model:              r.Model,
		SourceProtocol:     ir.ProtocolResponses,
		Instructions:       r.Instructions,
		ParallelToolCalls:  r.ParallelToolCalls,
		Temperature:        r.Temperature,
		TopP:               r.TopP,
		MaxOutputTokens:    r.MaxOutputTokens,
		Stream:             r.Stream != nil && *r.Stream,
		Background:         r.Background,
		Store:              r.Store,
		PreviousResponseID: r.PreviousResponseID,
		Metadata:           r.Metadata,
		ToolChoice:         decodeToolChoice(r.ToolChoice),
	}
	if r.Reasoning != nil {
		out.Reasoning = &ir.Reasoning{Effort: r.Reasoning.Effort, Summary: r.Reasoning.Summary}
	}
	if r.Text != nil && r.Text.Format != nil {
		out.Text = &ir.TextConfig{Format: &ir.TextFormat{
			Type:   r.Text.Format.Type,
			Name:   r.Text.Format.Name,
			Schema: r.Text.Format.Schema,
			Strict: r.Text.Format.Strict,
		}}
	}

	items, err := decodeInput(r.Input)
	if err != nil {
		return nil, err
	}
	out.Input = items

	for _, t := range r.Tools {
		out.Tools = append(out.Tools, decodeTool(t))
	}
	return out, nil
}

// decodeToolChoice maps "auto"/"required"/"none" or a named tool object onto the
// canonical IR form. An unrecognised shape yields nil, which leaves the client's
// original tool_choice in place through RawBody when the upstream also speaks
// Responses.
func decodeToolChoice(raw json.RawMessage) *ir.ToolChoice {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return nil
	}
	if strings.HasPrefix(t, `"`) {
		var mode string
		if err := json.Unmarshal(raw, &mode); err != nil {
			return nil
		}
		switch ir.ToolChoiceMode(mode) {
		case ir.ToolChoiceAuto, ir.ToolChoiceRequired, ir.ToolChoiceNone:
			return &ir.ToolChoice{Mode: ir.ToolChoiceMode(mode)}
		}
		return nil
	}
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	if (obj.Type == "function" || obj.Type == "custom") && obj.Name != "" {
		return &ir.ToolChoice{Mode: ir.ToolChoiceFunction, Name: obj.Name}
	}
	return nil
}

// EncodeToolChoice renders the canonical form as Responses "tool_choice": the
// bare strings for the modes, an object for a named tool.
func EncodeToolChoice(tc *ir.ToolChoice) json.RawMessage {
	if tc == nil {
		return nil
	}
	switch tc.Mode {
	case ir.ToolChoiceAuto, ir.ToolChoiceRequired, ir.ToolChoiceNone:
		b, _ := json.Marshal(string(tc.Mode))
		return b
	case ir.ToolChoiceFunction:
		if tc.Name == "" {
			return nil
		}
		b, _ := json.Marshal(struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}{"function", tc.Name})
		return b
	}
	return nil
}

// decodeTool maps one wire tool into the IR, keeping raw JSON for built-in tools.
func decodeTool(t Tool) ir.Tool {
	tool := ir.Tool{
		Raw:         mustMarshal(t),
		Name:        t.Name,
		Description: t.Description,
		Parameters:  t.Parameters,
	}
	switch {
	case t.Type == "function":
		tool.Kind = ir.ToolFunction
	case t.Type == "custom":
		tool.Kind = ir.ToolCustom
		if t.Format != nil {
			tool.Format = &ir.CustomFormat{Type: t.Format.Type, Syntax: t.Format.Syntax, Definition: t.Format.Definition}
		}
	default:
		// Built-in tool (web_search, file_search, ...). Keep the raw JSON so
		// an upstream that understands it can receive it unchanged.
		tool.Kind = ir.ToolBuiltin
	}
	return tool
}

// decodeInput handles "input" being either a plain string or an array of items.
func decodeInput(raw json.RawMessage) ([]ir.Item, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("responses: invalid string input: %w", err)
		}
		return []ir.Item{{
			Kind:    ir.KindMessage,
			Role:    ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: s}},
		}}, nil
	}
	// Decode element-by-element from the ORIGINAL bytes: we must be able to hand
	// back any item we do not model (additional_tools with nested namespace
	// tool trees, local_shell_call, item_reference, compaction, mcp_*, ...)
	// byte-for-byte, and unmarshalling into the Item struct first would silently
	// drop every field the struct does not declare.
	var raws []json.RawMessage
	if err := json.Unmarshal(raw, &raws); err != nil {
		return nil, fmt.Errorf("responses: invalid input array: %w", err)
	}
	out := make([]ir.Item, 0, len(raws))
	for _, r := range raws {
		var it Item
		if err := json.Unmarshal(r, &it); err != nil {
			return nil, fmt.Errorf("responses: invalid input item: %w", err)
		}
		out = append(out, decodeItem(it, r))
	}
	return out, nil
}

func decodeItem(it Item, rawItem json.RawMessage) ir.Item {
	item := ir.Item{
		ID:               it.ID,
		CallID:           it.CallID,
		Name:             it.Name,
		Arguments:        it.Arguments,
		Input:            it.Input,
		Output:           it.Output,
		EncryptedContent: it.EncryptedContent,
	}
	switch it.Type {
	case "message", "":
		item.Kind = ir.KindMessage
		item.Role = ir.Role(it.Role)
		item.Content = decodeParts(it.Content)
	case "reasoning":
		item.Kind = ir.KindReasoning
		for _, s := range it.Summary {
			item.Summary = append(item.Summary, ir.Part{Type: ir.PartSummaryText, Text: s.Text})
		}
		if len(it.Content) > 0 {
			item.Content = decodeParts(it.Content)
		}
	case "function_call":
		item.Kind = ir.KindFunctionCall
	case "function_call_output":
		item.Kind = ir.KindFunctionCallOutput
	case "custom_tool_call":
		item.Kind = ir.KindCustomToolCall
	case "custom_tool_call_output":
		item.Kind = ir.KindCustomToolCallOutput
	default:
		item.Kind = ir.ItemKind(it.Type)
		item.Content = decodeParts(it.Content)
		// Keep the ORIGINAL bytes so unknown item types (additional_tools with
		// nested namespace tool trees, local_shell_call, item_reference,
		// compaction, mcp_*, ...) survive a round-trip verbatim instead of
		// collapsing to "type":"" — or losing their payload — and being
		// rejected by the upstream.
		item.Raw = rawItem
	}
	return item
}

func decodeParts(raw json.RawMessage) []ir.Part {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return []ir.Part{{Type: ir.PartInputText, Text: s}}
		}
		return nil
	}
	var parts []Part
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil
	}
	out := make([]ir.Part, 0, len(parts))
	for _, p := range parts {
		irp := ir.Part{Text: p.Text, Refusal: p.Refusal, Detail: p.Detail}
		switch p.Type {
		case "input_text":
			irp.Type = ir.PartInputText
		case "output_text":
			irp.Type = ir.PartOutputText
		case "summary_text":
			irp.Type = ir.PartSummaryText
		case "input_image":
			irp.Type = ir.PartImage
			irp.ImageURL, irp.MediaType = decodeImageURL(p.ImageURL)
		case "refusal":
			irp.Type = ir.PartRefusal
		default:
			irp.Type = ir.PartType(p.Type)
		}
		out = append(out, irp)
	}
	return out
}

// decodeImageURL accepts either `"https://..."` or `{"url":"https://..."}`.
func decodeImageURL(raw json.RawMessage) (url, mediaType string) {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return "", ""
	}
	if strings.HasPrefix(t, `"`) {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s, ""
	}
	var obj struct {
		URL       string `json:"url"`
		MediaType string `json:"media_type"`
	}
	_ = json.Unmarshal(raw, &obj)
	return obj.URL, obj.MediaType
}

func mustMarshal(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return b
}

// DecodeResponse parses a completed (non-streaming) Responses body.
func DecodeResponse(body []byte) ([]ir.Item, *ir.Usage, string, error) {
	var r Response
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, nil, "", fmt.Errorf("responses: invalid response json: %w", err)
	}
	if r.Error != nil {
		return nil, nil, "", fmt.Errorf("responses: upstream error: %s", r.Error.Message)
	}
	items := make([]ir.Item, 0, len(r.Output))
	for _, it := range r.Output {
		items = append(items, decodeItem(it, mustMarshal(it)))
	}
	var usage *ir.Usage
	if r.Usage != nil {
		usage = &ir.Usage{InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens}
		if r.Usage.InputTokensDetails != nil {
			usage.CachedTokens = r.Usage.InputTokensDetails.CachedTokens
		}
		if r.Usage.OutputTokensDetails != nil {
			usage.ReasoningTokens = r.Usage.OutputTokensDetails.ReasoningTokens
		}
	}
	finish := ir.FinishStop
	for _, it := range items {
		if it.Kind == ir.KindFunctionCall || it.Kind == ir.KindCustomToolCall {
			finish = ir.FinishToolCalls
			break
		}
	}
	return items, usage, finish, nil
}
