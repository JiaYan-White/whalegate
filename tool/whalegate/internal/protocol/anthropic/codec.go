package anthropic

import (
	"encoding/json"
	"fmt"
	"strings"

	"whalegate/internal/ir"
)

// DecodeRequest parses an Anthropic Messages request into the IR.
func DecodeRequest(body []byte) (*ir.Request, error) {
	var r Request
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("anthropic: invalid request json: %w", err)
	}
	out := &ir.Request{
		Model:          r.Model,
		SourceProtocol: ir.ProtocolMessages,
		Temperature:    r.Temperature,
		TopP:           r.TopP,
		TopK:           r.TopK,
		StopSequences:  r.StopSequences,
		Stream:         r.Stream,
	}
	if r.Thinking != nil {
		switch r.Thinking.Type {
		case "enabled":
			budget := r.Thinking.BudgetTokens
			out.Reasoning = &ir.Reasoning{BudgetTokens: &budget}
		case "adaptive":
			out.Reasoning = &ir.Reasoning{Adaptive: true}
		}
	}
	if len(r.OutputConfig) > 0 {
		if out.Reasoning == nil {
			out.Reasoning = &ir.Reasoning{}
		}
		out.Reasoning.Extra = append(json.RawMessage(nil), r.OutputConfig...)
	}
	if r.MaxTokens > 0 {
		n := r.MaxTokens
		out.MaxOutputTokens = &n
	}
	if r.Metadata != nil && r.Metadata.UserID != "" {
		out.Metadata = map[string]string{"user_id": r.Metadata.UserID}
	}

	// System prompt: string or []Block. A cache breakpoint on a system block is
	// re-attached to the *first* instruction text part when re-encoding to
	// Messages, preserving the provider's caching behaviour.
	if sys := decodeTextBlocks(r.System); sys != "" {
		out.Instructions = sys
	}

	for _, m := range r.Messages {
		blocks := decodeBlocks(m.Content)
		switch m.Role {
		case "assistant":
			out.Input = append(out.Input, blocksToAssistantItems(blocks)...)
		default:
			out.Input = append(out.Input, blocksToUserItems(blocks)...)
		}
	}

	for _, t := range r.Tools {
		out.Tools = append(out.Tools, ir.Tool{
			Kind:         ir.ToolFunction,
			Name:         t.Name,
			Description:  t.Description,
			Parameters:   t.InputSchema,
			CacheControl: t.CacheControl,
		})
	}
	if r.ToolChoice != nil {
		out.ToolChoice = toolChoiceToIR(r.ToolChoice)
		// Anthropic folds "do not run tools in parallel" into tool_choice; the IR
		// keeps it as the dialect-neutral parallel_tool_calls flag.
		if r.ToolChoice.DisableParallelToolUse {
			no := false
			out.ParallelToolCalls = &no
		}
	}
	return out, nil
}

// decodeTextBlocks flattens a string-or-blocks field into plain text.
func decodeTextBlocks(raw json.RawMessage) string {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return ""
	}
	if strings.HasPrefix(t, `"`) {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	blocks := decodeBlocks(raw)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

func decodeBlocks(raw json.RawMessage) []Block {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return nil
	}
	if strings.HasPrefix(t, `"`) {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return []Block{{Type: "text", Text: s}}
		}
		return nil
	}
	var blocks []Block
	_ = json.Unmarshal(raw, &blocks)
	return blocks
}

// blocksToUserItems converts Anthropic user blocks into IR items. tool_result
// blocks become standalone function_call_output items (Responses treats them as
// their own items, not as message content).
func blocksToUserItems(blocks []Block) []ir.Item {
	var items []ir.Item
	var pending []ir.Part
	flush := func() {
		if len(pending) > 0 {
			items = append(items, ir.Item{Kind: ir.KindMessage, Role: ir.RoleUser, Content: pending})
			pending = nil
		}
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			pending = append(pending, ir.Part{
				Type: ir.PartInputText, Text: b.Text, CacheControl: b.CacheControl,
			})
		case "image":
			p := ir.Part{Type: ir.PartImage, CacheControl: b.CacheControl}
			if b.Source != nil {
				if b.Source.Type == "base64" {
					p.ImageURL = "data:" + b.Source.MediaType + ";base64," + b.Source.Data
					p.MediaType = b.Source.MediaType
				} else {
					p.ImageURL = b.Source.URL
					p.MediaType = b.Source.MediaType
				}
			}
			pending = append(pending, p)
		case "tool_result":
			flush()
			out := toolResultText(b.Content)
			items = append(items, ir.Item{
				Kind:   ir.KindFunctionCallOutput,
				CallID: b.ToolUseID,
				Output: out,
			})
		}
	}
	flush()
	return items
}

// blocksToAssistantItems converts assistant blocks into IR items: text parts
// coalesce into one message item; tool_use blocks become function_call items;
// thinking blocks become reasoning items.
func blocksToAssistantItems(blocks []Block) []ir.Item {
	var items []ir.Item
	var pending []ir.Part
	flush := func() {
		if len(pending) > 0 {
			items = append(items, ir.Item{Kind: ir.KindMessage, Role: ir.RoleAssistant, Content: pending})
			pending = nil
		}
	}
	for _, b := range blocks {
		switch b.Type {
		case "text":
			pending = append(pending, ir.Part{
				Type: ir.PartOutputText, Text: b.Text, CacheControl: b.CacheControl,
			})
		case "thinking":
			flush()
			items = append(items, ir.Item{
				Kind:             ir.KindReasoning,
				Summary:          []ir.Part{{Type: ir.PartSummaryText, Text: b.Thinking}},
				EncryptedContent: b.Signature,
			})
		case "tool_use":
			flush()
			items = append(items, ir.Item{
				Kind:      ir.KindFunctionCall,
				CallID:    b.ID,
				Name:      b.Name,
				Arguments: string(b.Input),
			})
		}
	}
	flush()
	return items
}

func toolResultText(raw json.RawMessage) string {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return ""
	}
	if strings.HasPrefix(t, `"`) {
		var s string
		_ = json.Unmarshal(raw, &s)
		return s
	}
	blocks := decodeBlocks(raw)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func toolChoiceToIR(tc *ToolChoice) *ir.ToolChoice {
	switch tc.Type {
	case "any":
		return &ir.ToolChoice{Mode: ir.ToolChoiceRequired}
	case "tool":
		return &ir.ToolChoice{Mode: ir.ToolChoiceFunction, Name: tc.Name}
	case "none":
		return &ir.ToolChoice{Mode: ir.ToolChoiceNone}
	default:
		return &ir.ToolChoice{Mode: ir.ToolChoiceAuto}
	}
}

// DecodeResponse parses a completed (non-streaming) Anthropic body.
func DecodeResponse(body []byte) ([]ir.Item, *ir.Usage, string, error) {
	var r Response
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, nil, "", fmt.Errorf("anthropic: invalid response json: %w", err)
	}
	raw, _ := json.Marshal(r.Content)
	items := blocksToAssistantItems(decodeBlocks(raw))
	usage := &ir.Usage{InputTokens: r.Usage.InputTokens, OutputTokens: r.Usage.OutputTokens, CachedTokens: r.Usage.CacheReadInputTokens}
	finish := ir.FinishStop
	switch r.StopReason {
	case "tool_use":
		finish = ir.FinishToolCalls
	case "max_tokens":
		finish = ir.FinishLength
	case "refusal":
		finish = ir.FinishContent
	}
	return items, usage, finish, nil
}
