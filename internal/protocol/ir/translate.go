package ir

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type protocolCodec struct {
	parseRequest        func(body []byte, model string, geminiStream bool) (*Request, error)
	buildRequest        func(req *Request) ([]byte, error)
	decodeResponse      func(body []byte, model string) (*Response, error)
	encodeResponse      func(res *Response) ([]byte, error)
	newStreamDecoder    func(model string) streamDecoder
	newStreamEncoder    func(model string) streamEncoder
	applyNativeThinking func(root map[string]any, spec *ThinkingSpec)
}

var protocolCodecs = map[Protocol]protocolCodec{
	ProtoOpenAIChat: {
		parseRequest:        func(body []byte, _ string, _ bool) (*Request, error) { return parseOpenAIChatRequest(body) },
		buildRequest:        buildOpenAIChatRequest,
		decodeResponse:      func(body []byte, _ string) (*Response, error) { return decodeOpenAIChatResponse(body) },
		encodeResponse:      encodeOpenAIChatResponse,
		newStreamDecoder:    func(_ string) streamDecoder { return &openAIChatStreamDecoder{} },
		newStreamEncoder:    func(model string) streamEncoder { return newOpenAIChatStreamEncoder(model) },
		applyNativeThinking: applyThinkingOpenAIChat,
	},
	ProtoOpenAIResponses: {
		parseRequest:        func(body []byte, _ string, _ bool) (*Request, error) { return parseOpenAIResponsesRequest(body) },
		buildRequest:        buildOpenAIResponsesRequest,
		decodeResponse:      func(body []byte, _ string) (*Response, error) { return decodeOpenAIResponsesResponse(body) },
		encodeResponse:      encodeOpenAIResponsesResponse,
		newStreamDecoder:    func(_ string) streamDecoder { return &openAIResponsesStreamDecoder{} },
		newStreamEncoder:    func(model string) streamEncoder { return newOpenAIResponsesStreamEncoder(model) },
		applyNativeThinking: applyThinkingOpenAIResponses,
	},
	ProtoAnthropicMessages: {
		parseRequest:        func(body []byte, _ string, _ bool) (*Request, error) { return parseAnthropicRequest(body) },
		buildRequest:        buildAnthropicRequest,
		decodeResponse:      func(body []byte, _ string) (*Response, error) { return decodeAnthropicResponse(body) },
		encodeResponse:      encodeAnthropicResponse,
		newStreamDecoder:    func(_ string) streamDecoder { return newAnthropicStreamDecoder() },
		newStreamEncoder:    func(model string) streamEncoder { return newAnthropicStreamEncoder(model) },
		applyNativeThinking: applyThinkingAnthropic,
	},
	ProtoGemini: {
		parseRequest:        parseGeminiRequest,
		buildRequest:        buildGeminiRequest,
		decodeResponse:      decodeGeminiResponse,
		encodeResponse:      encodeGeminiResponse,
		newStreamDecoder:    func(model string) streamDecoder { return &geminiStreamDecoder{model: model} },
		newStreamEncoder:    func(model string) streamEncoder { return newGeminiStreamEncoder(model) },
		applyNativeThinking: applyThinkingGemini,
	},
}

func lookupCodec(proto Protocol, role string) (protocolCodec, error) {
	c, ok := protocolCodecs[proto]
	if !ok {
		return protocolCodec{}, fmt.Errorf("unsupported %s protocol %q", role, proto)
	}
	return c, nil
}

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
	c, err := lookupCodec(proto, "source")
	if err != nil {
		return nil, err
	}
	return c.parseRequest(body, model, geminiStream)
}

func buildRequest(proto Protocol, req *Request) ([]byte, error) {
	c, err := lookupCodec(proto, "target")
	if err != nil {
		return nil, err
	}
	return c.buildRequest(req)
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
	c, err := lookupCodec(proto, "upstream")
	if err != nil {
		return nil, err
	}
	return c.decodeResponse(body, model)
}

func encodeResponse(proto Protocol, res *Response) ([]byte, error) {
	c, err := lookupCodec(proto, "client")
	if err != nil {
		return nil, err
	}
	return c.encodeResponse(res)
}

type streamDecoder interface {
	DecodeEvent(ev map[string]any) []StreamEvent
}

type streamDecoderFlusher interface {
	FlushEvents() []StreamEvent
}

type streamEncoder interface {
	Encode(ev StreamEvent) [][]byte
	Flush() [][]byte
}

type streamState uint8

const (
	streamStateStreaming streamState = iota
	streamStateDone
	streamStateErrored
)

