// Package responses holds the OpenAI Responses API wire types.
//
// The gateway's internal representation (internal/ir) is Responses-shaped on
// purpose: Responses is a superset of Chat Completions (reasoning items,
// encrypted reasoning, custom/freeform tools such as shell and apply_patch).
// Modelling anything narrower would silently drop fields the moment a client
// like Codex starts calling tools.
package responses

import "encoding/json"

// Request is the body of POST /v1/responses.
type Request struct {
	Model              string            `json:"model"`
	Instructions       string            `json:"instructions,omitempty"`
	Input              json.RawMessage   `json:"input,omitempty"` // string or []Item
	Tools              []Tool            `json:"tools,omitempty"`
	ToolChoice         json.RawMessage   `json:"tool_choice,omitempty"`
	ParallelToolCalls  *bool             `json:"parallel_tool_calls,omitempty"`
	Temperature        *float64          `json:"temperature,omitempty"`
	TopP               *float64          `json:"top_p,omitempty"`
	MaxOutputTokens    *int              `json:"max_output_tokens,omitempty"`
	Stream             *bool             `json:"stream,omitempty"`
	Store              *bool             `json:"store,omitempty"`
	PreviousResponseID string            `json:"previous_response_id,omitempty"`
	Metadata           map[string]string `json:"metadata,omitempty"`
	Reasoning          *Reasoning        `json:"reasoning,omitempty"`
	Text               *TextConfig       `json:"text,omitempty"`
	User               string            `json:"user,omitempty"`
	PromptCacheKey     string            `json:"prompt_cache_key,omitempty"`
}

// Reasoning mirrors the Responses "reasoning" object.
type Reasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// TextConfig mirrors the Responses "text" object.
type TextConfig struct {
	Format *TextFormat `json:"format,omitempty"`
}

// TextFormat selects structured output. Type is "text" or "json_schema".
type TextFormat struct {
	Type   string          `json:"type"`
	Name   string          `json:"name,omitempty"`
	Schema json.RawMessage `json:"schema,omitempty"`
	Strict *bool           `json:"strict,omitempty"`
}

// Tool is one entry of the "tools" array. Function and custom tools carry a
// name; built-in tools (web_search, file_search, ...) do not.
type Tool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name,omitempty"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Format      *CustomFormat   `json:"format,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// CustomFormat is the grammar of a custom (freeform) tool.
type CustomFormat struct {
	Type       string `json:"type"` // text | grammar
	Syntax     string `json:"syntax,omitempty"`
	Definition string `json:"definition,omitempty"`
}

// Item is one element of the input/output array.
type Item struct {
	Type             string          `json:"type"`
	ID               string          `json:"id,omitempty"`
	Role             string          `json:"role,omitempty"`
	Content          json.RawMessage `json:"content,omitempty"` // string or []Part
	Summary          []SummaryPart   `json:"summary,omitempty"`
	EncryptedContent string          `json:"encrypted_content,omitempty"`
	Status           string          `json:"status,omitempty"`
	CallID           string          `json:"call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
	Arguments        string          `json:"arguments,omitempty"`
	Input            string          `json:"input,omitempty"`
	Output           string          `json:"output,omitempty"`
}

// Part is a content part inside a message item.
type Part struct {
	Type     string          `json:"type"` // input_text | output_text | input_image | refusal
	Text     string          `json:"text,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"` // string or {url}
	Detail   string          `json:"detail,omitempty"`
	Refusal  string          `json:"refusal,omitempty"`
	FileID   string          `json:"file_id,omitempty"`
}

// SummaryPart is a reasoning summary fragment.
type SummaryPart struct {
	Type string `json:"type"` // summary_text
	Text string `json:"text"`
}

// Response is a completed (non-streaming) response object.
type Response struct {
	ID                string          `json:"id"`
	Object            string          `json:"object"`
	CreatedAt         int64           `json:"created_at"`
	Status            string          `json:"status"`
	Model             string          `json:"model"`
	Output            []Item          `json:"output"`
	Usage             *Usage          `json:"usage,omitempty"`
	Error             *APIError       `json:"error"`
	IncompleteDetails *IncompleteInfo `json:"incomplete_details,omitempty"`
	Instructions      string          `json:"instructions,omitempty"`
	Metadata          json.RawMessage `json:"metadata,omitempty"`
}

// IncompleteInfo explains why generation stopped early.
type IncompleteInfo struct {
	Reason string `json:"reason"`
}

// Usage mirrors the Responses usage object.
type Usage struct {
	InputTokens         int                 `json:"input_tokens"`
	InputTokensDetails  *InputTokenDetails  `json:"input_tokens_details,omitempty"`
	OutputTokens        int                 `json:"output_tokens"`
	OutputTokensDetails *OutputTokenDetails `json:"output_tokens_details,omitempty"`
	TotalTokens         int                 `json:"total_tokens"`
}

// InputTokenDetails breaks down prompt tokens.
type InputTokenDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// OutputTokenDetails breaks down completion tokens.
type OutputTokenDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// APIError is the error object used in Response.Error.
type APIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ErrorEnvelope is what the API returns for a non-2xx response.
type ErrorEnvelope struct {
	Error APIError `json:"error"`
}

// Event is one SSE payload of the Responses stream. Only the fields relevant to
// a given Type are set.
type Event struct {
	Type     string    `json:"type"`
	Sequence int       `json:"sequence_number,omitempty"`
	Response *Response `json:"response,omitempty"`

	ItemID      string    `json:"item_id,omitempty"`
	OutputIndex int       `json:"output_index,omitempty"`
	ContentIndex int      `json:"content_index,omitempty"`
	SummaryIndex int      `json:"summary_index,omitempty"`
	Item        *Item     `json:"item,omitempty"`
	Part        *Part     `json:"part,omitempty"`
	Delta       string    `json:"delta,omitempty"`
	Text        string    `json:"text,omitempty"`
	Arguments   string    `json:"arguments,omitempty"`
	Error       *APIError `json:"error,omitempty"`
}

// Event type names emitted by this gateway.
const (
	EvCreated             = "response.created"
	EvInProgress          = "response.in_progress"
	EvOutputItemAdded     = "response.output_item.added"
	EvOutputItemDone      = "response.output_item.done"
	EvContentPartAdded    = "response.content_part.added"
	EvContentPartDone     = "response.content_part.done"
	EvOutputTextDelta     = "response.output_text.delta"
	EvOutputTextDone      = "response.output_text.done"
	EvRefusalDelta        = "response.refusal.delta"
	EvRefusalDone         = "response.refusal.done"
	EvFuncArgsDelta       = "response.function_call_arguments.delta"
	EvFuncArgsDone        = "response.function_call_arguments.done"
	EvReasoningSummaryAdd = "response.reasoning_summary_part.added"
	EvReasonSummaryDelta  = "response.reasoning_summary_text.delta"
	EvReasonSummaryDone   = "response.reasoning_summary_text.done"
	EvReasoningTextDelta  = "response.reasoning_text.delta"
	EvReasoningTextDone   = "response.reasoning_text.done"
	EvCompleted           = "response.completed"
	EvIncomplete          = "response.incomplete"
	EvFailed              = "response.failed"
	EvError               = "error"
)
