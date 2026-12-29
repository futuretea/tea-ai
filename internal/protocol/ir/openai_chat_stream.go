package ir

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// DecodeOpenAIChatResponse decodes a non-streaming OpenAI Chat response into star IR.
func DecodeOpenAIChatResponse(body []byte) (*Response, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode openai chat response: %w", err)
	}
	res := &Response{ID: strVal(raw["id"]), Model: strVal(raw["model"]), Usage: decodeOpenAIChatUsage(raw["usage"])}
	if choices, ok := raw["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			res.StopReason = normalizeOpenAIStop(strVal(c0["finish_reason"]))
			if msg, ok := c0["message"].(map[string]any); ok {
				res.Parts = convertOpenAIChatMessage("assistant", msg).Parts
			}
		}
	}
	return res, nil
}

// EncodeOpenAIChatResponse encodes star IR Response into OpenAI Chat Completions JSON.
func EncodeOpenAIChatResponse(res *Response) ([]byte, error) {
	built := buildOpenAIChatMessages(Message{Role: "assistant", Parts: res.Parts})
	msg := map[string]any{"role": "assistant", "content": ""}
	if len(built) > 0 {
		if m, ok := built[0].(map[string]any); ok {
			msg = m
		}
	}
	return json.Marshal(map[string]any{
		"id":      defaultRespID(res.ID, "chatcmpl-"),
		"object":  "chat.completion",
		"model":   res.Model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": openAIFinishReason(res.StopReason)}},
		"usage":   encodeOpenAIChatUsage(res.Usage),
	})
}

func decodeOpenAIChatUsage(raw any) Usage {
	u, ok := raw.(map[string]any)
	if !ok {
		return Usage{}
	}
	prompt := int64(intFromAny(u["prompt_tokens"]))
	comp := int64(intFromAny(u["completion_tokens"]))
	var cached, reasoning int64
	if pd, ok := u["prompt_tokens_details"].(map[string]any); ok {
		cached = int64(intFromAny(pd["cached_tokens"]))
	}
	if cd, ok := u["completion_tokens_details"].(map[string]any); ok {
		reasoning = int64(intFromAny(cd["reasoning_tokens"]))
	}
	inDirect := max(prompt-cached, 0)
	return Usage{InputTokens: inDirect, OutputTokens: comp, CacheReadTokens: cached, ReasoningTokens: reasoning}
}

func encodeOpenAIChatUsage(u Usage) map[string]any {
	promptTotal := u.InputTokens + u.CacheReadTokens
	out := map[string]any{"prompt_tokens": promptTotal, "completion_tokens": u.OutputTokens, "total_tokens": promptTotal + u.OutputTokens}
	if u.CacheReadTokens > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": u.CacheReadTokens}
	}
	if u.ReasoningTokens > 0 {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": u.ReasoningTokens}
	}
	return out
}

func normalizeOpenAIStop(reason string) string {
	switch reason {
	case "tool_calls", "function_call":
		return "tool_use"
	case "length":
		return "max_tokens"
	case "content_filter":
		return "content_filter"
	default:
		return "end_turn"
	}
}

func openAIFinishReason(stop string) string {
	switch stop {
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	case "content_filter":
		return "content_filter"
	default:
		return "stop"
	}
}

type openAIChatStreamDecoder struct {
	started      bool
	doneSent     bool
	pendingSR    string
	id           string
	model        string
	startedTools map[int]bool
}

