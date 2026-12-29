package protocol

import (
	"time"

	"github.com/futuretea/tea-ai/internal/protocol/ir"
)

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

// TargetSpec carries the resolved upstream destination for a single call.
// When UpstreamProtocol is empty or equals Protocol, the zero-overhead native
// passthrough fast-path is used; otherwise the center star-IR translates both
// request and response/SSE stream.
type TargetSpec struct {
	Protocol         Protocol
	UpstreamProtocol Protocol
	UpstreamURL      string
	UpstreamModel    string
	AuthHeaderName   string
	AuthHeaderValue  string
	ExtraHeaders     map[string]string
	RewriteBody      bool
	PassthroughOnly  bool
	ThinkingOverride *ir.ThinkingSpec
	PayloadRules     PayloadRules
	GeminiStream     bool
}

// EffectiveUpstreamProtocol returns the resolved upstream protocol (defaulting to Protocol).
func (s TargetSpec) EffectiveUpstreamProtocol() Protocol {
	if s.UpstreamProtocol == "" {
		return s.Protocol
	}
	return s.UpstreamProtocol
}

// IsCrossProtocol reports whether star-IR translation is required.
func (s TargetSpec) IsCrossProtocol() bool {
	return s.EffectiveUpstreamProtocol() != s.Protocol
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
