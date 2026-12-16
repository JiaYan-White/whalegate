package web

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"whalegate/internal/ir"
)

// conversationLocks serializes turns per conversation id.
//
// This is the single most important correctness rule for web platforms: the
// server owns the conversation state, so two concurrent turns on one conversation
// interleave their context and corrupt each other. A paid API tolerates parallel
// calls; a web session does not. The lock is per conversation, not global, so
// separate chats still run in parallel.
type conversationLocks struct {
	mu    sync.Mutex
	locks map[string]*conversationLock
}

// conversationLock is one conversation's mutex plus a reference count.
//
// The count is what makes deletion safe: a waiter has already obtained the
// mutex from the map and is about to block on it, so the entry must outlive the
// current holder's unlock. Deleting on the first release lets a third arrival
// create a second mutex for the same key and run concurrently with the waiter.
type conversationLock struct {
	mu   sync.Mutex
	refs int
}

func newConversationLocks() *conversationLocks {
	return &conversationLocks{locks: map[string]*conversationLock{}}
}

// lock serializes one turn on key and returns the matching unlock function.
// The unlock must be called after the caller's critical section, never before.
func (c *conversationLocks) lock(key string) func() {
	c.mu.Lock()
	l, ok := c.locks[key]
	if !ok {
		l = &conversationLock{}
		c.locks[key] = l
	}
	l.refs++
	c.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		c.release(key, l)
	}
}

// release drops a conversation lock once no caller holds or awaits it, so a
// long-lived gateway does not accumulate one mutex per chat ever seen.
func (c *conversationLocks) release(key string, l *conversationLock) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l.refs--
	if l.refs == 0 {
		if cur, ok := c.locks[key]; ok && cur == l {
			delete(c.locks, key)
		}
	}
}

// streamReader reads an SSE body from a web platform into IR events.
//
// These streams are far less disciplined than OpenAI's: a frame may be a bare text
// fragment, a partial JSON object, or a full document with the delta buried three
// levels down. The reader applies the recipe's DeltaPath when the frame parses as
// JSON and falls back to treating it as raw text otherwise.
type streamReader struct {
	sc     *bufio.Scanner
	recipe Recipe

	textID     string
	opened     bool
	accumulate strings.Builder
	usage      *ir.Usage
	finish     string
	errMessage string
	terminated bool

	// queued holds events that must follow the item-open frame emitted in the
	// same call that produced the first delta.
	queued []*ir.Event
}

func newStreamReader(r io.Reader, recipe Recipe) *streamReader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	return &streamReader{sc: sc, recipe: recipe}
}

// Next returns the next IR event or io.EOF.
func (s *streamReader) Next() (*ir.Event, error) {
	if len(s.queued) > 0 {
		ev := s.queued[0]
		s.queued = s.queued[1:]
		return ev, nil
	}
	for s.sc.Scan() {
		line := strings.TrimRight(s.sc.Text(), "\r")
		if line == "" || strings.HasPrefix(line, ":") || strings.HasPrefix(line, "event:") {
			continue
		}
		payload := line
		if strings.HasPrefix(line, "data:") {
			payload = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		}
		if payload == "" {
			continue
		}
		if s.recipe.Response.DoneMarker != "" && payload == s.recipe.Response.DoneMarker {
			return s.terminal()
		}
		if s.errMessage != "" {
			return s.terminal()
		}
		if delta := s.frameDelta(payload); delta != "" {
			return s.textDelta(delta), nil
		}
	}
	if err := s.sc.Err(); err != nil {
		return nil, err
	}
	return s.terminal()
}

