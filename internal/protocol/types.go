package protocol

import "time"

type Protocol string

const (
	ProtoOpenAIChat        Protocol = "openai-chat"
	ProtoOpenAIResponses   Protocol = "openai-responses"
	ProtoAnthropicMessages Protocol = "anthropic-messages"
	ProtoGemini            Protocol = "gemini"
)

const (
	MaxInboundBodyBytes int64 = 64 << 20 // 64 MiB (accommodates multimodal base64)
	MaxSSELineBytes     int   = 32 << 20 // 32 MiB (accommodates large tool-echo trailing events)
)

// TargetSpec carries the resolved upstream destination for a single native passthrough call.
type TargetSpec struct {
	Protocol        Protocol
	UpstreamURL     string
	UpstreamModel   string
	AuthHeaderName  string
	AuthHeaderValue string
	ExtraHeaders    map[string]string
	RewriteBody     bool
}

// Usage captures token accounting extracted passively from upstream payloads.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int64 `json:"reasoning_tokens,omitempty"`
}

// Result summarizes observable metrics of a completed passthrough request.
type Result struct {
	StatusCode      int
	HeadersWritten  bool
	Streamed        bool
	InlineErrorSeen bool
	Usage           Usage
	TTFT            time.Duration
	Duration        time.Duration
}