func (d *openAIChatStreamDecoder) DecodeData(payload []byte) []StreamEvent {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return nil
	}
	if bytes.Equal(trimmed, []byte("[DONE]")) {
		return d.FlushEvents()
	}
	var chunk map[string]any
	if json.Unmarshal(trimmed, &chunk) != nil {
		return nil
	}
	if isInlineStreamError(chunk) {
		return []StreamEvent{{Type: EventError, ErrorType: "upstream_error", ErrorMessage: extractErrorMessage(chunk)}}
	}
	var events []StreamEvent
	if !d.started {
		d.started = true
		d.id = strVal(chunk["id"])
		d.model = strVal(chunk["model"])
		events = append(events, StreamEvent{Type: EventStart, ID: d.id, Model: d.model})
	}
	if chunk["usage"] != nil {
		u := decodeOpenAIChatUsage(chunk["usage"])
		events = append(events, StreamEvent{Type: EventUsage, Usage: &u})
	}
	if choices, ok := chunk["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			events = append(events, d.decodeDelta(c0)...)
		}
	}
	return events
}

func (d *openAIChatStreamDecoder) FlushEvents() []StreamEvent {
	if d.doneSent || d.pendingSR == "" {
		return nil
	}
	d.doneSent = true
	return []StreamEvent{{Type: EventDone, StopReason: d.pendingSR}}
}

func (d *openAIChatStreamDecoder) decodeDelta(c0 map[string]any) []StreamEvent {
	var events []StreamEvent
	if delta, ok := c0["delta"].(map[string]any); ok {
		if rc := firstNonEmptyStr(strVal(delta["reasoning_content"]), strVal(delta["reasoning"])); rc != "" {
			events = append(events, StreamEvent{Type: EventThinkingDelta, Text: rc, Issuer: "openai"})
		}
		if txt := strVal(delta["content"]); txt != "" {
			events = append(events, StreamEvent{Type: EventTextDelta, Text: txt})
		}
		if tcs, ok := delta["tool_calls"].([]any); ok {
			for _, item := range tcs {
				events = append(events, d.decodeToolDelta(item)...)
			}
		}
	}
	if fr := strVal(c0["finish_reason"]); fr != "" {
		// Defer EventDone until [DONE] or EOF so trailing include_usage chunks are captured first.
		d.pendingSR = normalizeOpenAIStop(fr)
	}
	return events
}

func (d *openAIChatStreamDecoder) decodeToolDelta(raw any) []StreamEvent {
	tc, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	idx := intFromAny(tc["index"])
	fn, _ := tc["function"].(map[string]any)
	var out []StreamEvent
	if !d.startedTools[idx] {
		if id := strVal(tc["id"]); id != "" || strVal(fn["name"]) != "" {
			if d.startedTools == nil {
				d.startedTools = make(map[int]bool)
			}
			d.startedTools[idx] = true
			out = append(out, StreamEvent{
				Type:     EventToolStart,
				Index:    idx,
				ToolID:   DecodeToolID(id),
				ToolName: strVal(fn["name"]),
			})
		}
	}
	if args := strVal(fn["arguments"]); args != "" {
		out = append(out, StreamEvent{
			Type:          EventToolDelta,
			Index:         idx,
			ToolArgsDelta: args,
		})
	}
	return out
}

type openAIChatStreamEncoder struct {
	id          string
	model       string
	sentRole    bool
	sentDone    bool
	usage       *Usage
	stopReason  string
	toolOrder   []int
	toolHasArgs map[int]bool
}

func newOpenAIChatStreamEncoder(model string) *openAIChatStreamEncoder {
	return &openAIChatStreamEncoder{
		id:          defaultRespID("", "chatcmpl-"),
		model:       model,
		toolHasArgs: make(map[int]bool),
	}
}

func (e *openAIChatStreamEncoder) Encode(ev StreamEvent) [][]byte {
	if e.sentDone {
		return nil
	}
	switch ev.Type {
	case EventStart:
		return e.encodeStart(ev)
	case EventThinkingDelta:
		return e.chunkWithDelta(map[string]any{"reasoning_content": ev.Text}, nil)
	case EventTextDelta:
		return e.chunkWithDelta(map[string]any{"content": ev.Text}, nil)
	case EventToolStart, EventToolDelta:
		return e.encodeToolEvent(ev)
	case EventUsage:
		mergeUsagePtr(&e.usage, ev.Usage)
		return nil
	case EventDone:
		e.stopReason = ev.StopReason
		return e.finish()
	case EventError:
		e.sentDone = true
		return [][]byte{sseDataFrame(map[string]any{"error": map[string]any{"type": ev.ErrorType, "message": ev.ErrorMessage}})}
	default:
		return nil
	}
}

