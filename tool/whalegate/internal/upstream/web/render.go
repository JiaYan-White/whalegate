package web

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"whalegate/internal/ir"
)

// Placeholders are substituted as complete JSON VALUES, never as text to be
// embedded inside a string literal.
//
// That single rule is why recipe bodies are safe to write by hand: a prompt
// containing quotes, newlines or backslashes cannot break the skeleton, because it
// is marshalled as a JSON string rather than pasted in. A recipe therefore writes
//
//	{"bot_id":{{bot_id}},"content":{"text":{{text}}}}
//
// with no quotes around the holes. Consecutive system text is available as
// {{system}} and a globally unique conversation id as {{conversation}}, both
// optional: an unnamed placeholder that the request cannot fill renders as null
// only when the recipe marks it `{{name?}}`, and errors otherwise, so a typo is
// caught at the first request instead of silently sending an empty string.
func renderBody(recipe string, req *ir.Request, conversationID string) ([]byte, error) {
	values := map[string]string{
		"model":        jsonValue(req.Model),
		"text":         jsonValue(lastUserText(req)),
		"system":       jsonValue(req.Instructions),
		"conversation": jsonValue(conversationID),
		"bot_id":       jsonValue(metaValue(req, "bot_id")),
	}
	out, err := substitute(recipe, values)
	if err != nil {
		return nil, err
	}
	if !json.Valid([]byte(out)) {
		return nil, fmt.Errorf("web: recipe body is not valid JSON after substitution")
	}
	return []byte(out), nil
}

// substitute replaces every {{placeholder}} in the template.
//
// A trailing '?' marks the placeholder optional: when the request has no value for
// it, JSON null is emitted instead of failing. Everything else is required, because
// a required placeholder left blank means the recipe and the request disagree.
func substitute(template string, values map[string]string) (string, error) {
	var b strings.Builder
	rest := template
	for {
		start := strings.Index(rest, "{{")
		if start < 0 {
			b.WriteString(rest)
			return b.String(), nil
		}
		b.WriteString(rest[:start])
		rest = rest[start+2:]
		end := strings.Index(rest, "}}")
		if end < 0 {
			return "", fmt.Errorf("web: unterminated placeholder in recipe body")
		}
		name := strings.TrimSpace(rest[:end])
		rest = rest[end+2:]

		optional := strings.HasSuffix(name, "?")
		name = strings.TrimSuffix(name, "?")
		val, ok := values[name]
		if !ok {
			return "", fmt.Errorf("web: recipe body uses unknown placeholder {{%s}}", name)
		}
		if optional && val == "null" {
			b.WriteString("null")
			continue
		}
		if val == "null" {
			return "", fmt.Errorf("web: recipe body needs {{%s}} but the request has no value for it", name)
		}
		b.WriteString(val)
	}
}

// jsonValue marshals a string as a complete JSON value.
//
// An empty string becomes JSON null rather than "", because these platforms
// distinguish "no system prompt" from "an empty system prompt" and the empty string
// is frequently a validation error.
func jsonValue(s string) string {
	if s == "" {
		return "null"
	}
	b, err := json.Marshal(s)
	if err != nil {
		return "null"
	}
	return string(b)
}

// metaValue reads one metadata field, returning "" when absent.
func metaValue(req *ir.Request, key string) string {
	if req.Metadata == nil {
		return ""
	}
	return req.Metadata[key]
}

// lastUserText flattens the most recent user message.
//
// A web chat backend has no notion of a multi-turn item list: it takes the latest
// user utterance plus its own server-side history. Sending every prior turn again
// would duplicate the conversation.
func lastUserText(req *ir.Request) string {
	for i := len(req.Input) - 1; i >= 0; i-- {
		it := &req.Input[i]
		if it.Kind != ir.KindMessage || it.Role != ir.RoleUser {
			continue
		}
		var b strings.Builder
		for _, p := range it.Content {
			if p.Text != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(p.Text)
			}
		}
		if b.Len() > 0 {
			return b.String()
		}
	}
	return ""
}

// lookup resolves a dot-separated path inside decoded JSON.
//
// Numeric segments index arrays. A missing path returns (nil, false) rather than an
// error: recipes are best-effort maps, and one absent optional field must not fail
// an otherwise good reply.
func lookup(v any, path string) (any, bool) {
	if path == "" {
		return nil, false
	}
	cur := v
	for _, seg := range strings.Split(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return nil, false
			}
			cur = node[idx]
		default:
			return nil, false
		}
	}
	return cur, true
}

// lookupString reads a string at a path.
func lookupString(v any, path string) string {
	x, ok := lookup(v, path)
	if !ok {
		return ""
	}
	switch s := x.(type) {
	case string:
		return s
	case json.Number:
		return s.String()
	case float64:
		return strconv.FormatFloat(s, 'f', -1, 64)
	}
	return ""
}

// lookupInt reads an integer at a path.
func lookupInt(v any, path string) int {
	x, ok := lookup(v, path)
	if !ok {
		return 0
	}
	switch n := x.(type) {
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case string:
		i, _ := strconv.Atoi(n)
		return i
	}
	return 0
}

// collectText extracts text at a path, gathering "text"-like fields when the value
// is an array of parts.
//
// Platforms wrap assistant text differently: a bare string, {"text":".."},
// [{"type":"text","text":".."}], or a nested content envelope. Rather than making
// the recipe author guess, walk whatever is there and gather textual leaves.
func collectText(v any, path string) string {
	x, ok := lookup(v, path)
	if !ok {
		return ""
	}
	var b strings.Builder
	walkText(x, &b)
	return b.String()
}

// walkText recursively gathers textual leaves.
func walkText(v any, b *strings.Builder) {
	switch node := v.(type) {
	case string:
		b.WriteString(node)
	case []any:
		for _, item := range node {
			walkText(item, b)
		}
	case map[string]any:
		// Prefer explicit text fields so type/role metadata is never emitted as
		// content.
		for _, key := range []string{"text", "content", "delta", "answer", "message"} {
			if inner, ok := node[key]; ok {
				walkText(inner, b)
			}
		}
	}
}
