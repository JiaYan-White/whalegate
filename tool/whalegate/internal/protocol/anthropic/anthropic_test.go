package anthropic

import (
	"strings"
	"testing"

	"whalegate/internal/ir"
)

// decodeSSE feeds one frame per line exactly as the wire sends it.
func decodeSSE(t *testing.T, frames ...string) ([]ir.Item, *ir.Usage, string, error) {
	t.Helper()
	var body strings.Builder
	for _, f := range frames {
		body.WriteString("data: " + f + "\n\n")
	}
	return DecodeStream(strings.NewReader(body.String()), func(*ir.Event) error { return nil })
}

func TestDecodeStreamTypesThinkingAndTextParts(t *testing.T) {
	items, usage, stop, err := decodeSSE(t,
		`{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":7,"cache_read_input_tokens":3}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"weighing it"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" world"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
	)
	if err != nil {
		t.Fatalf("DecodeStream: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("got %d items, want 2: %+v", len(items), items)
	}
	reasoning := items[0]
	if reasoning.Kind != ir.KindReasoning {
		t.Fatalf("item 0 kind = %q, want reasoning", reasoning.Kind)
	}
	if len(reasoning.Summary) != 1 {
		t.Fatalf("reasoning summary parts = %d, want 1", len(reasoning.Summary))
	}
	// A thinking delta must not be typed as output text: Responses clients read
	// summary_text and output_text differently.
	if got := reasoning.Summary[0].Type; got != ir.PartSummaryText {
		t.Errorf("thinking part type = %q, want %q", got, ir.PartSummaryText)
	}
	if got := reasoning.Summary[0].Text; got != "weighing it" {
		t.Errorf("thinking text = %q", got)
	}
	if reasoning.EncryptedContent != "sig" {
		t.Errorf("signature = %q, want sig", reasoning.EncryptedContent)
	}

	msg := items[1]
	if msg.Kind != ir.KindMessage || msg.Role != ir.RoleAssistant {
		t.Fatalf("item 1 = %+v, want assistant message", msg)
	}
	if len(msg.Content) != 1 || msg.Content[0].Type != ir.PartOutputText || msg.Content[0].Text != "hello world" {
		t.Errorf("content = %+v, want coalesced output_text", msg.Content)
	}
	if stop != "end_turn" {
		t.Errorf("stop reason = %q", stop)
	}
	if usage == nil || usage.InputTokens != 7 || usage.CachedTokens != 3 || usage.OutputTokens != 5 {
		t.Errorf("usage = %+v", usage)
	}
}

func TestDecodeStreamToolUseWithEmptyArguments(t *testing.T) {
	items, _, stop, err := decodeSSE(t,
		`{"type":"message_start","message":{"id":"msg_2"}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"get_weather"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
	)
	if err != nil {
		t.Fatalf("DecodeStream: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("got %d items, want 1", len(items))
	}
	if items[0].Kind != ir.KindFunctionCall || items[0].CallID != "toolu_1" || items[0].Name != "get_weather" {
		t.Errorf("item = %+v", items[0])
	}
	if stop != "tool_use" {
		t.Errorf("stop reason = %q", stop)
	}
}

func TestDecodeStreamErrorFrame(t *testing.T) {
	_, _, _, err := decodeSSE(t,
		`{"type":"message_start","message":{"id":"msg_3"}}`,
		`{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`,
	)
	if err == nil || !strings.Contains(err.Error(), "overloaded") {
		t.Fatalf("err = %v, want overloaded error", err)
	}
	if _, ok := err.(*StreamError); !ok {
		t.Errorf("err type = %T, want *StreamError", err)
	}
}

func TestDecodeResponseStopReasons(t *testing.T) {
	cases := map[string]string{
		"end_turn":   ir.FinishStop,
		"tool_use":   ir.FinishToolCalls,
		"max_tokens": ir.FinishLength,
		"refusal":    ir.FinishContent,
	}
	for wire, want := range cases {
		body := `{"id":"msg_4","content":[{"type":"text","text":"x"}],"stop_reason":"` + wire + `","usage":{"input_tokens":1,"output_tokens":2}}`
		_, _, finish, err := DecodeResponse([]byte(body))
		if err != nil {
			t.Fatalf("%s: DecodeResponse: %v", wire, err)
		}
		if finish != want {
			t.Errorf("stop_reason %q -> %q, want %q", wire, finish, want)
		}
	}
}

func TestDecodeRequestKeepsSamplingAndThinkingFields(t *testing.T) {
	body := `{
		"model":"claude-x","max_tokens":2048,
		"top_k":40,"stop_sequences":["STOP","END"],
		"thinking":{"type":"enabled","budget_tokens":1024},
		"tool_choice":{"type":"any","disable_parallel_tool_use":true},
		"messages":[{"role":"user","content":"hi"}]
	}`
	req, err := DecodeRequest([]byte(body))
	if err != nil {
		t.Fatalf("DecodeRequest: %v", err)
	}
	if req.TopK == nil || *req.TopK != 40 {
		t.Errorf("top_k = %v", req.TopK)
	}
	if len(req.StopSequences) != 2 || req.StopSequences[0] != "STOP" {
		t.Errorf("stop_sequences = %v", req.StopSequences)
	}
	if req.Reasoning == nil || req.Reasoning.BudgetTokens == nil || *req.Reasoning.BudgetTokens != 1024 {
		t.Errorf("thinking budget = %+v", req.Reasoning)
	}
	if req.ToolChoice == nil || req.ToolChoice.Mode != ir.ToolChoiceRequired {
		t.Errorf("tool choice = %+v", req.ToolChoice)
	}
	if req.ParallelToolCalls == nil || *req.ParallelToolCalls {
		t.Errorf("parallel_tool_calls = %v, want false", req.ParallelToolCalls)
	}
}

func TestEncodeRequestRendersSamplingAndToolChoice(t *testing.T) {
	budget := 2048
	no := false
	req, err := EncodeRequest(&ir.Request{
		Model:             "claude-x",
		MaxOutputTokens:   func() *int { n := 4096; return &n }(),
		TopK:              func() *int { n := 20; return &n }(),
		StopSequences:     []string{"DONE"},
		Reasoning:         &ir.Reasoning{BudgetTokens: &budget},
		ToolChoice:        &ir.ToolChoice{Mode: ir.ToolChoiceFunction, Name: "lookup"},
		ParallelToolCalls: &no,
		Input: []ir.Item{{
			Kind: ir.KindMessage, Role: ir.RoleUser,
			Content: []ir.Part{{Type: ir.PartInputText, Text: "hi"}},
		}},
	}, "claude-x")
	if err != nil {
		t.Fatalf("EncodeRequest: %v", err)
	}
	if req.TopK == nil || *req.TopK != 20 {
		t.Errorf("top_k = %v", req.TopK)
	}
	if len(req.StopSequences) != 1 || req.StopSequences[0] != "DONE" {
		t.Errorf("stop_sequences = %v", req.StopSequences)
	}
	if req.Thinking == nil || req.Thinking.Type != "enabled" || req.Thinking.BudgetTokens != 2048 {
		t.Errorf("thinking = %+v", req.Thinking)
	}
	if req.ToolChoice == nil || req.ToolChoice.Type != "tool" || req.ToolChoice.Name != "lookup" {
		t.Errorf("tool_choice = %+v", req.ToolChoice)
	}
	if req.ToolChoice != nil && !req.ToolChoice.DisableParallelToolUse {
		t.Errorf("disable_parallel_tool_use not set")
	}
}

func TestDecodeRequestToolUseAndToolResult(t *testing.T) {
	body := `{
		"model":"claude-x","max_tokens":128,
		"system":"be brief",
		"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[
				{"type":"text","text":"checking"},
				{"type":"tool_use","id":"toolu_9","name":"lookup","input":{"q":"x"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"toolu_9","content":"found"}
			]}
		],
		"tool_choice":{"type":"tool","name":"lookup"}
	}`
	req, err := DecodeRequest([]byte(body))
	if err != nil {
		t.Fatalf("DecodeRequest: %v", err)
	}
	if req.Instructions != "be brief" {
		t.Errorf("instructions = %q", req.Instructions)
	}
	if req.MaxOutputTokens == nil || *req.MaxOutputTokens != 128 {
		t.Errorf("max output tokens = %v", req.MaxOutputTokens)
	}
	var sawCall, sawOutput bool
	for _, it := range req.Input {
		switch it.Kind {
		case ir.KindFunctionCall:
			sawCall = it.CallID == "toolu_9" && it.Name == "lookup" && it.Arguments == `{"q":"x"}`
		case ir.KindFunctionCallOutput:
			sawOutput = it.CallID == "toolu_9" && it.Output == "found"
		}
	}
	if !sawCall || !sawOutput {
		t.Errorf("tool items missing: call=%v output=%v input=%+v", sawCall, sawOutput, req.Input)
	}
	if req.ToolChoice == nil || req.ToolChoice.Mode != ir.ToolChoiceFunction || req.ToolChoice.Name != "lookup" {
		t.Errorf("tool choice = %+v", req.ToolChoice)
	}
	if req.SourceProtocol != ir.ProtocolMessages {
		t.Errorf("source protocol = %q", req.SourceProtocol)
	}
}
