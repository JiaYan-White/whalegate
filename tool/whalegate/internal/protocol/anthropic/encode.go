package anthropic

import (
	"encoding/json"

	"whalegate/internal/ir"
)

// EncodeRequest converts the IR into an Anthropic Messages request.
//
// The Responses-shaped IR folds tool results and tool calls into their own
// items; Anthropic instead nests them inside user / assistant messages, so the
// conversion buffers consecutive items of the same role into one message.
func EncodeRequest(r *ir.Request, model string) (*Request, error) {
	out := &Request{
		Model:         model,
		Temperature:   r.Temperature,
		TopP:          r.TopP,
		TopK:          r.TopK,
		StopSequences: r.StopSequences,
		Stream:        r.Stream,
	}
	if r.Reasoning != nil {
		switch {
		case r.Reasoning.Adaptive:
			out.Thinking = &Thinking{Type: "adaptive"}
		case r.Reasoning.BudgetTokens != nil && *r.Reasoning.BudgetTokens > 0:
			out.Thinking = &Thinking{Type: "enabled", BudgetTokens: *r.Reasoning.BudgetTokens}
		}
		out.OutputConfig = r.Reasoning.Extra
	}
	out.ToolChoice = encodeToolChoice(r.ToolChoice, r.ParallelToolCalls)
	if r.MaxOutputTokens != nil {
		out.MaxTokens = *r.MaxOutputTokens
	} else {
		out.MaxTokens = 8192
	}
	if r.Instructions != "" {
		// System cache breakpoints are carried on the first instruction part
		// when the IR came from a Messages client with a block-form system.
		var cache json.RawMessage
		for _, it := range r.Input {
			for _, p := range it.Content {
				if len(p.CacheControl) > 0 {
					cache = p.CacheControl
					break
				}
			}
			if len(cache) > 0 {
				break
			}
		}
		if len(cache) > 0 {
			blocks := []Block{{Type: "text", Text: r.Instructions, CacheControl: cache}}
			out.System, _ = json.Marshal(blocks)
		} else {
			b, _ := json.Marshal(r.Instructions)
			out.System = b
		}
	}
	if r.Metadata != nil && r.Metadata["user_id"] != "" {
		out.Metadata = &Metadata{UserID: r.Metadata["user_id"]}
	}

	for _, t := range r.Tools {
		out.Tools = append(out.Tools, Tool{
			Name:         t.Name,
			Description:  t.Description,
			InputSchema:  t.Parameters,
			CacheControl: t.CacheControl,
		})
	}

	msgs := buildMessages(r.Input)
	out.Messages = msgs
	return out, nil
}

// encodeToolChoice renders the canonical choice in Anthropic's vocabulary.
//
// Parallel suppression is carried inside tool_choice, so requesting it without
// any choice means "auto with parallel disabled" rather than being dropped.
func encodeToolChoice(tc *ir.ToolChoice, parallel *bool) *ToolChoice {
	var out *ToolChoice
	if tc != nil {
		switch tc.Mode {
		case ir.ToolChoiceAuto:
			out = &ToolChoice{Type: "auto"}
		case ir.ToolChoiceRequired:
			out = &ToolChoice{Type: "any"}
		case ir.ToolChoiceNone:
			out = &ToolChoice{Type: "none"}
		case ir.ToolChoiceFunction:
			if tc.Name != "" {
				out = &ToolChoice{Type: "tool", Name: tc.Name}
			}
		}
	}
	if parallel != nil && !*parallel {
		if out == nil {
			out = &ToolChoice{Type: "auto"}
		}
		out.DisableParallelToolUse = true
	}
	return out
}

