package chat

import (
	"encoding/json"
	"fmt"

	"whalegate/internal/ir"
)

// StreamEncoder turns IR events into Chat Completions SSE frames.
//
// Chat has no item lifecycle, so the encoder flattens it: the first message
// item emits {"role":"assistant"}, text deltas become {"content":"..."}, and
// each function_call item becomes a tool_calls delta identified by its index.
// The terminal event emits finish_reason plus usage (when include_usage was
// requested) and the caller appends "data: [DONE]".
type StreamEncoder struct {
	w     interface{ Write([]byte) (int, error) }
	id    string
	model string
	now   int64

	started  bool
	done     bool
	toolIdx  map[string]int // itemID -> tool_calls index
	nextTool int
	usage    *ir.Usage
	finish   string
}

// NewStreamEncoder builds an encoder writing to w.
func NewStreamEncoder(w interface{ Write([]byte) (int, error) }, id, model string, now int64) *StreamEncoder {
	return &StreamEncoder{w: w, id: id, model: model, now: now, toolIdx: map[string]int{}}
}

func (e *StreamEncoder) frame(payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = e.w.Write([]byte("data: " + string(b) + "\n\n"))
	return err
}

// chunk builds a one-choice chunk frame.
func (e *StreamEncoder) chunk(delta Delta, finish *string, usage bool) error {
	ck := Chunk{
		ID:      e.id,
		Object:  "chat.completion.chunk",
		Created: e.now,
		Model:   e.model,
		Choices: []ChunkChoice{{Index: 0, Delta: delta, FinishReason: finish}},
	}
	if usage && e.usage != nil {
		ck.Usage = usageFromIR(e.usage)
	}
	return e.frame(ck)
}

// Write maps one IR event onto chat frames.
func (e *StreamEncoder) Write(ev *ir.Event) error {
	// The terminal frame is emitted once. The handler closes the stream after
	// the adapter returns, and the adapter itself has usually already forwarded
	// the upstream's terminal event, so a second call must not double up
	// finish_reason / [DONE].
	if e.done {
		return nil
	}
	if !e.started {
		e.started = true
		if err := e.chunk(Delta{Role: "assistant"}, nil, false); err != nil {
			return err
		}
	}
	switch ev.Type {
	case ir.EventTextDelta:
		if ev.Delta == "" {
			return nil
		}
		delta := ev.Delta
		return e.chunk(Delta{Content: &delta}, nil, false)

	case ir.EventReasoningDelta:
		if ev.Delta == "" {
			return nil
		}
		delta := ev.Delta
		return e.chunk(Delta{ReasoningContent: &delta}, nil, false)

	case ir.EventItemAdded:
		if ev.Item != nil && ev.Item.Kind != ir.KindFunctionCall && ev.Item.Kind != ir.KindCustomToolCall {
			return nil
		}
		if ev.Item == nil {
			return nil
		}
		idx, ok := e.toolIdx[ev.ItemID]
		if !ok {
			idx = e.nextTool
			e.nextTool++
			e.toolIdx[ev.ItemID] = idx
		}
		i := idx
		return e.chunk(Delta{ToolCalls: []ToolCall{{
			Index:    &i,
			ID:       ev.Item.CallID,
			Type:     "function",
			Function: ToolCallFunction{Name: ev.Item.Name, Arguments: ""},
		}}}, nil, false)

	case ir.EventArgsDelta:
		idx, ok := e.toolIdx[ev.ItemID]
		if !ok || ev.Delta == "" {
			return nil
		}
		i := idx
		return e.chunk(Delta{ToolCalls: []ToolCall{{
			Index:    &i,
			Function: ToolCallFunction{Arguments: ev.Delta},
		}}}, nil, false)

	case ir.EventItemDone:
		if ev.Item == nil {
			return nil
		}
		// A custom tool call's input arrives whole rather than as deltas.
		if ev.Item.Kind == ir.KindCustomToolCall || ev.Item.Kind == ir.KindFunctionCall {
			idx, ok := e.toolIdx[ev.ItemID]
			if !ok && ev.Item.Kind == ir.KindFunctionCall {
				return nil
			}
			if !ok {
				idx = e.nextTool
				e.nextTool++
				e.toolIdx[ev.ItemID] = idx
				i := idx
				if err := e.chunk(Delta{ToolCalls: []ToolCall{{
					Index: &i, ID: ev.Item.CallID, Type: "function",
					Function: ToolCallFunction{Name: ev.Item.Name, Arguments: customArgsObject(ev.Item.Input)},
				}}}, nil, false); err != nil {
					return err
				}
				return nil
			}
			if ev.Item.Kind == ir.KindCustomToolCall && ev.Item.Input != "" {
				i := idx
				return e.chunk(Delta{ToolCalls: []ToolCall{{
					Index:    &i,
					Function: ToolCallFunction{Arguments: customArgsObject(ev.Item.Input)},
				}}}, nil, false)
			}
		}
		return nil

	case ir.EventCompleted, ir.EventIncomplete, ir.EventFailed:
		if ev.Usage != nil {
			e.usage = ev.Usage
		}
		finish := ev.Finish
		if finish == "" && len(e.toolIdx) > 0 {
			finish = ir.FinishToolCalls
		}
		e.finish = finishFromIR(finish)
		f := e.finish
		if err := e.chunk(Delta{}, &f, true); err != nil {
			return err
		}
		e.done = true
		_, err := e.w.Write([]byte("data: [DONE]\n\n"))
		return err
	}
	return nil
}

