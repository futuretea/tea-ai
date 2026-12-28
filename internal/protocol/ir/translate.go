package ir

import (
	"encoding/json"
	"fmt"
	"strings"
)

// TranslateRequest translates an inbound JSON request from `from` protocol into
// `to` protocol through the center star-IR, applying upstreamModel, optional
// model-suffix thinking override, and optional stream override.
func TranslateRequest(
	from, to Protocol,
	body []byte,
	upstreamModel string,
	thinkingOverride *ThinkingSpec,
	geminiStream bool,
) ([]byte, bool, error) {
	req, err := parseRequest(from, body, upstreamModel, geminiStream)
	if err != nil {
		return nil, false, err
	}
	if upstreamModel != "" {
		req.Model = upstreamModel
	}
	if thinkingOverride != nil && thinkingOverride.Mode != ThinkingUnset {
		req.Thinking = thinkingOverride
	}
	out, err := buildRequest(to, req)
	return out, req.Stream, err
}

func parseRequest(proto Protocol, body []byte, model string, geminiStream bool) (*Request, error) {
	switch proto {
	case ProtoOpenAIChat:
		return ParseOpenAIChatRequest(body)
	case ProtoOpenAIResponses:
		return ParseOpenAIResponsesRequest(body)
	case ProtoAnthropicMessages:
		return ParseAnthropicRequest(body)
	case ProtoGemini:
		return ParseGeminiRequest(body, model, geminiStream)
	default:
		return nil, fmt.Errorf("unsupported source protocol %q", proto)
	}
}

func buildRequest(proto Protocol, req *Request) ([]byte, error) {
	switch proto {
	case ProtoOpenAIChat:
		return BuildOpenAIChatRequest(req)
	case ProtoOpenAIResponses:
		return BuildOpenAIResponsesRequest(req)
	case ProtoAnthropicMessages:
		return BuildAnthropicRequest(req)
	case ProtoGemini:
		return BuildGeminiRequest(req)
	default:
		return nil, fmt.Errorf("unsupported target protocol %q", proto)
	}
}

// TranslateResponse translates a non-streaming response from upstream `from`
// protocol to client `to` protocol through the center star-IR.
func TranslateResponse(from, to Protocol, body []byte, model string) ([]byte, Usage, error) {
	res, err := decodeResponse(from, body, model)
	if err != nil {
		return nil, Usage{}, err
	}
	if model != "" && res.Model == "" {
		res.Model = model
	}
	out, err := encodeResponse(to, res)
	return out, res.Usage, err
}

func decodeResponse(proto Protocol, body []byte, model string) (*Response, error) {
	switch proto {
	case ProtoOpenAIChat:
		return DecodeOpenAIChatResponse(body)
	case ProtoOpenAIResponses:
		return DecodeOpenAIResponsesResponse(body)
	case ProtoAnthropicMessages:
		return DecodeAnthropicResponse(body)
	case ProtoGemini:
		return DecodeGeminiResponse(body, model)
	default:
		return nil, fmt.Errorf("unsupported upstream protocol %q", proto)
	}
}

func encodeResponse(proto Protocol, res *Response) ([]byte, error) {
	switch proto {
	case ProtoOpenAIChat:
		return EncodeOpenAIChatResponse(res)
	case ProtoOpenAIResponses:
		return EncodeOpenAIResponsesResponse(res)
	case ProtoAnthropicMessages:
		return EncodeAnthropicResponse(res)
	case ProtoGemini:
		return EncodeGeminiResponse(res)
	default:
		return nil, fmt.Errorf("unsupported client protocol %q", proto)
	}
}

type streamDecoder interface {
	DecodeData(payload []byte) []StreamEvent
}

type streamDecoderFlusher interface {
	FlushEvents() []StreamEvent
}

type streamEncoder interface {
	Encode(ev StreamEvent) [][]byte
	Flush() [][]byte
}

// StreamTranslator incrementally translates SSE `data:` JSON payloads from
// upstream protocol `from` to client protocol `to` via star-IR events.
type StreamTranslator struct {
	dec             streamDecoder
	enc             streamEncoder
	usage           Usage
	inlineErrorSeen bool
	substantiveSeen bool
}

func NewStreamTranslator(from, to Protocol, model string) (*StreamTranslator, error) {
	dec, err := newDecoder(from, model)
	if err != nil {
		return nil, err
	}
	enc, err := newEncoder(to, model)
	if err != nil {
		return nil, err
	}
	return &StreamTranslator{dec: dec, enc: enc}, nil
}

func newDecoder(proto Protocol, model string) (streamDecoder, error) {
	switch proto {
	case ProtoOpenAIChat:
		return &openAIChatStreamDecoder{}, nil
	case ProtoOpenAIResponses:
		return &openAIResponsesStreamDecoder{}, nil
	case ProtoAnthropicMessages:
		return newAnthropicStreamDecoder(), nil
	case ProtoGemini:
		return &geminiStreamDecoder{model: model}, nil
	default:
		return nil, fmt.Errorf("unsupported stream source protocol %q", proto)
	}
}

func newEncoder(proto Protocol, model string) (streamEncoder, error) {
	switch proto {
	case ProtoOpenAIChat:
		return newOpenAIChatStreamEncoder(model), nil
	case ProtoOpenAIResponses:
		return newOpenAIResponsesStreamEncoder(model), nil
	case ProtoAnthropicMessages:
		return newAnthropicStreamEncoder(model), nil
	case ProtoGemini:
		return newGeminiStreamEncoder(model), nil
	default:
		return nil, fmt.Errorf("unsupported stream target protocol %q", proto)
	}
}

