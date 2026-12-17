// Package anthropic implements the Anthropic Messages wire protocol
// (/v1/messages), both as an inbound dialect (DSH-style clients) and as an
// outbound dialect (pay-per-token Anthropic keys).
package anthropic

import "encoding/json"

// Request is the body of POST /v1/messages.
type Request struct {
	Model         string          `json:"model"`
	MaxTokens     int             `json:"max_tokens"`
	System        json.RawMessage `json:"system,omitempty"` // string or []Block
	Messages      []Message       `json:"messages"`
	Tools         []Tool          `json:"tools,omitempty"`
	ToolChoice    *ToolChoice     `json:"tool_choice,omitempty"`
	Temperature   *float64        `json:"temperature,omitempty"`
	TopP          *float64        `json:"top_p,omitempty"`
	TopK          *int            `json:"top_k,omitempty"`
	StopSequences []string        `json:"stop_sequences,omitempty"`
	Thinking      *Thinking       `json:"thinking,omitempty"`
	OutputConfig  json.RawMessage `json:"output_config,omitempty"` // beta: {"effort":"high",...}
	Stream        bool            `json:"stream,omitempty"`
	Metadata      *Metadata       `json:"metadata,omitempty"`
}

// Thinking enables extended thinking with a token budget. Type may be
// "enabled", "disabled" or "adaptive" (beta); a freeform object is also kept in
// Raw so a Messages→Messages hop never downgrades a beta field.
type Thinking struct {
	Type         string `json:"type"` // enabled | disabled | adaptive
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

// Metadata is the request metadata block.
type Metadata struct {
	UserID string `json:"user_id,omitempty"`
}

// Message is one turn.
type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"` // string or []Block
}

// Block is a content block. Which fields are set depends on Type:
//
//	text        -> Text
//	image       -> Source
//	tool_use    -> ID, Name, Input
//	tool_result -> ToolUseID, Content, IsError
//	thinking    -> Thinking, Signature
type Block struct {
	Type string `json:"type"`

	Text      string          `json:"text,omitempty"`
	Source    *ImageSource    `json:"source,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   json.RawMessage `json:"content,omitempty"` // tool_result payload: string or []Block
	IsError   bool            `json:"is_error,omitempty"`

	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	// CacheControl is the prompt-cache breakpoint on this content block
	// ({"type":"ephemeral","ttl":"5m"|"1h","scope":"global"}).
	CacheControl json.RawMessage `json:"cache_control,omitempty"`
}

// ImageSource is an image payload inside an image block.
type ImageSource struct {
	Type      string `json:"type"` // base64 | url
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// Tool is a function tool definition.
type Tool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description,omitempty"`
	InputSchema  json.RawMessage `json:"input_schema,omitempty"`
	CacheControl json.RawMessage `json:"cache_control,omitempty"`
}

// ToolChoice selects how the model may use tools.
type ToolChoice struct {
	Type                   string `json:"type"` // auto | any | tool | none
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use,omitempty"`
}

// Usage is the token accounting block.
type Usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
}

// Response is a completed non-streaming message.
type Response struct {
	ID           string  `json:"id"`
	Type         string  `json:"type"`
	Role         string  `json:"role"`
	Content      []Block `json:"content"`
	Model        string  `json:"model"`
	StopReason   string  `json:"stop_reason"`
	StopSequence string  `json:"stop_sequence,omitempty"`
	Usage        Usage   `json:"usage"`
}

// Stream event payloads.
type (
	// MessageStart is the first stream event.
	MessageStart struct {
		Type    string   `json:"type"`
		Message Response `json:"message"`
	}
	// ContentBlockStart opens a block.
	ContentBlockStart struct {
		Type         string `json:"type"`
		Index        int    `json:"index"`
		ContentBlock Block  `json:"content_block"`
	}
	// ContentBlockDelta appends to a block.
	ContentBlockDelta struct {
		Type  string `json:"type"`
		Index int    `json:"index"`
		Delta Delta  `json:"delta"`
	}
	// ContentBlockStop closes a block.
	ContentBlockStop struct {
		Type  string `json:"type"`
		Index int    `json:"index"`
	}
	// MessageDelta carries stop reason and output token deltas.
	MessageDelta struct {
		Type  string `json:"type"`
		Delta struct {
			StopReason   string `json:"stop_reason"`
			StopSequence string `json:"stop_sequence,omitempty"`
		} `json:"delta"`
		Usage Usage `json:"usage"`
	}
	// MessageStop ends the stream.
	MessageStop struct {
		Type string `json:"type"`
	}
	// ErrorEvent reports a failure.
	ErrorEvent struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
)

// Delta is the inner delta of a content_block_delta event.
type Delta struct {
	Type        string `json:"type"` // text_delta | input_json_delta | thinking_delta | signature_delta
	Text        string `json:"text,omitempty"`
	PartialJSON string `json:"partial_json,omitempty"`
	Thinking    string `json:"thinking,omitempty"`
	Signature   string `json:"signature,omitempty"`
}

// ErrorEnvelope is the non-2xx body.
type ErrorEnvelope struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}
