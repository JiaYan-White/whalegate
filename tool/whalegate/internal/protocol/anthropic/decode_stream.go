package anthropic

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync/atomic"

	"whalegate/internal/ir"
)

// StreamError is an error reported inside a 200 SSE stream.
type StreamError struct{ Message string }

func (e *StreamError) Error() string { return e.Message }

// DecodeStream reads an Anthropic SSE body, emits IR events as they arrive and
// returns the accumulated items, usage and stop reason so the caller can build
// the terminal response object.
//
// Every open content block owns exactly one IR item from the moment its
// content_block_start arrives, so a tool_use block with empty arguments is
// still preserved.
func DecodeStream(r io.Reader, emit func(*ir.Event) error) ([]ir.Item, *ir.Usage, string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)

	var items []ir.Item
	var usage *ir.Usage
	stopReason := ""
	indexOf := map[int]int{} // anthropic block index -> items index
	itemID := map[int]string{}

	send := func(e *ir.Event) error {
		if emit == nil {
			return nil
		}
		return emit(e)
	}

	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var head struct {
			Type  string `json:"type"`
			Index int    `json:"index"`
		}
		if err := json.Unmarshal([]byte(payload), &head); err != nil {
			continue
		}
		switch head.Type {
		case "message_start":
			var ev MessageStart
			_ = json.Unmarshal([]byte(payload), &ev)
			usage = &ir.Usage{InputTokens: ev.Message.Usage.InputTokens, CachedTokens: ev.Message.Usage.CacheReadInputTokens}
			_ = send(&ir.Event{Type: ir.EventCreated, ID: ev.Message.ID})

		case "content_block_start":
			var ev ContentBlockStart
			_ = json.Unmarshal([]byte(payload), &ev)
			var item ir.Item
			switch ev.ContentBlock.Type {
			case "tool_use":
				item = ir.Item{Kind: ir.KindFunctionCall, ID: newID(), CallID: ev.ContentBlock.ID, Name: ev.ContentBlock.Name}
			case "thinking":
				item = ir.Item{Kind: ir.KindReasoning, ID: newID()}
			default:
				item = ir.Item{Kind: ir.KindMessage, Role: ir.RoleAssistant, ID: newID()}
			}
			items = append(items, item)
			idx := len(items) - 1
			indexOf[head.Index] = idx
			itemID[head.Index] = item.ID
			ic := item
			_ = send(&ir.Event{Type: ir.EventItemAdded, ItemID: item.ID, Index: idx, Item: &ic})
			if item.Kind == ir.KindMessage {
				_ = send(&ir.Event{Type: ir.EventPartAdded, ItemID: item.ID, Index: idx, Part: &ir.Part{Type: ir.PartOutputText}})
			}

		case "content_block_delta":
			var ev ContentBlockDelta
			_ = json.Unmarshal([]byte(payload), &ev)
			idx, ok := indexOf[head.Index]
			if !ok {
				continue
			}
			switch ev.Delta.Type {
			case "text_delta":
				items[idx].Content = appendText(items[idx].Content, ir.PartOutputText, ev.Delta.Text)
				_ = send(&ir.Event{Type: ir.EventTextDelta, ItemID: itemID[head.Index], Index: idx, Delta: ev.Delta.Text})
			case "input_json_delta":
				items[idx].Arguments += ev.Delta.PartialJSON
				_ = send(&ir.Event{Type: ir.EventArgsDelta, ItemID: itemID[head.Index], Index: idx, Delta: ev.Delta.PartialJSON})
			case "thinking_delta":
				items[idx].Summary = appendText(items[idx].Summary, ir.PartSummaryText, ev.Delta.Thinking)
				_ = send(&ir.Event{Type: ir.EventReasoningDelta, ItemID: itemID[head.Index], Index: idx, Delta: ev.Delta.Thinking})
			case "signature_delta":
				items[idx].EncryptedContent += ev.Delta.Signature
			}

		case "content_block_stop":
			idx, ok := indexOf[head.Index]
			if !ok {
				continue
			}
			done := items[idx]
			_ = send(&ir.Event{Type: ir.EventItemDone, ItemID: itemID[head.Index], Index: idx, Item: &done})

		case "message_delta":
			var ev MessageDelta
			_ = json.Unmarshal([]byte(payload), &ev)
			stopReason = ev.Delta.StopReason
			if usage == nil {
				usage = &ir.Usage{}
			}
			usage.OutputTokens = ev.Usage.OutputTokens

		case "error":
			var ev ErrorEvent
			_ = json.Unmarshal([]byte(payload), &ev)
			msg := ev.Error.Message
			if msg == "" {
				msg = "upstream anthropic stream error"
			}
			return items, usage, stopReason, &StreamError{Message: msg}
		}
	}
	if err := sc.Err(); err != nil {
		return items, usage, stopReason, fmt.Errorf("anthropic: read stream: %w", err)
	}
	return items, usage, stopReason, nil
}

func appendText(parts []ir.Part, typ ir.PartType, text string) []ir.Part {
	if len(parts) > 0 {
		parts[len(parts)-1].Text += text
		return parts
	}
	return append(parts, ir.Part{Type: typ, Text: text})
}

// idCounter is process-wide and shared by every concurrent stream, so it is
// atomic; a plain ++ here is a data race the race detector flags.
var idCounter atomic.Uint64

func newID() string {
	return fmt.Sprintf("msg_%d", idCounter.Add(1))
}
