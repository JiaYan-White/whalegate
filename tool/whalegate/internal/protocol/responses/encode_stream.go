package responses

import (
	"encoding/json"
	"fmt"

	"whalegate/internal/ir"
)

// StreamEncoder turns IR events into Responses SSE frames.
//
// The Responses stream is item-centric: an item is announced with
// output_item.added, grows through output_text.delta / content_part.delta or
// function_call_arguments.delta, and is sealed with content_part.done +
// output_item.done before response.completed carries the full response object.
type StreamEncoder struct {
	w        Writer
	id       string
	model    string
	seq      int
	started  bool
	finished bool
	items    []ir.Item          // accumulated for the terminal object
	indexOf  map[string]int     // itemID -> output index
	opened   map[string]bool    // itemID -> added emitted
}

// Writer is the minimal sink an encoder needs.
type Writer interface {
	Write([]byte) (int, error)
}

// NewStreamEncoder builds an encoder.
func NewStreamEncoder(w Writer, id, model string) *StreamEncoder {
	return &StreamEncoder{
		w:       w,
		id:      id,
		model:   model,
		indexOf: map[string]int{},
		opened:  map[string]bool{},
	}
}

func (e *StreamEncoder) frame(event string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("responses: marshal %s: %w", event, err)
	}
	e.seq++
	buf := make([]byte, 0, len(b)+len(event)+24)
	buf = append(buf, "event: "...)
	buf = append(buf, event...)
	buf = append(buf, '\n')
	buf = append(buf, "data: "...)
	buf = append(buf, b...)
	buf = append(buf, '\n', '\n')
	_, err = e.w.Write(buf)
	return err
}

func (e *StreamEncoder) emptyResponse(status string) *Response {
	return &Response{ID: e.id, Object: "response", Status: status, Model: e.model, Output: []Item{}}
}

func (e *StreamEncoder) start() error {
	if e.started {
		return nil
	}
	e.started = true
	return e.frame(EvCreated, Event{Type: EvCreated, Response: e.emptyResponse("in_progress")})
}

// ensureItem records an item and emits output_item.added once.
func (e *StreamEncoder) ensureItem(item *ir.Item) error {
	if item.ID == "" {
		item.ID = fmt.Sprintf("item_%d", len(e.items))
	}
	if _, ok := e.indexOf[item.ID]; ok {
		return nil
	}
	idx := len(e.items)
	e.indexOf[item.ID] = idx
	e.items = append(e.items, ir.Item{Kind: item.Kind, ID: item.ID, Role: item.Role, CallID: item.CallID, Name: item.Name})
	if e.opened[item.ID] {
		return nil
	}
	e.opened[item.ID] = true
	ic := encodeItem(item)
	ic.Status = "in_progress"
	if err := e.frame(EvOutputItemAdded, Event{Type: EvOutputItemAdded, OutputIndex: idx, Item: &ic}); err != nil {
		return err
	}
	// Message items open a text content part; reasoning opens a summary part.
	if item.Kind == ir.KindMessage {
		return e.frame(EvContentPartAdded, Event{
			Type: EvContentPartAdded, ItemID: item.ID, OutputIndex: idx, ContentIndex: 0,
			Part: &Part{Type: "output_text", Text: ""},
		})
	}
	return nil
}

// Write maps one IR event onto Responses frames.
func (e *StreamEncoder) Write(ev *ir.Event) error {
	if err := e.start(); err != nil {
		return err
	}
	switch ev.Type {
	case ir.EventCreated, ir.EventInProgress, ir.EventPartAdded:
		return nil

	case ir.EventItemAdded:
		if ev.Item != nil {
			return e.ensureItem(ev.Item)
		}
		return nil

	case ir.EventTextDelta:
		idx := e.indexOf[ev.ItemID]
		e.growText(idx, ev.Delta)
		return e.frame(EvOutputTextDelta, Event{Type: EvOutputTextDelta, ItemID: ev.ItemID, OutputIndex: idx, ContentIndex: 0, Delta: ev.Delta})

	case ir.EventReasoningDelta:
		idx := e.indexOf[ev.ItemID]
		e.growSummary(idx, ev.Delta)
		return e.frame(EvReasonSummaryDelta, Event{Type: EvReasonSummaryDelta, ItemID: ev.ItemID, OutputIndex: idx, SummaryIndex: 0, Delta: ev.Delta})

	case ir.EventArgsDelta:
		idx := e.indexOf[ev.ItemID]
		if idx < len(e.items) {
			e.items[idx].Arguments += ev.Delta
		}
		return e.frame(EvFuncArgsDelta, Event{Type: EvFuncArgsDelta, ItemID: ev.ItemID, OutputIndex: idx, Delta: ev.Delta})

	case ir.EventItemDone:
		return e.sealItem(ev)

	case ir.EventCompleted, ir.EventIncomplete, ir.EventFailed:
		return e.finish(ev)
	}
	return nil
}

