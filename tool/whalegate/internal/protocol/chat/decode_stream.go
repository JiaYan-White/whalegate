package chat

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"whalegate/internal/ir"
)

// StreamReader turns an upstream Chat Completions SSE body into IR events.
//
// Chat streams carry no item lifecycle: a delta frame only says "more text for
// choice 0" or "more arguments for tool call 3". The reader therefore
// synthesizes items — one message item for reasoning, one for text, and one
// function_call item per tool_call index — and emits response.output_item.added
// the first time each appears, so downstream encoders see a well-formed item
// stream.
//
// The delta that triggers an added-frame is NOT lost: it is queued and returned
// on the following Next call. Skipping it would drop the first token of every
// message, which is invisible in a long answer but corrupts short ones.
type StreamReader struct {
	sc *bufio.Scanner

	pending []*ir.Event // events queued behind a just-emitted item.added

	textID     string
	reasonID   string
	toolIDs    map[int]string
	textSeen   bool
	reasonSeen bool
	toolSeen   map[int]bool

	nItems     int
	usage      *ir.Usage
	finished   string
	terminated bool
	errMsg     string
}

// NewStreamReader wraps a chat SSE body.
func NewStreamReader(r io.Reader) *StreamReader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	return &StreamReader{sc: sc, toolIDs: map[int]string{}, toolSeen: map[int]bool{}}
}

// Next returns the next IR event, or io.EOF when the stream is exhausted.
func (s *StreamReader) Next() (*ir.Event, error) {
	for {
		if len(s.pending) > 0 {
			ev := s.pending[0]
			s.pending = s.pending[1:]
			return ev, nil
		}
		if !s.sc.Scan() {
			if err := s.sc.Err(); err != nil {
				return nil, err
			}
			return s.terminal()
		}
		line := strings.TrimRight(s.sc.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			return s.terminal()
		}
		var ck Chunk
		if err := json.Unmarshal([]byte(payload), &ck); err != nil {
			// A relay that injects keepalive text must not break a healthy
			// stream, so unparsable frames are skipped.
			continue
		}
		if ck.Error != nil && ck.Error.Message != "" {
			s.errMsg = ck.Error.Message
			return s.terminal()
		}
		if ck.Usage != nil {
			s.usage = &ir.Usage{
				InputTokens:  ck.Usage.PromptTokens,
				OutputTokens: ck.Usage.CompletionTokens,
			}
			if ck.Usage.PromptTokensDetails != nil {
				s.usage.CachedTokens = ck.Usage.PromptTokensDetails.CachedTokens
			}
			if ck.Usage.CompletionTokensDetails != nil {
				s.usage.ReasoningTokens = ck.Usage.CompletionTokensDetails.ReasoningTokens
			}
		}
		for _, ch := range ck.Choices {
			if ch.FinishReason != nil && *ch.FinishReason != "" {
				s.finished = finishFromChat(*ch.FinishReason)
			}
			if ev, ok := s.mapChoice(&ch); ok {
				return ev, nil
			}
		}
	}
}

// terminal reports the stream end exactly once, then io.EOF forever.
func (s *StreamReader) terminal() (*ir.Event, error) {
	if s.terminated {
		return nil, io.EOF
	}
	s.terminated = true
	if s.errMsg != "" {
		return &ir.Event{Type: ir.EventFailed, Error: s.errMsg, Usage: s.usage}, nil
	}
	return &ir.Event{Type: ir.EventCompleted, Finish: s.Finish(), Usage: s.usage}, nil
}

// Finish exposes the terminal reason accumulated so far.
func (s *StreamReader) Finish() string {
	if s.finished != "" {
		return s.finished
	}
	if len(s.toolIDs) > 0 {
		return ir.FinishToolCalls
	}
	return ir.FinishStop
}

// mapChoice turns one chunk delta into at most one IR event.
func (s *StreamReader) mapChoice(ch *ChunkChoice) (*ir.Event, bool) {
	d := &ch.Delta
	if d.ReasoningContent != nil && *d.ReasoningContent != "" {
		return s.reason(d.ReasoningContent), true
	}
	if d.Reasoning != nil && *d.Reasoning != "" {
		return s.reason(d.Reasoning), true
	}
	if d.Content != nil && *d.Content != "" {
		return s.text(d.Content), true
	}
	for i := range d.ToolCalls {
		tc := &d.ToolCalls[i]
		key := 0
		if tc.Index != nil {
			key = *tc.Index
		}
		if ev, ok := s.toolDelta(key, tc); ok {
			return ev, true
		}
	}
	return nil, false
}

