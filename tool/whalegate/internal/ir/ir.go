// Package ir is the protocol-neutral intermediate representation of one model
// turn.
//
// The shape here is deliberately modelled on OpenAI **Responses items**, not on
// chat messages. Responses is a strict superset of chat: it carries reasoning
// items, encrypted reasoning payloads, and freeform "custom" tool calls
// (shell / apply_patch) that a chat-shaped IR would silently drop. Because Codex
// speaks only the Responses wire protocol, taking chat as the core would make
// every tool call lossy. Chat and Anthropic are therefore thin adapters over this
// core, never the other way round.
package ir

import "encoding/json"

// Protocol names a client-facing wire dialect.
//
// It tags a decoded request so downstream encoders can tell whether RawBody is
// shaped like their own protocol. This matters for the Responses encoder: a chat
// client's body has `messages` and `max_tokens`, which are invalid parameters on
// a Responses upstream and must not be merged into the outbound request.
type Protocol string

const (
	ProtocolResponses Protocol = "responses"
	ProtocolChat      Protocol = "chat"
	ProtocolMessages  Protocol = "messages"
)

// Role is the speaker of a message item.
type Role string

const (
	RoleSystem    Role = "system"
	RoleDeveloper Role = "developer"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// ItemKind enumerates the Responses item types we model explicitly.
type ItemKind string

const (
	KindMessage              ItemKind = "message"
	KindReasoning            ItemKind = "reasoning"
	KindFunctionCall         ItemKind = "function_call"
	KindFunctionCallOutput   ItemKind = "function_call_output"
	KindCustomToolCall       ItemKind = "custom_tool_call"
	KindCustomToolCallOutput ItemKind = "custom_tool_call_output"
)

// PartType distinguishes text, reasoning summary and image content.
type PartType string

const (
	PartInputText   PartType = "input_text"
	PartOutputText  PartType = "output_text"
	PartSummaryText PartType = "summary_text"
	PartReasonText  PartType = "reasoning_text"
	PartImage       PartType = "input_image"
	PartRefusal     PartType = "refusal"
)

// Part is one piece of message content.
type Part struct {
	Type      PartType
	Text      string
	ImageURL  string
	MediaType string
	Detail    string
	Refusal   string
	// CacheControl is Anthropic's prompt-cache breakpoint JSON, carried
	// verbatim on the part it was attached to. Other dialects ignore it:
	// Responses/Chat have no wire form for a cache breakpoint.
	CacheControl json.RawMessage
}

// Item is a single conversation element. One flat struct with a Kind
// discriminator keeps adapter code switch-based instead of scattering interface
// assertions through every translator.
type Item struct {
	Kind ItemKind
	ID   string

	// Raw, when set, is the original wire JSON of an item whose Kind this IR does
	// not model explicitly (additional_tools, local_shell_call, item_reference,
	// compaction, ...). Adapters re-emit it verbatim so a round-trip never
	// degrades an item into "type":"" — which strict upstreams reject with 400.
	Raw json.RawMessage

	// KindMessage
	Role    Role
	Content []Part

	// KindReasoning
	Summary          []Part
	EncryptedContent string

	// KindFunctionCall / KindCustomToolCall
	CallID    string
	Name      string
	Arguments string // function_call: JSON string
	Input     string // custom_tool_call: freeform text

	// KindFunctionCallOutput / KindCustomToolCallOutput
	Output string
}

// ToolKind separates JSON-schema tools from freeform-text tools and from
// upstream-native tools we forward verbatim.
type ToolKind string

const (
	ToolFunction ToolKind = "function"
	ToolCustom   ToolKind = "custom"
	ToolBuiltin  ToolKind = "builtin"
)

// CustomFormat is the grammar of a custom (freeform) tool.
type CustomFormat struct {
	Type       string // text | grammar
	Syntax     string
	Definition string
}

// Tool is a callable the model may invoke.
//
// Raw, when set, is the original tool JSON. Built-in tool types (web_search,
// file_search, ...) are forwarded verbatim instead of being flattened into
// functions we do not understand.
type Tool struct {
	Kind        ToolKind
	Raw         json.RawMessage
	Name        string
	Description string
	Parameters  json.RawMessage
	Format      *CustomFormat
	// CacheControl is Anthropic's tool-level cache breakpoint JSON.
	CacheControl json.RawMessage
}

// Reasoning mirrors the reasoning effort/summary knobs of a request.
//
// BudgetTokens is Anthropic's extended-thinking budget. It has no Responses or
// Chat equivalent, so a cross-dialect hop drops it rather than inventing an
// effort level the client never asked for. Adaptive marks thinking.type=adaptive;
// Extra holds output_config verbatim so beta fields survive a Messages→Messages hop.
type Reasoning struct {
	Effort       string
	Summary      string
	BudgetTokens *int
	Adaptive     bool
	Extra        json.RawMessage
}

// ToolChoiceMode is the canonical, protocol-neutral way of asking the model to
// use tools.
//
// Every dialect expresses the same four intents with different JSON:
//
//	canonical  responses                     chat                                  anthropic
//	auto       "auto"                        "auto"                                {"type":"auto"}
//	required   "required"                    "required"                            {"type":"any"}
//	none       "none"                        "none"                                {"type":"none"}
//	function   {"type":"function","name":X}  {"type":"function","function":{...}}  {"type":"tool","name":X}
//
// The IR stores the intent, not any one dialect's encoding: forwarding Anthropic's
// {"type":"tool"} to a chat upstream would otherwise be silently invalid.
type ToolChoiceMode string

const (
	ToolChoiceAuto     ToolChoiceMode = "auto"
	ToolChoiceRequired ToolChoiceMode = "required"
	ToolChoiceNone     ToolChoiceMode = "none"
	ToolChoiceFunction ToolChoiceMode = "function"
)

// ToolChoice is a canonical tool-selection request. Name is set only for
// ToolChoiceFunction.
type ToolChoice struct {
	Mode ToolChoiceMode
	Name string
}

// TextConfig mirrors the structured-output knobs of a request.
type TextConfig struct {
	Format *TextFormat
}

// TextFormat selects the output format. Type is "text" or "json_schema".
type TextFormat struct {
	Type   string
	Name   string
	Schema json.RawMessage
	Strict *bool
}

// Usage carries token accounting. Every field is optional in practice; zeros
// mean "upstream did not report it".
type Usage struct {
	InputTokens     int
	OutputTokens    int
	CachedTokens    int
	ReasoningTokens int
}

// Request is one turn submitted by a client.
type Request struct {
	Model        string
	Instructions string
	Input        []Item
	Tools        []Tool

	ToolChoice        *ToolChoice
	ParallelToolCalls *bool

	Temperature *float64
	TopP        *float64
	TopK        *int
	// Seed, penalties, logit bias, logprobs and n are the sampling knobs that
	// only some dialects model. they are carried across a chat↔chat hop so the
	// request a client sent is not silently stripped of its parameters.
	Seed             *int
	PresencePenalty  *float64
	FrequencyPenalty *float64
	LogitBias        map[string]float64
	Logprobs         *bool
	TopLogprobs      *int
	N                *int
	MaxOutputTokens  *int
	// StopSequences is the canonical form of chat's "stop" and Anthropic's
	// "stop_sequences". Responses has no such parameter, so that dialect keeps
	// the client's own copy via RawBody and drops it when translating in.
	StopSequences []string
	Stream        bool

	// Store is nil when the client did not say. Codex sends false, so the
	// gateway must work without server-side response storage.
	Store              *bool
	PreviousResponseID string

	Metadata  map[string]string
	Reasoning *Reasoning
	Text      *TextConfig

	// Background and Cancel handle the Responses background-mode flags
	// explicitly (see responses.go). Background asks for an async response;
	// Cancel is POST /v1/responses/{id}/cancel.
	Background *bool
	Cancel     bool

	// SourceProtocol records the dialect RawBody arrived in. It is set by the
	// protocol decoders, never by callers that build a Request directly.
	SourceProtocol Protocol

	// RawBody is the original client request JSON. Adapters that re-encode a
	// request merge their modelled fields over this base so fields the IR does
	// not model (include, truncation, prompt_cache_key, ...) are preserved. It
	// is nil for requests that did not arrive as JSON.
	//
	// RawBody is only safe to merge when SourceProtocol matches the adapter's
	// own dialect: it is the CLIENT's JSON, not an IR-shaped document.
	RawBody json.RawMessage
}

// EventType enumerates the normalized stream events every upstream emits.
type EventType string

const (
	EventCreated         EventType = "response.created"
	EventInProgress      EventType = "response.in_progress"
	EventItemAdded       EventType = "response.output_item.added"
	EventItemDone        EventType = "response.output_item.done"
	EventPartAdded       EventType = "response.content_part.added"
	EventPartDone        EventType = "response.content_part.done"
	EventTextDelta       EventType = "response.output_text.delta"
	EventTextDone        EventType = "response.output_text.done"
	EventRefusalDelta    EventType = "response.refusal.delta"
	EventRefusalDone     EventType = "response.refusal.done"
	EventArgsDelta       EventType = "response.function_call_arguments.delta"
	EventArgsDone        EventType = "response.function_call_arguments.done"
	EventReasoningAdd    EventType = "response.reasoning_summary_part.added"
	EventReasoningDelta  EventType = "response.reasoning_summary_text.delta"
	EventReasoningDone   EventType = "response.reasoning_summary_text.done"
	EventReasonTextDelta EventType = "response.reasoning_text.delta"
	EventReasonTextDone  EventType = "response.reasoning_text.done"
	EventCompleted       EventType = "response.completed"
	EventIncomplete      EventType = "response.incomplete"
	EventFailed          EventType = "response.failed"
)

// Finish reasons carried by Event.Finish.
const (
	FinishStop      = "stop"
	FinishToolCalls = "tool_calls"
	FinishLength    = "length"
	FinishContent   = "content_filter"
)

// Event is one normalized stream event.
//
// Finish carries a protocol-neutral termination reason so downstream adapters
// can map it to their own vocabulary without the IR depending on any wire
// protocol.
type Event struct {
	Type   EventType
	ID     string
	ItemID string
	Index  int
	Item   *Item
	Part   *Part
	Delta  string
	Text   string
	Finish string
	Usage  *Usage
	Error  string
}