func (e *StreamEncoder) growText(idx int, delta string) {
	if idx < len(e.items) {
		it := &e.items[idx]
		if len(it.Content) == 0 {
			it.Content = []ir.Part{{Type: ir.PartOutputText}}
		}
		it.Content[len(it.Content)-1].Text += delta
	}
}

func (e *StreamEncoder) growSummary(idx int, delta string) {
	if idx < len(e.items) {
		it := &e.items[idx]
		if len(it.Summary) == 0 {
			it.Summary = []ir.Part{{Type: ir.PartSummaryText}}
		}
		it.Summary[len(it.Summary)-1].Text += delta
	}
}

// sealItem closes the part and the item.
func (e *StreamEncoder) sealItem(ev *ir.Event) error {
	idx := e.indexOf[ev.ItemID]
	if idx < len(e.items) && ev.Item != nil {
		// Trust the item passed by the decoder for the final shape (arguments,
		// output text, etc.).
		merged := *ev.Item
		merged.ID = ev.ItemID
		e.items[idx] = merged
	}
	if idx >= len(e.items) {
		return nil
	}
	it := e.items[idx]
	switch it.Kind {
	case ir.KindMessage:
		var text string
		for _, p := range it.Content {
			text += p.Text
		}
		if err := e.frame(EvOutputTextDone, Event{Type: EvOutputTextDone, ItemID: it.ID, OutputIndex: idx, ContentIndex: 0, Text: text}); err != nil {
			return err
		}
		if err := e.frame(EvContentPartDone, Event{Type: EvContentPartDone, ItemID: it.ID, OutputIndex: idx, ContentIndex: 0, Part: &Part{Type: "output_text", Text: text}}); err != nil {
			return err
		}
	case ir.KindFunctionCall, ir.KindCustomToolCall:
		if err := e.frame(EvFuncArgsDone, Event{Type: EvFuncArgsDone, ItemID: it.ID, OutputIndex: idx, Arguments: it.Arguments}); err != nil {
			return err
		}
	case ir.KindReasoning:
		var text string
		for _, p := range it.Summary {
			text += p.Text
		}
		if err := e.frame(EvReasonSummaryDone, Event{Type: EvReasonSummaryDone, ItemID: it.ID, OutputIndex: idx, SummaryIndex: 0, Text: text}); err != nil {
			return err
		}
	}
	final := encodeItem(&it)
	final.Status = "completed"
	return e.frame(EvOutputItemDone, Event{Type: EvOutputItemDone, ItemID: it.ID, OutputIndex: idx, Item: &final})
}

func (e *StreamEncoder) finish(ev *ir.Event) error {
	if e.finished {
		return nil
	}
	e.finished = true
	// Any item the decoder never sealed (e.g. an empty message) still needs an
	// output_item.done, otherwise strict clients drop it.
	for i := range e.items {
		it := e.items[i]
		if !e.opened[it.ID] {
			continue
		}
		_ = e.sealItem(&ir.Event{Type: ir.EventItemDone, ItemID: it.ID, Index: i})
	}
	resp := e.emptyResponse("completed")
	resp.Output = make([]Item, 0, len(e.items))
	for i := range e.items {
		enc := encodeItem(&e.items[i])
		enc.Status = "completed"
		resp.Output = append(resp.Output, enc)
	}
	if ev.Usage != nil {
		resp.Usage = &Usage{
			InputTokens:  ev.Usage.InputTokens,
			OutputTokens: ev.Usage.OutputTokens,
			TotalTokens:  ev.Usage.InputTokens + ev.Usage.OutputTokens,
		}
		if ev.Usage.CachedTokens > 0 {
			resp.Usage.InputTokensDetails = &InputTokenDetails{CachedTokens: ev.Usage.CachedTokens}
		}
		if ev.Usage.ReasoningTokens > 0 {
			resp.Usage.OutputTokensDetails = &OutputTokenDetails{ReasoningTokens: ev.Usage.ReasoningTokens}
		}
	}
	evType := EvCompleted
	if ev.Type == ir.EventIncomplete {
		evType = EvIncomplete
	}
	return e.frame(evType, Event{Type: evType, Response: resp})
}

// WriteError emits an error frame.
func (e *StreamEncoder) WriteError(msg string) error {
	_ = e.start()
	return e.frame(EvError, Event{Type: EvError, Error: &APIError{Message: msg}})
}