// frameDelta extracts the incremental text of one frame.
func (s *streamReader) frameDelta(payload string) string {
	var doc any
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		// Not JSON: several platforms stream bare text fragments.
		if s.recipe.Response.DeltaPath == "" && s.recipe.Response.TextPath == "" {
			return payload
		}
		return ""
	}
	// In-band errors: these platforms answer 200 with an error body when the
	// cookie is stale, which must surface as a failure rather than as empty text.
	if p := s.recipe.Response.ErrorPath; p != "" {
		if msg := lookupString(doc, p); msg != "" {
			s.errMessage = msg
			return ""
		}
	}
	if s.recipe.Response.UsagePath != "" && s.usage == nil {
		if u, ok := lookup(doc, s.recipe.Response.UsagePath); ok {
			s.usage = &ir.Usage{
				InputTokens:  lookupInt(u, s.recipe.Response.PromptTokensPath),
				OutputTokens: lookupInt(u, s.recipe.Response.CompletionTokensPath),
			}
		}
	}
	if p := s.recipe.Response.FinishPath; p != "" {
		if f := lookupString(doc, p); f != "" {
			s.finish = f
		}
	}
	if p := s.recipe.Response.DeltaPath; p != "" {
		if d := lookupString(doc, p); d != "" {
			return d
		}
	}
	// Fall back to the full text field. A platform that resends the whole answer
	// each frame would otherwise duplicate it, so only the unseen suffix is used.
	full := collectText(doc, s.recipe.Response.TextPath)
	if full == "" {
		return ""
	}
	seen := s.accumulate.String()
	if strings.HasPrefix(full, seen) {
		return strings.TrimPrefix(full, seen)
	}
	return full
}

// textDelta emits the message item's opening frame once, then deltas.
func (s *streamReader) textDelta(delta string) *ir.Event {
	s.accumulate.WriteString(delta)
	if !s.opened {
		s.opened = true
		s.textID = "item_0"
		// The first delta is queued so it is not lost behind the open frame.
		s.queued = append(s.queued, &ir.Event{
			Type: ir.EventTextDelta, ItemID: s.textID, Delta: delta,
		})
		return &ir.Event{
			Type: ir.EventItemAdded, ItemID: s.textID, Index: 0,
			Item: &ir.Item{Kind: ir.KindMessage, ID: s.textID, Role: ir.RoleAssistant},
		}
	}
	return &ir.Event{Type: ir.EventTextDelta, ItemID: s.textID, Delta: delta}
}

// terminal reports the stream end once.
func (s *streamReader) terminal() (*ir.Event, error) {
	if s.terminated {
		return nil, io.EOF
	}
	s.terminated = true
	if s.errMessage != "" {
		return &ir.Event{Type: ir.EventFailed, Error: s.errMessage}, nil
	}
	return &ir.Event{Type: ir.EventCompleted, Finish: s.Finish(), Usage: s.usage}, nil
}

// Finish exposes the accumulated termination reason.
func (s *streamReader) Finish() string { return finishFromWeb(s.finish) }

// Text exposes the text accumulated so far.
func (s *streamReader) Text() string { return s.accumulate.String() }

// finishFromWeb maps a platform's finish token onto IR vocabulary.
func finishFromWeb(f string) string {
	switch strings.ToLower(f) {
	case "length", "max_tokens", "truncated":
		return ir.FinishLength
	case "tool", "tool_calls", "function_call":
		return ir.FinishToolCalls
	case "content_filter", "safety", "risky":
		return ir.FinishContent
	default:
		return ir.FinishStop
	}
}

// decodeJSONResponse reads a fully materialised (non-stream) web reply.
func decodeJSONResponse(body []byte, recipe Recipe) ([]ir.Item, *ir.Usage, string, error) {
	var doc any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		return nil, nil, "", fmt.Errorf("web: parse response: %w", err)
	}
	if p := recipe.Response.ErrorPath; p != "" {
		if msg := lookupString(doc, p); msg != "" {
			return nil, nil, "", fmt.Errorf("web: upstream error: %s", msg)
		}
	}
	text := collectText(doc, recipe.Response.TextPath)
	var items []ir.Item
	if r := collectText(doc, recipe.Response.ReasoningPath); r != "" {
		items = append(items, ir.Item{
			Kind:    ir.KindReasoning,
			Summary: []ir.Part{{Type: ir.PartSummaryText, Text: r}},
		})
	}
	if text != "" {
		items = append(items, ir.Item{
			Kind: ir.KindMessage, Role: ir.RoleAssistant,
			Content: []ir.Part{{Type: ir.PartOutputText, Text: text}},
		})
	}
	var usage *ir.Usage
	if u, ok := lookup(doc, recipe.Response.UsagePath); ok {
		usage = &ir.Usage{
			InputTokens:  lookupInt(u, recipe.Response.PromptTokensPath),
			OutputTokens: lookupInt(u, recipe.Response.CompletionTokensPath),
		}
	}
	finish := finishFromWeb(lookupString(doc, recipe.Response.FinishPath))
	return items, usage, finish, nil
}
