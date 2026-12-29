package ir

// Protocol identifies one of the 4 supported wire protocols in the star IR.
type Protocol string

const (
	ProtoOpenAIChat        Protocol = "openai-chat"
	ProtoOpenAIResponses   Protocol = "openai-responses"
	ProtoAnthropicMessages Protocol = "anthropic-messages"
	ProtoGemini            Protocol = "gemini"
)

// ThinkingMode describes normalized reasoning/thinking intent across vendors.
type ThinkingMode string

const (
	ThinkingUnset  ThinkingMode = ""
	ThinkingAuto   ThinkingMode = "auto"
	ThinkingNone   ThinkingMode = "none"
	ThinkingLevel  ThinkingMode = "level"
	ThinkingBudget ThinkingMode = "budget"
)

// ThinkingSpec carries normalized thinking effort or token budget.
type ThinkingSpec struct {
	Mode   ThinkingMode
	Level  string // minimal | low | medium | high | xhigh | max
	Budget int
}

// CacheControl represents prompt cache breakpoint metadata (Anthropic).
type CacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl,omitempty"`
}

// SystemPart is one segment of top-level system instructions.
type SystemPart struct {
	Text         string
	CacheControl *CacheControl
}

// PartKind enumerates typed content parts inside IR messages.
type PartKind string

const (
	PartText        PartKind = "text"
	PartImageURL    PartKind = "image_url"
	PartImageBase64 PartKind = "image_base64"
	PartThinking    PartKind = "thinking"
	PartToolUse     PartKind = "tool_use"
	PartToolResult  PartKind = "tool_result"
)

// ContentPart is a protocol-neutral message block.
type ContentPart struct {
	Kind         PartKind
	Text         string
	URL          string
	MediaType    string
	Data         string
	Signature    string
	Issuer       string // "anthropic" | "gemini" | "openai" — prevents cross-vendor signature leakage
	ToolID       string
	ToolName     string
	ToolArgs     string // raw JSON string
	IsError      bool
	CacheControl *CacheControl
}

// Message is one conversational turn in the star IR.
type Message struct {
	Role  string // "user" | "assistant" | "tool" | "system"
	Parts []ContentPart
}

// ToolDef declares a callable function tool.
type ToolDef struct {
	Name         string
	Description  string
	Parameters   map[string]any
	CacheControl *CacheControl
}

// ToolChoice describes normalized tool selection mode.
type ToolChoice struct {
	Mode string // "" | "auto" | "none" | "required" | "tool"
	Name string
}

// Request is the center star-IR representation of a unified LLM call.
type Request struct {
	Model          string
	Stream         bool
	System         []SystemPart
	Messages       []Message
	Tools          []ToolDef
	ToolChoice     *ToolChoice
	MaxTokens      int
	Temperature    *float64
	TopP           *float64
	Stop           []string
	Thinking       *ThinkingSpec
	ResponseFormat map[string]any
}

// Usage captures normalized token accounting across all 4 protocols.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64 `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int64 `json:"reasoning_tokens,omitempty"`
}

// Response is the center star-IR representation of a non-streaming completion.
type Response struct {
	ID         string
	Model      string
	Parts      []ContentPart
	StopReason string // "end_turn" | "tool_use" | "max_tokens" | "content_filter"
	Usage      Usage
}

// StreamEventType enumerates protocol-neutral SSE delta events.
type StreamEventType string

const (
	EventStart         StreamEventType = "start"
	EventTextDelta     StreamEventType = "text_delta"
	EventThinkingDelta StreamEventType = "thinking_delta"
	EventThinkingSig   StreamEventType = "thinking_sig"
	EventToolStart     StreamEventType = "tool_start"
	EventToolDelta     StreamEventType = "tool_delta"
	EventUsage         StreamEventType = "usage"
	EventDone          StreamEventType = "done"
	EventError         StreamEventType = "error"
)

// StreamEvent is one decoded/emitted event in the center star-IR stream.
type StreamEvent struct {
	Type          StreamEventType
	ID            string
	Model         string
	Index         int
	Text          string
	Signature     string
	Issuer        string
	ToolID        string
	ToolName      string
	ToolArgsDelta string
	StopReason    string
	Usage         *Usage
	rawUsage      *usageObservation
	ErrorType     string
	ErrorMessage  string
}

// FeedResult is the structured outcome of feeding one SSE data payload into StreamTranslator.
type FeedResult struct {
	Frames      [][]byte
	Substantive bool
	InlineError bool
}