// buildMessages groups IR items into Anthropic messages.
func buildMessages(items []ir.Item) []Message {
	var msgs []Message
	var cur *Message
	var curBlocks []Block

	flush := func() {
		if cur != nil {
			cur.Content, _ = json.Marshal(curBlocks)
			msgs = append(msgs, *cur)
			cur = nil
			curBlocks = nil
		}
	}
	ensure := func(role string) {
		if cur == nil || cur.Role != role {
			flush()
			cur = &Message{Role: role}
		}
	}

	for _, it := range items {
		switch it.Kind {
		case ir.KindMessage:
			role := "user"
			if it.Role == ir.RoleAssistant {
				role = "assistant"
			}
			ensure(role)
			for _, p := range it.Content {
				switch p.Type {
				case ir.PartImage:
					curBlocks = append(curBlocks, Block{Type: "image", Source: imageSource(p), CacheControl: p.CacheControl})
				default:
					curBlocks = append(curBlocks, Block{Type: "text", Text: p.Text, CacheControl: p.CacheControl})
				}
			}
		case ir.KindReasoning:
			ensure("assistant")
			var text string
			for _, p := range it.Summary {
				text += p.Text
			}
			curBlocks = append(curBlocks, Block{
				Type: "thinking", Thinking: text, Signature: it.EncryptedContent,
			})
		case ir.KindFunctionCall:
			ensure("assistant")
			curBlocks = append(curBlocks, Block{Type: "tool_use", ID: it.CallID, Name: it.Name, Input: rawOrEmpty(it.Arguments)})
		case ir.KindCustomToolCall:
			// A custom tool call is exposed upstream as a function call whose
			// single argument is the freeform input.
			ensure("assistant")
			input, _ := json.Marshal(map[string]string{"input": it.Input})
			curBlocks = append(curBlocks, Block{Type: "tool_use", ID: it.CallID, Name: it.Name, Input: input})
		case ir.KindFunctionCallOutput, ir.KindCustomToolCallOutput:
			ensure("user")
			cb, _ := json.Marshal(it.Output)
			curBlocks = append(curBlocks, Block{Type: "tool_result", ToolUseID: it.CallID, Content: cb})
		}
	}
	flush()
	return msgs
}

func imageSource(p ir.Part) *ImageSource {
	s := &ImageSource{MediaType: p.MediaType}
	if len(p.ImageURL) > 5 && p.ImageURL[:5] == "data:" {
		// data:<media>;base64,<payload>
		s.Type = "base64"
		rest := p.ImageURL[5:]
		for i := 0; i < len(rest); i++ {
			if rest[i] == ';' {
				s.MediaType = rest[:i]
				if j := indexByte(rest, ','); j >= 0 {
					s.Data = rest[j+1:]
				}
				break
			}
		}
	} else {
		s.Type = "url"
		s.URL = p.ImageURL
	}
	return s
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func rawOrEmpty(s string) json.RawMessage {
	if s == "" {
		return json.RawMessage("{}")
	}
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	b, _ := json.Marshal(s)
	return b
}

// ResponseFromItems assembles a completed non-streaming message.
func ResponseFromItems(id string, items []ir.Item, usage *ir.Usage, stopReason string) *Response {
	resp := &Response{
		ID:         id,
		Type:       "message",
		Role:       "assistant",
		StopReason: stopReason,
	}
	for _, it := range items {
		switch it.Kind {
		case ir.KindMessage:
			for _, p := range it.Content {
				resp.Content = append(resp.Content, Block{
					Type: "text", Text: p.Text, CacheControl: p.CacheControl,
				})
			}
		case ir.KindReasoning:
			var text string
			for _, p := range it.Summary {
				text += p.Text
			}
			resp.Content = append(resp.Content, Block{Type: "thinking", Thinking: text, Signature: it.EncryptedContent})
		case ir.KindFunctionCall, ir.KindCustomToolCall:
			args := it.Arguments
			if it.Kind == ir.KindCustomToolCall {
				b, _ := json.Marshal(map[string]string{"input": it.Input})
				args = string(b)
			}
			resp.Content = append(resp.Content, Block{Type: "tool_use", ID: it.CallID, Name: it.Name, Input: rawOrEmpty(args)})
		}
	}
	if usage != nil {
		resp.Usage = Usage{InputTokens: usage.InputTokens, OutputTokens: usage.OutputTokens, CacheReadInputTokens: usage.CachedTokens}
	}
	return resp
}
