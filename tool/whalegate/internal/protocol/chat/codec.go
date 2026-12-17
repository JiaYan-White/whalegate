package chat

import (
	"encoding/json"
	"fmt"

	"whalegate/internal/ir"
)

// DecodeRequest reads a client Chat Completions body into the gateway IR.
//
// Chat is a downstream-only protocol: its messages are a lossy projection of
// Responses items, so decoding builds items with the vocabulary chat can express
// (message, function_call, function_call_output) and leaves the rest absent.
func DecodeRequest(body []byte) (*ir.Request, error) {
	var req Request
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("chat: decode request: %w", err)
	}
	out := &ir.Request{Model: req.Model, SourceProtocol: ir.ProtocolChat, Tools: decodeTools(req.Tools)}

	for _, m := range req.Messages {
		switch m.Role {
		case "system", "developer":
			// System text folds into Instructions rather than a message item, so
			// re-encoding does not produce both a system message and a user
			// message carrying the same text.
			out.Instructions = appendInstruction(out.Instructions, plainText(m.Content))
		case "user":
			out.Input = append(out.Input, contentItems(ir.RoleUser, m.Content, ir.PartInputText)...)
		case "assistant":
			if txt := plainText(m.Content); txt != "" {
				out.Input = append(out.Input, ir.Item{
					Kind:    ir.KindMessage,
					Role:    ir.RoleAssistant,
					Content: []ir.Part{{Type: ir.PartOutputText, Text: txt}},
				})
			}
			for _, tc := range m.ToolCalls {
				out.Input = append(out.Input, ir.Item{
					Kind:      ir.KindFunctionCall,
					CallID:    tc.ID,
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				})
			}
		case "tool":
			out.Input = append(out.Input, ir.Item{
				Kind:   ir.KindFunctionCallOutput,
				CallID: m.ToolCallID,
				Output: plainText(m.Content),
			})
		default:
			out.Input = append(out.Input, contentItems(ir.Role(m.Role), m.Content, ir.PartInputText)...)
		}
	}

	out.Temperature = req.Temperature
	out.TopP = req.TopP
	out.Seed = req.Seed
	out.PresencePenalty = req.PresencePenalty
	out.FrequencyPenalty = req.FrequencyPenalty
	out.LogitBias = req.LogitBias
	out.Logprobs = req.Logprobs
	out.TopLogprobs = req.TopLogprobs
	out.N = req.N
	out.ToolChoice = decodeToolChoice(req.ToolChoice)
	out.ParallelToolCalls = req.ParallelToolCalls
	out.StopSequences = decodeStop(req.Stop)
	if req.MaxCompletionTok != nil {
		out.MaxOutputTokens = req.MaxCompletionTok
	} else if req.MaxTokens != nil {
		out.MaxOutputTokens = req.MaxTokens
	}
	out.Stream = req.Stream
	return out, nil
}