// Finish exposes the finish_reason already emitted.
func (e *StreamEncoder) Finish() string { return e.finish }

// WriteError reports a mid-stream failure in the chat error frame shape.
func (e *StreamEncoder) WriteError(msg string) error {
	return e.frame(map[string]any{
		"error": map[string]any{"message": msg, "type": "upstream_error"},
	})
}

// ResponseFromItems builds a non-streaming chat completion from IR items.
func ResponseFromItems(id, model string, now int64, items []ir.Item, usage *ir.Usage, finish string) *Response {
	msg := Message{Role: "assistant"}
	var texts string
	for _, it := range items {
		switch it.Kind {
		case ir.KindMessage:
			for _, p := range it.Content {
				texts += p.Text
			}
		case ir.KindReasoning:
			for _, p := range it.Summary {
				msg.ReasoningContent += p.Text
			}
		case ir.KindFunctionCall:
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID: it.CallID, Type: "function",
				Function: ToolCallFunction{Name: it.Name, Arguments: it.Arguments},
			})
		case ir.KindCustomToolCall:
			msg.ToolCalls = append(msg.ToolCalls, ToolCall{
				ID: it.CallID, Type: "function",
				Function: ToolCallFunction{Name: it.Name, Arguments: customArgsObject(it.Input)},
			})
		}
	}
	if texts == "" && len(msg.ToolCalls) > 0 {
		msg.Content = json.RawMessage("null")
	} else {
		msg.Content = mustRaw(texts)
	}
	if finish == "" {
		if len(msg.ToolCalls) > 0 {
			finish = ir.FinishToolCalls
		} else {
			finish = ir.FinishStop
		}
	}
	resp := &Response{
		ID:      id,
		Object:  "chat.completion",
		Created: now,
		Model:   model,
		Choices: []Choice{{
			Index:        0,
			Message:      msg,
			FinishReason: finishFromIR(finish),
		}},
	}
	if usage != nil {
		resp.Usage = usageFromIR(usage)
	}
	return resp
}

// usageFromIR converts IR accounting to chat accounting.
func usageFromIR(u *ir.Usage) *Usage {
	if u == nil {
		return nil
	}
	out := &Usage{
		PromptTokens:     u.InputTokens,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      u.InputTokens + u.OutputTokens,
	}
	if u.CachedTokens > 0 {
		out.PromptTokensDetails = &PromptTokensDetails{CachedTokens: u.CachedTokens}
	}
	if u.ReasoningTokens > 0 {
		out.CompletionTokensDetails = &CompletionTokensDetails{ReasoningTokens: u.ReasoningTokens}
	}
	return out
}

// finishFromIR maps IR finish vocabulary onto chat finish_reason strings.
func finishFromIR(f string) string {
	switch f {
	case ir.FinishToolCalls:
		return "tool_calls"
	case ir.FinishLength:
		return "length"
	case ir.FinishContent:
		return "content_filter"
	default:
		return "stop"
	}
}

// ErrorBody builds the standard chat error envelope.
func ErrorBody(code, msg string) []byte {
	b, err := json.Marshal(ErrorEnvelope{Error: APIError{Message: msg, Type: "error", Code: code}})
	if err != nil {
		return []byte(fmt.Sprintf(`{"error":{"message":%q,"type":"error"}}`, msg))
	}
	return b
}
