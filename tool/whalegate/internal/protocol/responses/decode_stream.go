package responses

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"

	"whalegate/internal/ir"
)

// StreamReader turns an upstream Responses SSE body into IR events.
//
// It is deliberately tolerant: it reads "data:" payloads and trusts each
// payload's own "type" field, so it works against any upstream that emits
// Responses-shaped events even if the "event:" lines are missing, reordered or
// absent (several compatible relays omit them).
type StreamReader struct {
	sc   *bufio.Scanner
	done bool
}

// NewStreamReader wraps an SSE body.
func NewStreamReader(r io.Reader) *StreamReader {
	sc := bufio.NewScanner(r)
	// Individual events can be large (tool arguments, base64 image echoes).
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	return &StreamReader{sc: sc}
}

// Next returns the next IR event, or io.EOF at the end of the stream.
func (s *StreamReader) Next() (*ir.Event, error) {
	for s.sc.Scan() {
		line := strings.TrimRight(s.sc.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			// Skip unparsable frames rather than killing an otherwise healthy
			// stream; a relay that injects a keepalive blob must not break tools.
			continue
		}
		if ev.Type == "" {
			continue
		}
		return eventToIR(&ev), nil
	}
	if err := s.sc.Err(); err != nil {
		return nil, err
	}
	return nil, io.EOF
}

func eventToIR(ev *Event) *ir.Event {
	e := &ir.Event{Type: ir.EventType(ev.Type), ItemID: ev.ItemID, Index: ev.OutputIndex, Delta: ev.Delta, Text: ev.Text}
	if ev.Response != nil {
		e.ID = ev.Response.ID
		if ev.Response.Usage != nil {
			e.Usage = &ir.Usage{
				InputTokens:  ev.Response.Usage.InputTokens,
				OutputTokens: ev.Response.Usage.OutputTokens,
			}
			if ev.Response.Usage.InputTokensDetails != nil {
				e.Usage.CachedTokens = ev.Response.Usage.InputTokensDetails.CachedTokens
			}
			if ev.Response.Usage.OutputTokensDetails != nil {
				e.Usage.ReasoningTokens = ev.Response.Usage.OutputTokensDetails.ReasoningTokens
			}
		}
	}
	if ev.Item != nil {
		it := decodeItem(*ev.Item, mustMarshal(*ev.Item))
		e.Item = &it
	}
	if ev.Part != nil {
		parts := decodeParts(mustMarshal(ev.Part))
		if len(parts) > 0 {
			e.Part = &parts[0]
		}
	}
	if ev.Error != nil {
		e.Error = ev.Error.Message
	}
	// Normalize terminal events so adapters only switch on IR vocabulary.
	switch ir.EventType(ev.Type) {
	case ir.EventCompleted:
		e.Finish = finishFromResponse(ev.Response)
	case ir.EventIncomplete:
		e.Finish = ir.FinishLength
	case ir.EventFailed:
		if e.Error == "" {
			e.Error = "upstream reported response.failed"
		}
	}
	return e
}

func finishFromResponse(r *Response) string {
	if r == nil {
		return ir.FinishStop
	}
	for _, it := range r.Output {
		if it.Type == "function_call" || it.Type == "custom_tool_call" {
			return ir.FinishToolCalls
		}
	}
	return ir.FinishStop
}
