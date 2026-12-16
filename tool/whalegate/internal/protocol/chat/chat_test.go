package chat

import (
	"encoding/json"
	"strings"
	"testing"

	"whalegate/internal/ir"
)

// TestClientChatFoldsToMessages checks that a chat-shaped client request keeps
// its system prompt, its user turn and its tool round-trip in order.
func TestClientChatFoldsToMessages(t *testing.T) {
	body := `{
	  "model":"m",
	  "messages":[
	    {"role":"system","content":"be brief"},
	    {"role":"user","content":"weather?"},
	    {"role":"assistant","content":null,"tool_calls":[
	      {"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"SH\"}"}}
	    ]},
	    {"role":"tool","tool_call_id":"call_1","content":"sunny"}
	  ],
	  "temperature":0.2
	}`
	req, err := DecodeRequest([]byte(body))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.Instructions != "be brief" {
		t.Fatalf("instructions = %q", req.Instructions)
	}
	var kinds []string
	for _, it := range req.Input {
		kinds = append(kinds, string(it.Kind))
	}
	want := "message,function_call,function_call_output"
	if got := strings.Join(kinds, ","); got != want {
		t.Fatalf("item kinds = %q, want %q", got, want)
	}
	if req.Temperature == nil || *req.Temperature != 0.2 {
		t.Fatalf("temperature not carried")
	}
}

// TestToolChoiceUsesChatShape is the cross-dialect regression: an Anthropic or
// Responses client asks for a named tool with {"type":"function","name":X}, but
// chat requires the name nested under "function". Sending the flat form makes an
// OpenAI-compatible upstream reject the request.
func TestToolChoiceUsesChatShape(t *testing.T) {
	cases := []struct {
		in   *ir.ToolChoice
		want string
	}{
		{&ir.ToolChoice{Mode: ir.ToolChoiceFunction, Name: "lookup"}, `{"type":"function","function":{"name":"lookup"}}`},
		{&ir.ToolChoice{Mode: ir.ToolChoiceRequired}, `"required"`},
		{&ir.ToolChoice{Mode: ir.ToolChoiceNone}, `"none"`},
		{&ir.ToolChoice{Mode: ir.ToolChoiceAuto}, `"auto"`},
	}
	for _, tc := range cases {
		body, err := EncodeRequest(&ir.Request{
			Model:      "m",
			ToolChoice: tc.in,
			Input: []ir.Item{{
				Kind: ir.KindMessage, Role: ir.RoleUser,
				Content: []ir.Part{{Type: ir.PartInputText, Text: "hi"}},
			}},
		})
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if string(got["tool_choice"]) != tc.want {
			t.Errorf("tool_choice = %s, want %s", got["tool_choice"], tc.want)
		}
	}
}

