package ir

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// DecodeAnthropicResponse decodes a non-streaming Anthropic Messages response into star IR.
func DecodeAnthropicResponse(body []byte) (*Response, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode anthropic response: %w", err)
	}
	res := &Response{
		ID:         strVal(raw["id"]),
		Model:      strVal(raw["model"]),
		StopReason: normalizeAnthropicStop(strVal(raw["stop_reason"])),
		Usage:      decodeAnthropicUsage(raw["usage"]),
	}
	if blocks, ok := raw["content"].([]any); ok {
		for _, b := range blocks {
			if bm, ok := b.(map[string]any); ok {
				if p, ok := parseAnthropicBlock(bm); ok {
					res.Parts = append(res.Parts, p)
				}
			}
		}
	}
	return res, nil
}

// EncodeAnthropicResponse encodes star IR Response into Anthropic Messages JSON.
func EncodeAnthropicResponse(res *Response) ([]byte, error) {
	blocks := buildAnthropicBlocks(res.Parts, false)
	if len(blocks) == 0 {
		blocks = []any{map[string]any{"type": "text", "text": ""}}
	}
	out := map[string]any{
		"id":            defaultRespID(res.ID, "msg_"),
		"type":          "message",
		"role":          "assistant",
		"model":         res.Model,
		"content":       blocks,
		"stop_reason":   anthropicStopReason(res.StopReason),
		"stop_sequence": nil,
		"usage":         encodeAnthropicUsage(res.Usage),
	}
	return json.Marshal(out)
}

func decodeAnthropicUsage(raw any) Usage {
	u, ok := raw.(map[string]any)
	if !ok {
		return Usage{}
	}
	return Usage{
		InputTokens:      int64(intFromAny(u["input_tokens"])),
		OutputTokens:     int64(intFromAny(u["output_tokens"])),
		CacheReadTokens:  int64(intFromAny(u["cache_read_input_tokens"])),
		CacheWriteTokens: int64(intFromAny(u["cache_creation_input_tokens"])),
	}
}

func encodeAnthropicUsage(u Usage) map[string]any {
	out := map[string]any{"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens}
	if u.CacheReadTokens > 0 {
		out["cache_read_input_tokens"] = u.CacheReadTokens
	}
	if u.CacheWriteTokens > 0 {
		out["cache_creation_input_tokens"] = u.CacheWriteTokens
	}
	return out
}

func normalizeAnthropicStop(s string) string {
	if s == "tool_use" || s == "max_tokens" {
		return s
	}
	return "end_turn"
}

func anthropicStopReason(stop string) string {
	if stop == "tool_use" || stop == "max_tokens" {
		return stop
	}
	return "end_turn"
}

type anthropicStreamDecoder struct {
	toolIdx     int
	blockToTool map[int]int
	usage       Usage
}

func newAnthropicStreamDecoder() *anthropicStreamDecoder {
	return &anthropicStreamDecoder{blockToTool: make(map[int]int)}
}

func (d *anthropicStreamDecoder) DecodeData(payload []byte) []StreamEvent {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return nil
	}
	var ev map[string]any
	if json.Unmarshal(trimmed, &ev) != nil {
		return nil
	}
	switch strVal(ev["type"]) {
	case "message_start":
		return d.decodeMessageStart(ev)
	case "content_block_start":
		return d.decodeBlockStart(ev)
	case "content_block_delta":
		return d.decodeBlockDelta(ev)
	case "message_delta":
		return d.decodeMessageDelta(ev)
	case "error":
		return []StreamEvent{{Type: EventError, ErrorType: "upstream_error", ErrorMessage: extractErrorMessage(ev)}}
	default:
		return nil
	}
}

func (d *anthropicStreamDecoder) decodeMessageStart(ev map[string]any) []StreamEvent {
	msg, _ := ev["message"].(map[string]any)
	out := []StreamEvent{{Type: EventStart, ID: strVal(msg["id"]), Model: strVal(msg["model"])}}
	if msg != nil && msg["usage"] != nil {
		u := decodeAnthropicUsage(msg["usage"])
		d.usage = u
		out = append(out, StreamEvent{Type: EventUsage, Usage: &u})
	}
	return out
}

