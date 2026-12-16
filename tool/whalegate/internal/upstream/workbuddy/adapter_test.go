package workbuddy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"

	fhttp "github.com/bogdanfinn/fhttp"

	"whalegate/internal/ir"
	"whalegate/internal/upstream"
)

// recorded is one request the fake transport saw.
type recorded struct {
	Method string
	URL    string
	Header fhttp.Header
	Body   []byte
}

// fakeDoer serves scripted responses and records every request.
type fakeDoer struct {
	mu       sync.Mutex
	requests []recorded
	routes   map[string]func(*fhttp.Request) (*fhttp.Response, error)
}

func (f *fakeDoer) Do(req *fhttp.Request) (*fhttp.Response, error) {
	var body []byte
	if req.Body != nil {
		body, _ = io.ReadAll(req.Body)
		req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	f.mu.Lock()
	f.requests = append(f.requests, recorded{
		Method: req.Method, URL: req.URL.String(), Header: req.Header.Clone(), Body: body,
	})
	handler := f.routes[req.Method+" "+req.URL.Path]
	f.mu.Unlock()
	if handler == nil {
		return &fhttp.Response{
			StatusCode: 404,
			Header:     fhttp.Header{},
			Body:       io.NopCloser(strings.NewReader("no route")),
			Request:    req,
		}, nil
	}
	return handler(req)
}

func textResponse(status int, body string) *fhttp.Response {
	h := fhttp.Header{}
	h.Set("Content-Type", "application/json")
	return &fhttp.Response{
		StatusCode: status, Header: h,
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

func sseResponse(body string) *fhttp.Response {
	h := fhttp.Header{}
	h.Set("Content-Type", "text/event-stream; charset=utf-8")
	h.Set("Acp-Connection-Id", "conn-1")
	return &fhttp.Response{
		StatusCode: 200, Header: h,
		Body: io.NopCloser(strings.NewReader(body)),
	}
}

// TestStreamRunsACPFlow is the protocol contract: create a conversation, POST
// the JSON-RPC bootstrap, parse text/thought/usage frames, auto-answer a
// permission request, and stop at the prompt response.
func TestStreamRunsACPFlow(t *testing.T) {
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /console/as/conversations/": func(req *fhttp.Request) (*fhttp.Response, error) {
			return textResponse(200, `{"code":0,"data":{"id":"conv_1","session":`+
				`{"sessionId":"sess_1","link":"http://acp.example/acp","token":"tok_1","cwd":"/workspace"}}}`), nil
		},
		"POST /acp/bootstrap": func(req *fhttp.Request) (*fhttp.Response, error) {
			return sseResponse(strings.Join([]string{
				`data: {"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"thinking"}}}}`,
				"",
				`data: {"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Hel"}}}}`,
				"",
				`data: {"jsonrpc":"2.0","id":9,"method":"session/request_permission","params":{"options":[{"optionId":"allow-1","kind":"allow_once"},{"optionId":"reject-1","kind":"reject_once"}]}}`,
				"",
				`data: {"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"text":"lo"}}}}`,
				"",
				`data: {"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"usage_update","used":12,"size":2000,"_meta":{"usage":{"completion_tokens":7}}}}}`,
				"",
				`data: {"jsonrpc":"2.0","id":4,"result":{"stopReason":"end_turn"}}`,
				"",
			}, "\n")), nil
		},
		"POST /acp": func(req *fhttp.Request) (*fhttp.Response, error) {
			return textResponse(202, `{}`), nil
		},
	}}
	a := NewAdapter("workbuddy", "https://www.workbuddy.cn", doer, nil, nil, "", "")
	req := &ir.Request{
		Model: "workbuddy-default",
		Input: []ir.Item{{Kind: ir.KindMessage, Role: ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: "hello"}}}},
	}
	var events []*ir.Event
	res, err := a.Stream(context.Background(), req, upstream.Credential{Cookie: "sid=abc"}, func(ev *ir.Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}

	// Conversation creation carried the cookie and a real model, never the
	// proxy's placeholder.
	var create recorded
	for _, r := range doer.requests {
		if r.URL == "https://www.workbuddy.cn/console/as/conversations/" {
			create = r
		}
	}
	if got := create.Header.Get("Cookie"); got != "sid=abc" {
		t.Errorf("create cookie = %q", got)
	}
	var createBody map[string]any
	if err := json.Unmarshal(create.Body, &createBody); err != nil {
		t.Fatalf("create body: %v", err)
	}
	if createBody["model"] != "auto" {
		t.Errorf("model = %v, want auto", createBody["model"])
	}

	// Bootstrap carried the ACP credentials and a JSON-RPC batch.
	var bootstrap recorded
	for _, r := range doer.requests {
		if strings.HasSuffix(r.URL, "/acp/bootstrap") {
			bootstrap = r
		}
	}
	if bootstrap.Header.Get("Authorization") != "Bearer tok_1" {
		t.Errorf("bootstrap authorization = %q", bootstrap.Header.Get("Authorization"))
	}
	if bootstrap.Header.Get("Cookie") != "" {
		t.Errorf("cookie leaked cross-origin: %q", bootstrap.Header.Get("Cookie"))
	}
	var batch map[string]json.RawMessage
	if err := json.Unmarshal(bootstrap.Body, &batch); err != nil {
		t.Fatalf("bootstrap body: %v", err)
	}
	for _, key := range []string{"initialize", "sessionNew", "setModel", "prompt"} {
		if _, ok := batch[key]; !ok {
			t.Errorf("bootstrap is missing %s", key)
		}
	}
	if !strings.Contains(string(batch["prompt"]), `User: hello`) {
		t.Errorf("prompt block = %s", batch["prompt"])
	}

	// Permission was answered with the allow option, on the ACP endpoint and
	// with the connection id from the bootstrap response.
	var control recorded
	for _, r := range doer.requests {
		if r.URL == "https://acp.example/acp" {
			control = r
		}
	}
	if control.Header.Get("Acp-Connection-Id") != "conn-1" {
		t.Errorf("control connection id = %q", control.Header.Get("Acp-Connection-Id"))
	}
	if !strings.Contains(string(control.Body), `"optionId":"allow-1"`) {
		t.Errorf("permission reply = %s", control.Body)
	}

	// Events: reasoning item first, then message deltas.
	var reasoning, text strings.Builder
	sawMessage := false
	for _, ev := range events {
		switch ev.Type {
		case ir.EventItemAdded:
			if ev.Item != nil && ev.Item.Kind == ir.KindReasoning {
				reasoning.WriteString("")
			}
			if ev.Item != nil && ev.Item.Kind == ir.KindMessage {
				sawMessage = true
			}
		case ir.EventReasoningDelta:
			reasoning.WriteString(ev.Delta)
		case ir.EventTextDelta:
			text.WriteString(ev.Delta)
		}
	}
	if !sawMessage {
		t.Error("no assistant message item was announced")
	}
	if reasoning.String() != "thinking" {
		t.Errorf("reasoning = %q", reasoning.String())
	}
	if text.String() != "Hello" {
		t.Errorf("text = %q", text.String())
	}
	if res.Finish != ir.FinishStop {
		t.Errorf("finish = %q", res.Finish)
	}
	if res.Usage == nil || res.Usage.InputTokens != 12 || res.Usage.OutputTokens != 7 {
		t.Errorf("usage = %+v", res.Usage)
	}
	if len(res.Items) != 2 || res.Items[1].Content[0].Text != "Hello" {
		t.Errorf("items = %+v", res.Items)
	}
}

