// Package chat holds the OpenAI Chat Completions wire types.
//
// Chat is a strict subset of Responses, so it is modelled as a downstream-only
// protocol inside whalegate: the IR is Responses-shaped and Chat adapters fold
// IR items down into chat messages (dropping reasoning items, which chat cannot
// express) and expand chat chunks back into IR events.
package chat

import "encoding/json"

// Request is the body of POST /v1/chat/completions.
type Request struct {
	Model             string             `json:"model"`
	Messages          []Message          `json:"messages"`
	Tools             []Tool             `json:"tools,omitempty"`
	ToolChoice        json.RawMessage    `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool              `json:"parallel_tool_calls,omitempty"`
	Temperature       *float64           `json:"temperature,omitempty"`
	TopP              *float64           `json:"top_p,omitempty"`
	Seed              *int               `json:"seed,omitempty"`
	PresencePenalty   *float64           `json:"presence_penalty,omitempty"`
	FrequencyPenalty  *float64           `json:"frequency_penalty,omitempty"`
	LogitBias         map[string]float64 `json:"logit_bias,omitempty"`
	Logprobs          *bool              `json:"logprobs,omitempty"`
	TopLogprobs       *int               `json:"top_logprobs,omitempty"`
	N                 *int               `json:"n,omitempty"`
	MaxTokens         *int               `json:"max_tokens,omitempty"`
	MaxCompletionTok  *int               `json:"max_completion_tokens,omitempty"`
	Stream            bool               `json:"stream,omitempty"`
	StreamOptions     *StreamOptions     `json:"stream_options,omitempty"`
	Stop              json.RawMessage    `json:"stop,omitempty"`
	ResponseFormat    json.RawMessage    `json:"response_format,omitempty"`
	User              string             `json:"user,omitempty"`

	// Extra preserves request fields this struct does not model so a Chat
	// upstream still receives them (reasoning_effort, seed, logprobs, ...).
	Extra map[string]json.RawMessage `json:"-"`
}

// StreamOptions asks the upstream to include usage in the final chunk.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// Message is one entry of "messages".
//
// Content is a raw payload because Chat accepts three shapes: a plain string,
// an array of parts, and null (for assistant messages that only call tools).
type Message struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	Name       string          `json:"name,omitempty"`
	ToolCalls  []ToolCall      `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	// ReasoningContent carries reasoning back to providers that accept it
	// (DeepSeek-style "reasoning_content"). It is dropped for providers that
	// do not, because a stray field is a 400 on strict upstreams.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// ToolCall is an assistant-issued function invocation.
type ToolCall struct {
	Index    *int             `json:"index,omitempty"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"` // always "function"
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction holds the name and JSON-string arguments of a call.
type ToolCallFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// Tool is one entry of "tools"; Chat only knows type:"function".
type Tool struct {
	Type     string      `json:"type"`
	Function ToolFuncDef `json:"function"`
}

// ToolFuncDef is the schema of a callable function.
type ToolFuncDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
	Strict      *bool           `json:"strict,omitempty"`
}

// Part is one element of a content array.
type Part struct {
	Type     string          `json:"type"` // text | image_url
	Text     string          `json:"text,omitempty"`
	ImageURL json.RawMessage `json:"image_url,omitempty"`
}

// ImageURL is the object form of an image part.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// Response is a completed non-streaming chat completion.
type Response struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage,omitempty"`
}

// Choice is one completion candidate.
type Choice struct {
	Index        int             `json:"index"`
	Message      Message         `json:"message"`
	FinishReason string          `json:"finish_reason"`
	Delta        *Message        `json:"-"`
	Logprobs     json.RawMessage `json:"logprobs,omitempty"`
}

// Chunk is one streaming delta frame.
type Chunk struct {
	ID      string        `json:"id"`
	Object  string        `json:"object"`
	Created int64         `json:"created"`
	Model   string        `json:"model"`
	Choices []ChunkChoice `json:"choices"`
	Usage   *Usage        `json:"usage,omitempty"`
	Error   *APIError     `json:"error,omitempty"`
}

// ChunkChoice is one streaming delta candidate.
type ChunkChoice struct {
	Index        int             `json:"index"`
	Delta        Delta           `json:"delta"`
	FinishReason *string         `json:"finish_reason"`
	Logprobs     json.RawMessage `json:"logprobs,omitempty"`
}

// Delta is the incremental payload of a chunk.
type Delta struct {
	Role             string     `json:"role,omitempty"`
	Content          *string    `json:"content,omitempty"`
	ReasoningContent *string    `json:"reasoning_content,omitempty"`
	Reasoning        *string    `json:"reasoning,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
}

// Usage is chat token accounting.
type Usage struct {
	PromptTokens            int                      `json:"prompt_tokens"`
	CompletionTokens        int                      `json:"completion_tokens"`
	TotalTokens             int                      `json:"total_tokens"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
}

// PromptTokensDetails reports cached prompt tokens.
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// CompletionTokensDetails reports reasoning tokens.
type CompletionTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens,omitempty"`
}

// APIError is the error envelope some gateways return inside a 200 stream.
type APIError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    any    `json:"code,omitempty"`
}

// ErrorEnvelope is the standard non-200 error body.
type ErrorEnvelope struct {
	Error APIError `json:"error"`
}