// decodeStop accepts chat's two legal "stop" shapes: a string or an array.
func decodeStop(raw json.RawMessage) []string {
	t := trimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return nil
	}
	var one string
	if err := json.Unmarshal(t, &one); err == nil {
		if one == "" {
			return nil
		}
		return []string{one}
	}
	var many []string
	if err := json.Unmarshal(t, &many); err != nil {
		return nil
	}
	out := many[:0]
	for _, s := range many {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// decodeToolChoice maps chat's tool_choice onto the canonical IR. The named form
// nests the name under "function", unlike Anthropic and Responses.
func decodeToolChoice(raw json.RawMessage) *ir.ToolChoice {
	t := trimSpace(raw)
	if len(t) == 0 || string(t) == "null" {
		return nil
	}
	if t[0] == '"' {
		var mode string
		if err := json.Unmarshal(t, &mode); err != nil {
			return nil
		}
		switch ir.ToolChoiceMode(mode) {
		case ir.ToolChoiceAuto, ir.ToolChoiceRequired, ir.ToolChoiceNone:
			return &ir.ToolChoice{Mode: ir.ToolChoiceMode(mode)}
		}
		return nil
	}
	var obj struct {
		Type     string `json:"type"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(t, &obj); err != nil {
		return nil
	}
	if obj.Type == "function" && obj.Function.Name != "" {
		return &ir.ToolChoice{Mode: ir.ToolChoiceFunction, Name: obj.Function.Name}
	}
	return nil
}

// EncodeToolChoice renders the canonical choice in chat's shape.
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
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}{Type: "function", Function: struct {
			Name string `json:"name"`
		}{tc.Name}})
		return b
	}
	return nil
}

// appendInstruction joins system text with the responder's existing prefix.
func appendInstruction(cur, add string) string {
	if cur == "" {
		return add
	}
	if add == "" {
		return cur
	}
	return cur + "\n\n" + add
}

// decodeTools maps chat tools onto IR tools.
func decodeTools(tools []Tool) []ir.Tool {
	out := make([]ir.Tool, 0, len(tools))
	for _, t := range tools {
		out = append(out, ir.Tool{
			Kind:        ir.ToolFunction,
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  t.Function.Parameters,
		})
	}
	return out
}

// contentItems expands one chat content payload into IR items.
//
// Chat content is three-state: a plain string, an array of parts, or null. A
// null body is a message that carries only tool calls, so it yields nothing.
func contentItems(role ir.Role, raw json.RawMessage, partType ir.PartType) []ir.Item {
	trimmed := trimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		if s == "" {
			return nil
		}
		return []ir.Item{{
			Kind:    ir.KindMessage,
			Role:    role,
			Content: []ir.Part{{Type: partType, Text: s}},
		}}
	}
	var parts []Part
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return nil
	}
	item := ir.Item{Kind: ir.KindMessage, Role: role}
	for _, p := range parts {
		switch p.Type {
		case "text", "input_text", "output_text":
			item.Content = append(item.Content, ir.Part{Type: partType, Text: p.Text})
		case "image_url", "input_image":
			var iu ImageURL
			if len(p.ImageURL) > 0 {
				if err := json.Unmarshal(p.ImageURL, &iu); err != nil {
					var direct string
					if err2 := json.Unmarshal(p.ImageURL, &direct); err2 == nil {
						iu.URL = direct
					}
				}
			}
			item.Content = append(item.Content, ir.Part{
				Type: ir.PartImage, ImageURL: iu.URL, Detail: iu.Detail,
			})
		}
	}
	if len(item.Content) == 0 {
		return nil
	}
	return []ir.Item{item}
}

// plainText flattens a chat content payload to text.
func plainText(raw json.RawMessage) string {
	trimmed := trimSpace(raw)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return s
	}
	var parts []Part
	if err := json.Unmarshal(trimmed, &parts); err != nil {
		return ""
	}
	out := ""
	for _, p := range parts {
		if p.Type == "text" || p.Type == "input_text" || p.Type == "output_text" {
			out += p.Text
		}
	}
	return out
}

func trimSpace(b []byte) []byte {
	start := 0
	for start < len(b) && (b[start] == ' ' || b[start] == '\t' || b[start] == '\n' || b[start] == '\r') {
		start++
	}
	end := len(b)
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\n' || b[end-1] == '\r') {
		end--
	}
	return b[start:end]
}

// EncodeRequest folds IR into a Chat Completions body for an upstream.
//
// Reasoning items are dropped: chat has no wire form for them. Custom
// (freeform) tools are rewritten as single-argument functions so a chat-only
// provider can still call them. Built-in upstream tools (web_search, ...) are
// skipped because they have no chat representation.
func EncodeRequest(r *ir.Request) ([]byte, error) {
	req := Request{Model: r.Model}
	messages := foldMessages(r)
	req.Messages = messages
	req.Tools = encodeTools(r.Tools)
	req.ToolChoice = EncodeToolChoice(r.ToolChoice)
	req.ParallelToolCalls = r.ParallelToolCalls
	req.Temperature = r.Temperature
	req.TopP = r.TopP
	req.Seed = r.Seed
	req.PresencePenalty = r.PresencePenalty
	req.FrequencyPenalty = r.FrequencyPenalty
	req.LogitBias = r.LogitBias
	req.Logprobs = r.Logprobs
	req.TopLogprobs = r.TopLogprobs
	req.N = r.N
	switch len(r.StopSequences) {
	case 0:
	case 1:
		req.Stop, _ = json.Marshal(r.StopSequences[0])
	default:
		req.Stop, _ = json.Marshal(r.StopSequences)
	}
	if r.MaxOutputTokens != nil {
		v := *r.MaxOutputTokens
		req.MaxTokens = &v
	}
	req.Stream = r.Stream
	if r.Stream {
		req.StreamOptions = &StreamOptions{IncludeUsage: true}
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("chat: encode request: %w", err)
	}
	return mergeClientExtras(body, r)
}

// mergeClientExtras re-applies top-level client fields the IR does not model
// (seed, logprobs, response_format, ...) when the client itself spoke chat.
// Fields this adapter writes always win, so a stale client value can never
// contradict the folded messages.
func mergeClientExtras(encoded []byte, r *ir.Request) ([]byte, error) {
	if len(r.RawBody) == 0 {
		return encoded, nil
	}
	var src map[string]json.RawMessage
	if err := json.Unmarshal(r.RawBody, &src); err != nil {
		return encoded, nil
	}
	if _, ok := src["messages"]; !ok {
		// Not a chat-shaped body (came in over /v1/responses or /v1/messages).
		return encoded, nil
	}
	var dst map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &dst); err != nil {
		return encoded, nil
	}
	for k, v := range src {
		switch k {
		case "model", "messages", "tools", "tool_choice", "parallel_tool_calls",
			"temperature", "top_p", "top_k", "stop", "max_tokens", "max_completion_tokens",
			"stream", "stream_options", "seed", "presence_penalty", "frequency_penalty",
			"logit_bias", "logprobs", "top_logprobs", "n":
			continue
		}
		if _, exists := dst[k]; exists {
			continue
		}
		dst[k] = v
	}
	return json.Marshal(dst)
}

// foldMessages projects IR items onto chat messages.
//
// Consecutive function calls collapse into ONE assistant message carrying every
// tool_call, because OpenAI-compatible upstreams reject a tool message whose
// tool_call_id is not declared by the immediately preceding assistant turn.
func foldMessages(r *ir.Request) []Message {
	msgs := make([]Message, 0, len(r.Input)+1)
	if r.Instructions != "" {
		msgs = append(msgs, Message{
			Role:    "system",
			Content: mustRaw(r.Instructions),
		})
	}

	var pending []ToolCall
	flush := func() {
		if len(pending) == 0 {
			return
		}
		msgs = append(msgs, Message{
			Role:      "assistant",
			Content:   json.RawMessage("null"),
			ToolCalls: pending,
		})
		pending = nil
	}

	for i := range r.Input {
		it := &r.Input[i]
		switch it.Kind {
		case ir.KindFunctionCall:
			pending = append(pending, ToolCall{
				ID:       it.CallID,
				Type:     "function",
				Function: ToolCallFunction{Name: it.Name, Arguments: it.Arguments},
			})
		case ir.KindCustomToolCall:
			// Freeform call: express it as a function whose single argument is
			// the raw input string wrapped in the JSON object the tool declared.
			pending = append(pending, ToolCall{
				ID:   it.CallID,
				Type: "function",
				Function: ToolCallFunction{
					Name:      it.Name,
					Arguments: customArgsObject(it.Input),
				},
			})
		case ir.KindFunctionCallOutput:
			flush()
			msgs = append(msgs, Message{
				Role:       "tool",
				Content:    mustRaw(it.Output),
				ToolCallID: it.CallID,
			})
		case ir.KindCustomToolCallOutput:
			flush()
			msgs = append(msgs, Message{
				Role:       "tool",
				Content:    mustRaw(it.Output),
				ToolCallID: it.CallID,
			})
		case ir.KindMessage:
			flush()
			if m, ok := foldMessage(it); ok {
				msgs = append(msgs, m)
			}
		case ir.KindReasoning:
			// Chat has no reasoning channel; the item is dropped.
		default:
			// Unknown / passthrough items (additional_tools, item_reference, ...)
			// have no chat form. Dropping them is unavoidable, so do it here
			// rather than emitting a message the upstream would reject.
		}
	}
	flush()
	return msgs
}

// foldMessage converts one message item to a chat message.
func foldMessage(it *ir.Item) (Message, bool) {
	role := string(it.Role)
	switch it.Role {
	case ir.RoleSystem, ir.RoleDeveloper:
		role = "system"
	case ir.RoleUser:
		role = "user"
	case ir.RoleAssistant:
		role = "assistant"
	}
	var texts []string
	var images []Part
	for _, p := range it.Content {
		switch p.Type {
		case ir.PartImage:
			images = append(images, Part{
				Type:     "image_url",
				ImageURL: mustRawImage(p.ImageURL, p.Detail),
			})
		default:
			if p.Text != "" {
				texts = append(texts, p.Text)
			}
		}
	}
	if len(images) == 0 {
		if len(texts) == 0 {
			return Message{}, false
		}
		return Message{Role: role, Content: mustRaw(joinText(texts))}, true
	}
	parts := make([]Part, 0, len(images)+len(texts))
	if len(texts) > 0 {
		parts = append(parts, Part{Type: "text", Text: joinText(texts)})
	}
	parts = append(parts, images...)
	raw, err := json.Marshal(parts)
	if err != nil {
		return Message{}, false
	}
	return Message{Role: role, Content: raw}, true
}

func joinText(parts []string) string {
	if len(parts) == 1 {
		return parts[0]
	}
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "\n"
		}
		out += p
	}
	return out
}

// mustRaw returns s as a JSON string payload.
func mustRaw(s string) json.RawMessage {
	b, err := json.Marshal(s)
	if err != nil {
		return json.RawMessage(`""`)
	}
	return b
}

// mustRawImage builds the {"url":...} object of an image part.
func mustRawImage(url, detail string) json.RawMessage {
	b, err := json.Marshal(ImageURL{URL: url, Detail: detail})
	if err != nil {
		return json.RawMessage(`{"url":""}`)
	}
	return b
}

// customArgsObject wraps a freeform tool input into a JSON argument object.
//
// The input is already raw model text, so it is JSON-encoded as a string; an
// upstream that requires an object still parses it.
func customArgsObject(input string) string {
	b, err := json.Marshal(map[string]string{"input": input})
	if err != nil {
		return `{}`
	}
	return string(b)
}

// encodeTools converts IR tools to chat tool declarations.
func encodeTools(tools []ir.Tool) []Tool {
	out := make([]Tool, 0, len(tools))
	for _, t := range tools {
		switch t.Kind {
		case ir.ToolFunction:
			out = append(out, Tool{
				Type: "function",
				Function: ToolFuncDef{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  t.Parameters,
				},
			})
		case ir.ToolCustom:
			out = append(out, Tool{
				Type: "function",
				Function: ToolFuncDef{
					Name:        t.Name,
					Description: t.Description,
					Parameters:  json.RawMessage(customToolSchema),
				},
			})
		default:
			// Built-in upstream tools have no chat declaration; skip them.
		}
	}
	return out
}

// customToolSchema is the single-string-argument schema a freeform tool is
// advertised with to a chat-only upstream.
const customToolSchema = `{"type":"object","properties":{"input":{"type":"string","description":"Raw freeform input for the tool."}},"required":["input"]}`