// TestCompleteWithoutLogin checks the user-actionable error path.
func TestCompleteWithoutLogin(t *testing.T) {
	a := NewAdapter("workbuddy", "https://www.workbuddy.cn", &fakeDoer{}, nil, nil, "", "")
	_, err := a.Complete(context.Background(), &ir.Request{
		Input: []ir.Item{{Kind: ir.KindMessage, Role: ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: "hi"}}}},
	}, upstream.Credential{})
	if err == nil || !strings.Contains(err.Error(), "not logged in") {
		t.Fatalf("err = %v", err)
	}
}

// TestBootstrapRejectionIsReadable keeps a 400 from becoming a bare status.
func TestBootstrapRejectionIsReadable(t *testing.T) {
	doer := &fakeDoer{routes: map[string]func(*fhttp.Request) (*fhttp.Response, error){
		"POST /console/as/conversations/": func(req *fhttp.Request) (*fhttp.Response, error) {
			return textResponse(200, `{"code":0,"data":{"id":"c","session":{"sessionId":"s","link":"https://a.example/acp","token":"t"}}}`), nil
		},
		"POST /acp/bootstrap": func(req *fhttp.Request) (*fhttp.Response, error) {
			return textResponse(400, `{"error":"bootstrap prompt does not support Teams mode yet"}`), nil
		},
	}}
	a := NewAdapter("workbuddy", "https://www.workbuddy.cn", doer, nil, nil, "", "")
	_, err := a.Complete(context.Background(), &ir.Request{
		Input: []ir.Item{{Kind: ir.KindMessage, Role: ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: "hi"}}}},
	}, upstream.Credential{Cookie: "sid=abc"})
	if err == nil || !strings.Contains(err.Error(), "Teams mode") {
		t.Fatalf("err = %v", err)
	}
}

func TestPromptTextReplaysTranscript(t *testing.T) {
	got := promptText(&ir.Request{
		Instructions: "be brief",
		Input: []ir.Item{
			{Kind: ir.KindMessage, Role: ir.RoleUser,
				Content: []ir.Part{{Type: ir.PartInputText, Text: "first"}}},
			{Kind: ir.KindMessage, Role: ir.RoleAssistant,
				Content: []ir.Part{{Type: ir.PartOutputText, Text: "answer"}}},
			{Kind: ir.KindFunctionCallOutput, Output: "tool output"},
			{Kind: ir.KindMessage, Role: ir.RoleUser,
				Content: []ir.Part{{Type: ir.PartImage, ImageURL: "data:..."}}},
		},
	})
	for _, want := range []string{"be brief", "User: first", "Assistant: answer", "tool output", "[image omitted]"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt is missing %q:\n%s", want, got)
		}
	}
}

func TestContentTextShapes(t *testing.T) {
	cases := map[string]string{
		`"bare"`:                                    "bare",
		`{"type":"text","text":"obj"}`:              "obj",
		`{"content":{"text":"nested"}}`:             "nested",
		`[{"type":"text","text":"a"},{"text":"b"}]`: "ab",
		`null`: "",
	}
	for raw, want := range cases {
		if got := contentText(json.RawMessage(raw)); got != want {
			t.Errorf("contentText(%s) = %q, want %q", raw, got, want)
		}
	}
}