// TestDecodeStopAndNestedToolChoice covers chat's own two shapes: a "stop"
// string-or-array and a named tool_choice nested under "function".
func TestDecodeStopAndNestedToolChoice(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],
		"stop":["A","B"],
		"tool_choice":{"type":"function","function":{"name":"lookup"}}}`
	req, err := DecodeRequest([]byte(body))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(req.StopSequences) != 2 || req.StopSequences[1] != "B" {
		t.Fatalf("stop = %v", req.StopSequences)
	}
	if req.ToolChoice == nil || req.ToolChoice.Mode != ir.ToolChoiceFunction || req.ToolChoice.Name != "lookup" {
		t.Fatalf("tool_choice = %+v", req.ToolChoice)
	}
}

// TestEncodeStopFromIR checks the canonical stop list reaches chat as "stop".
func TestEncodeStopFromIR(t *testing.T) {
	body, err := EncodeRequest(&ir.Request{
		Model:         "m",
		StopSequences: []string{"DONE"},
		Input: []ir.Item{{
			Kind: ir.KindMessage, Role: ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: "hi"}},
		}},
	})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if string(got["stop"]) != `"DONE"` {
		t.Errorf("stop = %s", got["stop"])
	}
}

// TestEncodeRequestCollapsesToolCalls is the regression for the "tool message
// without a preceding assistant tool_calls" 400: consecutive IR function calls
// must fold into a single assistant message.
func TestEncodeRequestCollapsesToolCalls(t *testing.T) {
	req := &ir.Request{
		Model:        "m",
		Instructions: "sys",
		Input: []ir.Item{
			{Kind: ir.KindMessage, Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartInputText, Text: "go"}}},
			{Kind: ir.KindFunctionCall, CallID: "c1", Name: "a", Arguments: `{}`},
			{Kind: ir.KindFunctionCall, CallID: "c2", Name: "b", Arguments: `{}`},
			{Kind: ir.KindFunctionCallOutput, CallID: "c1", Output: "1"},
			{Kind: ir.KindFunctionCallOutput, CallID: "c2", Output: "2"},
		},
	}
	body, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var out Request
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// system, user, assistant(2 calls), tool, tool.
	if len(out.Messages) != 5 {
		t.Fatalf("messages = %d, want 5 (system,user,assistant,tool,tool)", len(out.Messages))
	}
	if out.Messages[0].Role != "system" || out.Messages[1].Role != "user" {
		t.Fatalf("roles = %q,%q", out.Messages[0].Role, out.Messages[1].Role)
	}
	if out.Messages[2].Role != "assistant" || len(out.Messages[2].ToolCalls) != 2 {
		t.Fatalf("assistant tool_calls = %d", len(out.Messages[2].ToolCalls))
	}
	if out.Messages[3].Role != "tool" || out.Messages[3].ToolCallID != "c1" {
		t.Fatalf("tool msg = %+v", out.Messages[3])
	}
}

// TestReasoningDroppedForChat guards the documented loss: chat has no reasoning
// channel, so a reasoning item must not leak into messages.
func TestReasoningDroppedForChat(t *testing.T) {
	req := &ir.Request{
		Model: "m",
		Input: []ir.Item{
			{Kind: ir.KindReasoning, Summary: []ir.Part{{Type: ir.PartSummaryText, Text: "thinking..."}}},
			{Kind: ir.KindMessage, Role: ir.RoleUser, Content: []ir.Part{{Type: ir.PartInputText, Text: "hi"}}},
		},
	}
	body, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var out Request
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Messages) != 1 {
		t.Fatalf("messages = %d, want 1", len(out.Messages))
	}
	if strings.Contains(string(body), "thinking") {
		t.Fatalf("reasoning text leaked into chat body")
	}
}

// TestCustomToolBecomesFunction checks the freeform-tool rewrite.
func TestCustomToolBecomesFunction(t *testing.T) {
	req := &ir.Request{
		Model: "m",
		Tools: []ir.Tool{{Kind: ir.ToolCustom, Name: "shell", Description: "run"}},
	}
	body, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var out Request
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(out.Tools) != 1 || out.Tools[0].Function.Name != "shell" {
		t.Fatalf("tools = %+v", out.Tools)
	}
	if !strings.Contains(string(out.Tools[0].Function.Parameters), `"input"`) {
		t.Fatalf("custom tool schema = %s", out.Tools[0].Function.Parameters)
	}
}

// TestStreamReaderSynthesizesItems checks that a bare chat delta stream becomes
// a well-formed IR item stream: output_item.added first, then deltas.
func TestStreamReaderSynthesizesItems(t *testing.T) {
	sse := strings.Join([]string{
		`data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		"",
		`data: {"id":"c1","chunk":"x","choices":[{"index":0,"delta":{"content":"Hel"},"finish_reason":null}]}`,
		"",
		`data: {"id":"c1","choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":null}]}`,
		"",
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_9","type":"function","function":{"name":"f","arguments":"{\"a\""}}]}}]}`,
		"",
		`data: {"id":"c1","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":":1}"}}]}}]}`,
		"",
		`data: {"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		"",
		`data: [DONE]`,
		"",
	}, "\n")

	sr := NewStreamReader(strings.NewReader(sse))
	var got []string
	var text string
	var args string
	for {
		ev, err := sr.Next()
		if err != nil {
			break
		}
		got = append(got, string(ev.Type))
		switch ev.Type {
		case ir.EventTextDelta:
			text += ev.Delta
		case ir.EventArgsDelta:
			args += ev.Delta
		}
	}
	if text != "Hello" {
		t.Fatalf("text = %q", text)
	}
	if args != `{"a":1}` {
		t.Fatalf("args = %q", args)
	}
	joined := strings.Join(got, ",")
	if !strings.Contains(joined, string(ir.EventItemAdded)) {
		t.Fatalf("no item.added in %q", joined)
	}
	if !strings.Contains(joined, string(ir.EventCompleted)) {
		t.Fatalf("no terminal event in %q", joined)
	}
}

// TestUsageFromIRDoublesDown checks total = prompt + completion.
func TestUsageFromIRDoublesDown(t *testing.T) {
	u := usageFromIR(&ir.Usage{InputTokens: 10, OutputTokens: 4, CachedTokens: 2})
	if u.TotalTokens != 14 {
		t.Fatalf("total = %d", u.TotalTokens)
	}
	if u.PromptTokensDetails == nil || u.PromptTokensDetails.CachedTokens != 2 {
		t.Fatalf("cached not reported")
	}
}