// StreamTranslator incrementally translates SSE `data:` JSON payloads from
// upstream protocol `from` to client protocol `to` via star-IR events, owning
// the full stream lifecycle ({Streaming, Done, Errored}) and usage reconciliation.
type StreamTranslator struct {
	dec             streamDecoder
	enc             streamEncoder
	state           streamState
	usageAcc        usageAccumulator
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
	c, err := lookupCodec(proto, "stream source")
	if err != nil {
		return nil, err
	}
	return c.newStreamDecoder(model), nil
}

func newEncoder(proto Protocol, model string) (streamEncoder, error) {
	c, err := lookupCodec(proto, "stream target")
	if err != nil {
		return nil, err
	}
	return c.newStreamEncoder(model), nil
}

// Feed translates one upstream SSE data payload into client SSE frames and
// reports whether this payload carried substantive output or an inline error.
func (t *StreamTranslator) Feed(payload []byte) FeedResult {
	if t.state != streamStateStreaming {
		return FeedResult{}
	}
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return FeedResult{}
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		return t.finishOnDone()
	}
	var evMap map[string]any
	if json.Unmarshal(trimmed, &evMap) != nil || evMap == nil {
		return FeedResult{}
	}
	if isInlineStreamError(evMap) {
		return t.emitInlineError(evMap)
	}
	return t.applyEvents(t.dec.DecodeEvent(evMap))
}

// FeedData translates one upstream SSE data payload into 0..N client SSE frames
// and reports whether this payload carried substantive model output.
func (t *StreamTranslator) FeedData(payload []byte) ([][]byte, bool) {
	res := t.Feed(payload)
	return res.Frames, res.Substantive
}

// Flush emits deferred decoder events and final closing frames on clean EOF.
// Repeated calls or calls after Done/Errored are safe no-ops returning nil.
func (t *StreamTranslator) Flush() [][]byte {
	if t.state != streamStateStreaming {
		return nil
	}
	return t.finishOnDone().Frames
}

func (t *StreamTranslator) emitInlineError(evMap map[string]any) FeedResult {
	ev := StreamEvent{
		Type:         EventError,
		ErrorType:    "upstream_error",
		ErrorMessage: extractErrorMessage(evMap),
	}
	t.inlineErrorSeen = true
	t.state = streamStateErrored
	return FeedResult{
		Frames:      t.enc.Encode(ev),
		InlineError: true,
	}
}

func (t *StreamTranslator) finishOnDone() FeedResult {
	var res FeedResult
	if fl, ok := t.dec.(streamDecoderFlusher); ok {
		res = t.applyEvents(fl.FlushEvents())
	}
	res.Frames = append(res.Frames, t.enc.Flush()...)
	if t.state == streamStateStreaming {
		t.state = streamStateDone
	}
	return res
}

func (t *StreamTranslator) applyEvents(events []StreamEvent) FeedResult {
	var res FeedResult
	for _, ev := range events {
		if t.state != streamStateStreaming {
			break
		}
		t.recordEvent(&ev, &res)
		res.Frames = append(res.Frames, t.enc.Encode(ev)...)
	}
	return res
}

func (t *StreamTranslator) recordEvent(ev *StreamEvent, res *FeedResult) {
	switch ev.Type {
	case EventUsage:
		t.recordUsage(ev)
	case EventError:
		t.inlineErrorSeen = true
		t.state = streamStateErrored
		res.InlineError = true
	case EventDone:
		t.state = streamStateDone
	default:
		if isSubstantiveEvent(ev.Type) {
			res.Substantive = true
			t.substantiveSeen = true
		}
	}
}

func (t *StreamTranslator) recordUsage(ev *StreamEvent) {
	var u Usage
	switch {
	case ev.rawUsage != nil:
		u = t.usageAcc.observe(*ev.rawUsage)
	case ev.Usage != nil:
		u = t.usageAcc.observe(usageObservation{
			hasDirectInput: true,
			directInput:    ev.Usage.InputTokens,
			outputTokens:   ev.Usage.OutputTokens,
			cacheRead:      ev.Usage.CacheReadTokens,
			cacheWrite:     ev.Usage.CacheWriteTokens,
			reasoning:      ev.Usage.ReasoningTokens,
		})
	default:
		return
	}
	t.usage = u
	ev.Usage = &u
}

func (t *StreamTranslator) Usage() Usage          { return t.usage }
func (t *StreamTranslator) InlineError() bool     { return t.inlineErrorSeen }
func (t *StreamTranslator) SubstantiveSeen() bool { return t.substantiveSeen }