// FeedData translates one upstream SSE data payload into 0..N client SSE frames
// and reports whether this payload carried substantive model output.
func (t *StreamTranslator) FeedData(payload []byte) ([][]byte, bool) {
	events := t.dec.DecodeData(payload)
	var frames [][]byte
	substantive := false
	for _, ev := range events {
		if ev.Type == EventUsage && ev.Usage != nil {
			t.usage = mergeUsage(t.usage, *ev.Usage)
		}
		if ev.Type == EventError {
			t.inlineErrorSeen = true
		}
		if isSubstantiveEvent(ev.Type) {
			substantive = true
			t.substantiveSeen = true
		}
		frames = append(frames, t.enc.Encode(ev)...)
	}
	return frames, substantive
}

// Flush emits deferred decoder events and final closing frames on clean EOF.
func (t *StreamTranslator) Flush() [][]byte {
	var frames [][]byte
	if fl, ok := t.dec.(streamDecoderFlusher); ok {
		for _, ev := range fl.FlushEvents() {
			frames = append(frames, t.enc.Encode(ev)...)
		}
	}
	return append(frames, t.enc.Flush()...)
}

func (t *StreamTranslator) Usage() Usage          { return t.usage }
func (t *StreamTranslator) InlineError() bool     { return t.inlineErrorSeen }
func (t *StreamTranslator) SubstantiveSeen() bool { return t.substantiveSeen }

func isSubstantiveEvent(et StreamEventType) bool {
	switch et {
	case EventTextDelta, EventThinkingDelta, EventToolStart, EventToolDelta:
		return true
	default:
		return false
	}
}

func mergeUsage(prev, next Usage) Usage {
	if next.InputTokens > prev.InputTokens {
		prev.InputTokens = next.InputTokens
	}
	if next.OutputTokens > prev.OutputTokens {
		prev.OutputTokens = next.OutputTokens
	}
	if next.CacheReadTokens > prev.CacheReadTokens {
		prev.CacheReadTokens = next.CacheReadTokens
	}
	if next.CacheWriteTokens > prev.CacheWriteTokens {
		prev.CacheWriteTokens = next.CacheWriteTokens
	}
	if next.ReasoningTokens > prev.ReasoningTokens {
		prev.ReasoningTokens = next.ReasoningTokens
	}
	return prev
}

// Small pure helpers shared across protocol codecs.
func strVal(v any) string {
	s, _ := v.(string)
	return s
}

func boolVal(v any) bool {
	b, _ := v.(bool)
	return b
}

func optFloat(v any) *float64 {
	if f, ok := v.(float64); ok {
		cp := f
		return &cp
	}
	return nil
}

func firstPosInt(a, b int) int {
	if a > 0 {
		return a
	}
	return b
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func parseStopField(raw any) []string {
	if s, ok := raw.(string); ok && s != "" {
		return []string{s}
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range arr {
		if s := strVal(item); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func extractPlainText(raw any) string {
	if s, ok := raw.(string); ok {
		return s
	}
	arr, ok := raw.([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			sb.WriteString(strVal(m["text"]))
		}
	}
	return sb.String()
}

func splitDataURI(uri string) (mediaType, data string, ok bool) {
	rest, found := strings.CutPrefix(uri, "data:")
	if !found {
		return "", "", false
	}
	meta, b64, found := strings.Cut(rest, ",")
	if !found || !strings.Contains(meta, ";base64") {
		return "", "", false
	}
	mt, _, _ := strings.Cut(meta, ";")
	return defaultMediaType(mt), b64, true
}

func defaultMediaType(mt string) string {
	if strings.TrimSpace(mt) == "" {
		return "image/png"
	}
	return mt
}

func defaultJSONArgs(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	return raw
}

func unmarshalJSONObjectArgs(raw string) map[string]any {
	var obj map[string]any
	if json.Unmarshal([]byte(defaultJSONArgs(raw)), &obj) != nil || obj == nil {
		return map[string]any{}
	}
	return obj
}

func defaultJSONSchema(m map[string]any) map[string]any {
	if len(m) == 0 {
		return map[string]any{"type": "object", "properties": map[string]any{}}
	}
	return m
}

func defaultRespID(id, prefix string) string {
	if strings.TrimSpace(id) != "" {
		return id
	}
	return prefix + "tea_ai"
}

func joinSystemParts(parts []SystemPart) string {
	var sb strings.Builder
	for _, p := range parts {
		if strings.TrimSpace(p.Text) == "" {
			continue
		}
		if sb.Len() > 0 {
			sb.WriteString("\n\n")
		}
		sb.WriteString(p.Text)
	}
	return sb.String()
}

func hasTruthyError(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.TrimSpace(x) != ""
	default:
		return true
	}
}

func extractErrorMessage(ev map[string]any) string {
	if em, ok := ev["error"].(map[string]any); ok {
		if msg := strVal(em["message"]); msg != "" {
			return msg
		}
	}
	if resp, ok := ev["response"].(map[string]any); ok {
		if em, ok := resp["error"].(map[string]any); ok {
			if msg := strVal(em["message"]); msg != "" {
				return msg
			}
		}
	}
	return firstNonEmptyStr(strVal(ev["message"]), "upstream error")
}