func (d *anthropicStreamDecoder) decodeBlockStart(ev map[string]any) []StreamEvent {
	cb, ok := ev["content_block"].(map[string]any)
	if !ok {
		return nil
	}
	if strVal(cb["type"]) == "tool_use" {
		blockIdx := intFromAny(ev["index"])
		tIdx := d.toolIdx
		d.toolIdx++
		d.blockToTool[blockIdx] = tIdx
		return []StreamEvent{{
			Type:     EventToolStart,
			Index:    tIdx,
			ToolID:   DecodeToolID(strVal(cb["id"])),
			ToolName: strVal(cb["name"]),
		}}
	}
	return nil
}

func (d *anthropicStreamDecoder) decodeBlockDelta(ev map[string]any) []StreamEvent {
	delta, ok := ev["delta"].(map[string]any)
	if !ok {
		return nil
	}
	switch strVal(delta["type"]) {
	case "text_delta":
		if txt := strVal(delta["text"]); txt != "" {
			return []StreamEvent{{Type: EventTextDelta, Text: txt}}
		}
	case "thinking_delta":
		if txt := strVal(delta["thinking"]); txt != "" {
			return []StreamEvent{{Type: EventThinkingDelta, Text: txt, Issuer: "anthropic"}}
		}
	case "signature_delta":
		if sig := strVal(delta["signature"]); sig != "" {
			return []StreamEvent{{Type: EventThinkingSig, Signature: sig, Issuer: "anthropic"}}
		}
	case "input_json_delta":
		if part := strVal(delta["partial_json"]); part != "" {
			tIdx := d.blockToTool[intFromAny(ev["index"])]
			return []StreamEvent{{Type: EventToolDelta, Index: tIdx, ToolArgsDelta: part}}
		}
	}
	return nil
}

func (d *anthropicStreamDecoder) decodeMessageDelta(ev map[string]any) []StreamEvent {
	var out []StreamEvent
	if ev["usage"] != nil {
		u := decodeAnthropicUsage(ev["usage"])
		if u.InputTokens == 0 {
			u.InputTokens = d.usage.InputTokens
		}
		if u.CacheReadTokens == 0 {
			u.CacheReadTokens = d.usage.CacheReadTokens
		}
		if u.CacheWriteTokens == 0 {
			u.CacheWriteTokens = d.usage.CacheWriteTokens
		}
		d.usage = u
		out = append(out, StreamEvent{Type: EventUsage, Usage: &u})
	}
	delta, _ := ev["delta"].(map[string]any)
	if sr := strVal(delta["stop_reason"]); sr != "" {
		out = append(out, StreamEvent{Type: EventDone, StopReason: normalizeAnthropicStop(sr)})
	}
	return out
}

type anthropicStreamEncoder struct {
	id         string
	model      string
	started    bool
	done       bool
	blockIdx   int
	openKind   string // "" | "thinking" | "text" | "tool"
	usage      Usage
	stopReason string
}

func newAnthropicStreamEncoder(model string) *anthropicStreamEncoder {
	return &anthropicStreamEncoder{id: defaultRespID("", "msg_"), model: model}
}

func (e *anthropicStreamEncoder) Encode(ev StreamEvent) [][]byte {
	switch ev.Type {
	case EventStart:
		return e.encodeStart(ev)
	case EventThinkingDelta, EventThinkingSig, EventTextDelta:
		return e.encodeContentDelta(ev)
	case EventToolStart, EventToolDelta:
		return e.encodeToolEvent(ev)
	case EventUsage:
		if ev.Usage != nil {
			e.usage = mergeUsage(e.usage, *ev.Usage)
		}
		return nil
	case EventDone:
		e.stopReason = ev.StopReason
		return e.finish()
	case EventError:
		e.done = true
		return [][]byte{sseNamedFrame("error", map[string]any{"type": "error", "error": map[string]any{"type": ev.ErrorType, "message": ev.ErrorMessage}})}
	default:
		return nil
	}
}

func (e *anthropicStreamEncoder) encodeStart(ev StreamEvent) [][]byte {
	if ev.ID != "" {
		e.id = ev.ID
	}
	if ev.Model != "" {
		e.model = ev.Model
	}
	return e.ensureMessageStart()
}