func (e *openAIChatStreamEncoder) encodeStart(ev StreamEvent) [][]byte {
	if ev.ID != "" {
		e.id = ev.ID
	}
	if ev.Model != "" {
		e.model = ev.Model
	}
	return e.ensureRoleChunk()
}

func (e *openAIChatStreamEncoder) encodeToolEvent(ev StreamEvent) [][]byte {
	if ev.Type == EventToolStart {
		if _, seen := e.toolHasArgs[ev.Index]; !seen {
			e.toolOrder = append(e.toolOrder, ev.Index)
			e.toolHasArgs[ev.Index] = false
		}
		tc := map[string]any{
			"index": ev.Index, "id": EncodeToolID(ev.ToolID, maxOpenAIToolID),
			"type": "function", "function": map[string]any{"name": ev.ToolName, "arguments": ""},
		}
		return e.chunkWithDelta(map[string]any{"tool_calls": []any{tc}}, nil)
	}
	if strings.TrimSpace(ev.ToolArgsDelta) != "" {
		e.toolHasArgs[ev.Index] = true
	}
	tc := map[string]any{"index": ev.Index, "function": map[string]any{"arguments": ev.ToolArgsDelta}}
	return e.chunkWithDelta(map[string]any{"tool_calls": []any{tc}}, nil)
}

func (e *openAIChatStreamEncoder) Flush() [][]byte {
	if e.sentDone {
		return nil
	}
	return e.finish()
}

func (e *openAIChatStreamEncoder) ensureRoleChunk() [][]byte {
	if e.sentRole {
		return nil
	}
	e.sentRole = true
	return [][]byte{e.makeChunk(map[string]any{"role": "assistant", "content": ""}, nil, nil)}
}

func (e *openAIChatStreamEncoder) chunkWithDelta(delta map[string]any, finish any) [][]byte {
	var out [][]byte
	if !e.sentRole {
		e.sentRole = true
		delta["role"] = "assistant"
	}
	out = append(out, e.makeChunk(delta, finish, nil))
	return out
}

func (e *openAIChatStreamEncoder) finish() [][]byte {
	if e.sentDone {
		return nil
	}
	e.sentDone = true
	var out [][]byte
	for _, idx := range e.toolOrder {
		if !e.toolHasArgs[idx] {
			tc := map[string]any{"index": idx, "function": map[string]any{"arguments": "{}"}}
			out = append(out, e.chunkWithDelta(map[string]any{"tool_calls": []any{tc}}, nil)...)
		}
	}
	out = append(out, e.makeChunk(map[string]any{}, openAIFinishReason(e.stopReason), nil))
	if e.usage != nil {
		out = append(out, sseDataFrame(map[string]any{
			"id":      e.id,
			"object":  "chat.completion.chunk",
			"model":   e.model,
			"choices": []any{},
			"usage":   encodeOpenAIChatUsage(*e.usage),
		}))
	}
	out = append(out, []byte("data: [DONE]\n\n"))
	return out
}

func (e *openAIChatStreamEncoder) makeChunk(delta map[string]any, finish any, usage any) []byte {
	payload := map[string]any{
		"id":      e.id,
		"object":  "chat.completion.chunk",
		"model":   e.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	}
	if usage != nil {
		payload["usage"] = usage
	}
	return sseDataFrame(payload)
}

func sseDataFrame(payload any) []byte {
	raw, _ := json.Marshal(payload)
	return fmt.Appendf(nil, "data: %s\n\n", raw)
}

func sseNamedFrame(event string, payload any) []byte {
	raw, _ := json.Marshal(payload)
	return fmt.Appendf(nil, "event: %s\ndata: %s\n\n", event, raw)
}