// reason emits the reasoning item's added event on first sight, then deltas.
func (s *StreamReader) reason(delta *string) *ir.Event {
	if !s.reasonSeen {
		s.reasonSeen = true
		s.reasonID = fmt.Sprintf("item_%d", s.nItems)
		s.nItems++
		s.pending = append(s.pending, &ir.Event{
			Type: ir.EventReasoningDelta, ItemID: s.reasonID, Delta: *delta,
		})
		return &ir.Event{
			Type: ir.EventItemAdded, ItemID: s.reasonID, Index: s.nItems - 1,
			Item: &ir.Item{Kind: ir.KindReasoning, ID: s.reasonID},
		}
	}
	return &ir.Event{Type: ir.EventReasoningDelta, ItemID: s.reasonID, Delta: *delta}
}

// text emits the message item's added event on first sight, then deltas.
func (s *StreamReader) text(delta *string) *ir.Event {
	if !s.textSeen {
		s.textSeen = true
		s.textID = fmt.Sprintf("item_%d", s.nItems)
		s.nItems++
		s.pending = append(s.pending, &ir.Event{
			Type: ir.EventTextDelta, ItemID: s.textID, Delta: *delta,
		})
		return &ir.Event{
			Type: ir.EventItemAdded, ItemID: s.textID, Index: s.nItems - 1,
			Item: &ir.Item{Kind: ir.KindMessage, ID: s.textID, Role: ir.RoleAssistant},
		}
	}
	return &ir.Event{Type: ir.EventTextDelta, ItemID: s.textID, Delta: *delta}
}

// toolDelta emits a function_call item's added event, then its argument deltas.
//
// The bool reports whether an event is due: a tool_calls chunk that only
// repeats the call id and name (no argument text) has nothing to forward.
func (s *StreamReader) toolDelta(key int, tc *ToolCall) (*ir.Event, bool) {
	id, seen := s.toolIDs[key]
	if !seen {
		// Prefer the upstream call id so tool outputs can be matched back.
		id = tc.ID
		if id == "" {
			id = fmt.Sprintf("item_%d", s.nItems)
		}
		s.toolIDs[key] = id
		s.nItems++
	}
	if !s.toolSeen[key] {
		s.toolSeen[key] = true
		if tc.Function.Arguments != "" {
			s.pending = append(s.pending, &ir.Event{
				Type: ir.EventArgsDelta, ItemID: id, Delta: tc.Function.Arguments,
			})
		}
		return &ir.Event{
			Type: ir.EventItemAdded, ItemID: id, Index: s.nItems - 1,
			Item: &ir.Item{
				Kind: ir.KindFunctionCall, ID: id,
				CallID: tc.ID, Name: tc.Function.Name,
			},
		}, true
	}
	if tc.Function.Arguments == "" {
		return nil, false
	}
	return &ir.Event{Type: ir.EventArgsDelta, ItemID: id, Delta: tc.Function.Arguments}, true
}

// finishFromChat maps a chat finish_reason onto IR vocabulary.
func finishFromChat(r string) string {
	switch r {
	case "length":
		return ir.FinishLength
	case "tool_calls", "function_call":
		return ir.FinishToolCalls
	case "content_filter":
		return ir.FinishContent
	default:
		return ir.FinishStop
	}
}

// DecodeResponse reads a non-streaming chat completion into IR items.
//
// A chat response is fully materialized, so the items are returned in one go
// rather than streamed.
func DecodeResponse(body []byte) ([]ir.Item, *ir.Usage, string, error) {
	var resp Response
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, nil, "", fmt.Errorf("chat: decode response: %w", err)
	}
	if len(resp.Choices) == 0 {
		return nil, nil, "", fmt.Errorf("chat: response has no choices")
	}
	var items []ir.Item
	var usage *ir.Usage
	if resp.Usage != nil {
		usage = &ir.Usage{
			InputTokens:  resp.Usage.PromptTokens,
			OutputTokens: resp.Usage.CompletionTokens,
		}
		if resp.Usage.PromptTokensDetails != nil {
			usage.CachedTokens = resp.Usage.PromptTokensDetails.CachedTokens
		}
		if resp.Usage.CompletionTokensDetails != nil {
			usage.ReasoningTokens = resp.Usage.CompletionTokensDetails.ReasoningTokens
		}
	}
	finish := ir.FinishStop
	for _, ch := range resp.Choices {
		if ch.Index != 0 {
			continue
		}
		finish = finishFromChat(ch.FinishReason)
		if ch.Message.ReasoningContent != "" {
			items = append(items, ir.Item{
				Kind:    ir.KindReasoning,
				Summary: []ir.Part{{Type: ir.PartSummaryText, Text: ch.Message.ReasoningContent}},
			})
		}
		if txt := plainText(ch.Message.Content); txt != "" {
			items = append(items, ir.Item{
				Kind:    ir.KindMessage,
				Role:    ir.RoleAssistant,
				Content: []ir.Part{{Type: ir.PartOutputText, Text: txt}},
			})
		}
		for _, tc := range ch.Message.ToolCalls {
			items = append(items, ir.Item{
				Kind:      ir.KindFunctionCall,
				CallID:    tc.ID,
				Name:      tc.Function.Name,
				Arguments: tc.Function.Arguments,
			})
		}
	}
	return items, usage, finish, nil
}
