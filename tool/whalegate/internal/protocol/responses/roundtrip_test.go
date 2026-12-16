package responses

import (
	"encoding/json"
	"testing"

	"whalegate/internal/ir"
)

// Codex sends tool declarations as an "additional_tools" pseudo-item nested in
// the input array, and the payload includes `namespace` tools whose own `tools`
// arrays hold custom/function tools. None of that is modelled by the Item
// struct, so the only correct behaviour is a byte-exact round-trip. Losing the
// payload (which happened when passthrough re-marshalled the typed struct) makes
// the upstream reject the request with "Missing required parameter: 'input[0].tools'".
func TestAdditionalToolsItemRoundTripsVerbatim(t *testing.T) {
	const body = `{
      "model":"gpt-5.6-sol",
      "input":[
        {"type":"additional_tools","id":"at_1","role":"developer","tools":[
          {"type":"namespace","name":"functions","description":"","tools":[
            {"type":"custom","name":"exec","description":"run js","format":{"type":"text"}}
          ]}
        ]},
        {"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}
      ],
      "tools":[{"type":"function","name":"wait","description":"wait","parameters":{"type":"object"}}]
    }`

	req, err := DecodeRequest([]byte(body))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(req.Input) != 2 {
		t.Fatalf("want 2 input items, got %d", len(req.Input))
	}
	if req.Input[0].Kind != "additional_tools" {
		t.Fatalf("want additional_tools kind, got %q", req.Input[0].Kind)
	}
	if len(req.Input[0].Raw) == 0 {
		t.Fatal("additional_tools item lost its raw bytes")
	}

	out, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	var got struct {
		Input []map[string]any `json:"input"`
		Tools []map[string]any `json:"tools"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if len(got.Input) != 2 {
		t.Fatalf("want 2 input items re-encoded, got %d", len(got.Input))
	}
	at := got.Input[0]
	if at["type"] != "additional_tools" {
		t.Fatalf("type changed: %v", at["type"])
	}
	tools, ok := at["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("additional_tools payload dropped or malformed: %#v", at["tools"])
	}
	ns, _ := tools[0].(map[string]any)
	if ns["type"] != "namespace" || ns["name"] != "functions" {
		t.Fatalf("namespace tool mangled: %#v", ns)
	}
	nested, _ := ns["tools"].([]any)
	if len(nested) != 1 {
		t.Fatalf("nested namespace tools lost: %#v", ns["tools"])
	}
	if len(got.Tools) != 1 || got.Tools[0]["name"] != "wait" {
		t.Fatalf("top-level tools mangled: %#v", got.Tools)
	}
}

// Unknown item types must also survive verbatim rather than collapsing to an
// empty type string.
func TestUnknownItemTypeRoundTripsVerbatim(t *testing.T) {
	const body = `{"model":"m","input":[
      {"type":"local_shell_call","id":"x","action":{"type":"exec"}}
    ]}`
	req, err := DecodeRequest([]byte(body))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	out, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got struct {
		Input []map[string]any `json:"input"`
	}
	_ = json.Unmarshal(out, &got)
	if len(got.Input) != 1 || got.Input[0]["type"] != "local_shell_call" {
		t.Fatalf("unknown item mangled: %#v", got.Input)
	}
	if _, ok := got.Input[0]["action"]; !ok {
		t.Fatalf("unknown item payload dropped: %#v", got.Input[0])
	}
}

// A chat client's body must never be merged as extras: messages, max_tokens and
// stream_options are invalid on a Responses endpoint and would fail the request.
func TestEncodeSkipsForeignRawBody(t *testing.T) {
	raw := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],` +
		`"max_tokens":5,"stream_options":{"include_usage":true}}`)
	req := &ir.Request{Model: "m", SourceProtocol: ir.ProtocolChat, RawBody: raw}
	out, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("reparse: %v", err)
	}
	for _, foreign := range []string{"messages", "max_tokens", "stream_options"} {
		if _, ok := got[foreign]; ok {
			t.Fatalf("chat field %q merged into Responses body: %s", foreign, out)
		}
	}
}

// A canonical function choice must be emitted in the Responses flat shape, which
// is what a Chat or Anthropic client's named choice becomes after decoding.
func TestEncodeToolChoiceUsesResponsesShape(t *testing.T) {
	body, err := EncodeRequest(&ir.Request{
		Model:      "m",
		ToolChoice: &ir.ToolChoice{Mode: ir.ToolChoiceFunction, Name: "lookup"},
	})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got map[string]json.RawMessage
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if string(got["tool_choice"]) != `{"name":"lookup","type":"function"}` {
		t.Errorf("tool_choice = %s", got["tool_choice"])
	}
}

func TestDecodeToolChoiceModes(t *testing.T) {
	cases := map[string]ir.ToolChoiceMode{
		`"auto"`:     ir.ToolChoiceAuto,
		`"required"`: ir.ToolChoiceRequired,
		`"none"`:     ir.ToolChoiceNone,
	}
	for raw, want := range cases {
		req, err := DecodeRequest([]byte(`{"model":"m","input":"hi","tool_choice":` + raw + `}`))
		if err != nil {
			t.Fatalf("%s: decode: %v", raw, err)
		}
		if req.ToolChoice == nil || req.ToolChoice.Mode != want {
			t.Errorf("%s: tool_choice = %+v", raw, req.ToolChoice)
		}
	}
	req, err := DecodeRequest([]byte(`{"model":"m","input":"hi","tool_choice":{"type":"function","name":"x"}}`))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.ToolChoice == nil || req.ToolChoice.Mode != ir.ToolChoiceFunction || req.ToolChoice.Name != "x" {
		t.Errorf("named tool_choice = %+v", req.ToolChoice)
	}
}

// Responses-only extras (fields the IR does not model) must still round-trip.
func TestEncodeKeepsResponsesExtras(t *testing.T) {
	raw := []byte(`{"model":"m","input":"hi","prompt_cache_key":"cache-1"}`)
	req, err := DecodeRequest(raw)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if req.SourceProtocol != ir.ProtocolResponses {
		t.Fatalf("SourceProtocol = %q, want responses", req.SourceProtocol)
	}
	req.RawBody = raw
	out, err := EncodeRequest(req)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("reparse: %v", err)
	}
	if got["prompt_cache_key"] != "cache-1" {
		t.Fatalf("prompt_cache_key lost: %#v", got)
	}
}