func (e *anthropicStreamEncoder) encodeContentDelta(ev StreamEvent) [][]byte {
	if ev.Type == EventThinkingDelta {
		return e.encodeThinkingDelta(ev.Text)
	}
	if ev.Type == EventTextDelta {
		return e.encodeTextDelta(ev.Text)
	}
	if e.openKind != "thinking" || (ev.Issuer != "" && ev.Issuer != "anthropic") {
		return nil
	}
	return [][]byte{sseNamedFrame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": e.blockIdx,
		"delta": map[string]any{"type": "signature_delta", "signature": ev.Signature},
	})}
}

func (e *anthropicStreamEncoder) encodeToolEvent(ev StreamEvent) [][]byte {
	if ev.Type == EventToolStart {
		return e.encodeToolStart(ev)
	}
	if e.openKind != "tool" {
		return nil
	}
	return [][]byte{sseNamedFrame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": e.blockIdx,
		"delta": map[string]any{"type": "input_json_delta", "partial_json": ev.ToolArgsDelta},
	})}
}

func (e *anthropicStreamEncoder) Flush() [][]byte {
	if e.done {
		return nil
	}
	return e.finish()
}

func (e *anthropicStreamEncoder) ensureMessageStart() [][]byte {
	if e.started {
		return nil
	}
	e.started = true
	return [][]byte{sseNamedFrame("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": e.id, "type": "message", "role": "assistant",
			"model": e.model, "content": []any{}, "stop_reason": nil,
			"usage": map[string]any{"input_tokens": e.usage.InputTokens, "output_tokens": 0},
		},
	})}
}

func (e *anthropicStreamEncoder) closeOpenBlock() [][]byte {
	if e.openKind == "" {
		return nil
	}
	frame := sseNamedFrame("content_block_stop", map[string]any{"type": "content_block_stop", "index": e.blockIdx})
	e.blockIdx++
	e.openKind = ""
	return [][]byte{frame}
}

func (e *anthropicStreamEncoder) encodeThinkingDelta(txt string) [][]byte {
	out := e.ensureMessageStart()
	if e.openKind != "thinking" {
		out = append(out, e.closeOpenBlock()...)
		e.openKind = "thinking"
		out = append(out, sseNamedFrame("content_block_start", map[string]any{
			"type": "content_block_start", "index": e.blockIdx,
			"content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""},
		}))
	}
	out = append(out, sseNamedFrame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": e.blockIdx,
		"delta": map[string]any{"type": "thinking_delta", "thinking": txt},
	}))
	return out
}

func (e *anthropicStreamEncoder) encodeTextDelta(txt string) [][]byte {
	out := e.ensureMessageStart()
	if e.openKind != "text" {
		out = append(out, e.closeOpenBlock()...)
		e.openKind = "text"
		out = append(out, sseNamedFrame("content_block_start", map[string]any{
			"type": "content_block_start", "index": e.blockIdx,
			"content_block": map[string]any{"type": "text", "text": ""},
		}))
	}
	out = append(out, sseNamedFrame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": e.blockIdx,
		"delta": map[string]any{"type": "text_delta", "text": txt},
	}))
	return out
}

func (e *anthropicStreamEncoder) encodeToolStart(ev StreamEvent) [][]byte {
	out := e.ensureMessageStart()
	out = append(out, e.closeOpenBlock()...)
	e.openKind = "tool"
	out = append(out, sseNamedFrame("content_block_start", map[string]any{
		"type": "content_block_start", "index": e.blockIdx,
		"content_block": map[string]any{
			"type": "tool_use", "id": EncodeToolID(ev.ToolID, maxSafeToolID),
			"name": ev.ToolName, "input": map[string]any{},
		},
	}))
	return out
}

func (e *anthropicStreamEncoder) finish() [][]byte {
	if e.done {
		return nil
	}
	e.done = true
	out := e.ensureMessageStart()
	out = append(out, e.closeOpenBlock()...)
	out = append(out, sseNamedFrame("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": anthropicStopReason(e.stopReason), "stop_sequence": nil},
		"usage": encodeAnthropicUsage(e.usage),
	}))
	out = append(out, sseNamedFrame("message_stop", map[string]any{"type": "message_stop"}))
	return out
}
