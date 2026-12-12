package anthropic

import (
	"encoding/json"
	"fmt"

	"whalegate/internal/ir"
)

// StreamEncoder turns IR events into Anthropic SSE frames.
//
// Anthropic requires a strict event order: message_start, then for each block
// content_block_start -> deltas -> content_block_stop, then message_delta and
// message_stop. The encoder opens a block lazily the first time a delta for that
// item arrives, and closes it when the item finishes or the stream ends.
type StreamEncoder struct {
	w        interface{ Write([]byte) (int, error) }
	id       string
	model    string
	started  bool
	nextIdx  int
	open     map[string]int // itemID -> anthropic block index
	openKind map[string]string
	closed   map[string]bool
	finished bool
}

// NewStreamEncoder builds an encoder writing to w.
func NewStreamEncoder(w interface{ Write([]byte) (int, error) }, id, model string) *StreamEncoder {
	return &StreamEncoder{
		w:        w,
		id:       id,
		model:    model,
		open:     map[string]int{},
		openKind: map[string]string{},
		closed:   map[string]bool{},
	}
}

func (e *StreamEncoder) frame(event string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = e.w.Write([]byte("event: " + event + "\ndata: " + string(b) + "\n\n"))
	return err
}

func (e *StreamEncoder) ensureStart() error {
	if e.started {
		return nil
	}
	e.started = true
	return e.frame("message_start", MessageStart{
		Type: "message_start",
		Message: Response{
			ID: e.id, Type: "message", Role: "assistant", Model: e.model,
			Content: []Block{}, Usage: Usage{},
		},
	})
}

// openBlock emits content_block_start for an item if not already open.
func (e *StreamEncoder) openBlock(itemID, kind string) error {
	if _, ok := e.open[itemID]; ok {
		return nil
	}
	idx := e.nextIdx
	e.nextIdx++
	e.open[itemID] = idx
	e.openKind[itemID] = kind
	cb := Block{}
	switch kind {
	case "tool_use":
		cb.Type = "tool_use"
	case "thinking":
		cb.Type = "thinking"
	default:
		cb.Type = "text"
		cb.Text = ""
	}
	return e.frame("content_block_start", ContentBlockStart{Type: "content_block_start", Index: idx, ContentBlock: cb})
}

func (e *StreamEncoder) closeBlock(itemID string) error {
	idx, ok := e.open[itemID]
	if !ok || e.closed[itemID] {
		return nil
	}
	e.closed[itemID] = true
	return e.frame("content_block_stop", ContentBlockStop{Type: "content_block_stop", Index: idx})
}

// Write maps one IR event to zero or more Anthropic frames.
func (e *StreamEncoder) Write(ev *ir.Event) error {
	if err := e.ensureStart(); err != nil {
		return err
	}
	switch ev.Type {
	case ir.EventCreated, ir.EventInProgress, ir.EventPartAdded:
		return nil

	case ir.EventItemAdded:
		if ev.Item == nil {
			return nil
		}
		switch ev.Item.Kind {
		case ir.KindFunctionCall:
			if err := e.openBlock(ev.Item.ID, "tool_use"); err != nil {
				return err
			}
			// Anthropic expects the tool name in content_block_start.
			idx := e.open[ev.Item.ID]
			return e.frame("content_block_start", ContentBlockStart{
				Type: "content_block_start", Index: idx,
				ContentBlock: Block{Type: "tool_use", ID: ev.Item.CallID, Name: ev.Item.Name, Input: json.RawMessage("{}")},
			})
		case ir.KindReasoning:
			// Open lazily on the first thinking delta. Many upstreams announce a
			// reasoning item that only carries encrypted content and no visible
			// summary; opening a block here would emit an empty <thinking> block,
			// which some clients reject.
			return nil
		default:
			return e.openBlock(ev.Item.ID, "text")
		}

	case ir.EventTextDelta:
		if err := e.openBlock(ev.ItemID, "text"); err != nil {
			return err
		}
		return e.frame("content_block_delta", ContentBlockDelta{
			Type: "content_block_delta", Index: e.open[ev.ItemID],
			Delta: Delta{Type: "text_delta", Text: ev.Delta},
		})

	case ir.EventArgsDelta:
		if err := e.openBlock(ev.ItemID, "tool_use"); err != nil {
			return err
		}
		return e.frame("content_block_delta", ContentBlockDelta{
			Type: "content_block_delta", Index: e.open[ev.ItemID],
			Delta: Delta{Type: "input_json_delta", PartialJSON: ev.Delta},
		})

	case ir.EventReasoningDelta:
		if err := e.openBlock(ev.ItemID, "thinking"); err != nil {
			return err
		}
		return e.frame("content_block_delta", ContentBlockDelta{
			Type: "content_block_delta", Index: e.open[ev.ItemID],
			Delta: Delta{Type: "thinking_delta", Thinking: ev.Delta},
		})

	case ir.EventItemDone:
		return e.closeBlock(ev.ItemID)

	case ir.EventCompleted, ir.EventIncomplete, ir.EventFailed:
		return e.finish(ev)
	}
	return nil
}

func (e *StreamEncoder) finish(ev *ir.Event) error {
	if e.finished {
		return nil
	}
	e.finished = true
	for id := range e.open {
		if err := e.closeBlock(id); err != nil {
			return err
		}
	}
	stop := mapFinish(ev.Finish)
	usage := Usage{}
	if ev.Usage != nil {
		usage = Usage{InputTokens: ev.Usage.InputTokens, OutputTokens: ev.Usage.OutputTokens, CacheReadInputTokens: ev.Usage.CachedTokens}
	}
	if err := e.frame("message_delta", MessageDelta{
		Type:  "message_delta",
		Delta: struct {
			StopReason   string `json:"stop_reason"`
			StopSequence string `json:"stop_sequence,omitempty"`
		}{StopReason: stop},
		Usage: usage,
	}); err != nil {
		return err
	}
	return e.frame("message_stop", MessageStop{Type: "message_stop"})
}

func mapFinish(finish string) string {
	switch finish {
	case ir.FinishToolCalls:
		return "tool_use"
	case ir.FinishLength:
		return "max_tokens"
	case ir.FinishContent:
		return "refusal"
	default:
		return "end_turn"
	}
}

// WriteError emits an Anthropic error frame.
func (e *StreamEncoder) WriteError(msg string) error {
	var ev ErrorEvent
	ev.Type = "error"
	ev.Error.Type = "api_error"
	ev.Error.Message = msg
	return e.frame("error", ev)
}

var _ = fmt.Sprintf
