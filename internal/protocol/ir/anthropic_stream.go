package ir

import (
	"bytes"
	"encoding/json"
	"fmt"
)

func decodeAnthropicResponse(body []byte) (*Response, error) {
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

func encodeAnthropicResponse(res *Response) ([]byte, error) {
	blocks := buildAnthropicBlocks(res.Parts, false)
	if len(blocks) == 0 {
		blocks = []any{map[string]any{"type": "text", "text": ""}}
	}
	return json.Marshal(map[string]any{
		"id":            defaultRespID(res.ID, "msg_"),
		"type":          "message",
		"role":          "assistant",
		"model":         res.Model,
		"content":       blocks,
		"stop_reason":   normalizeAnthropicStop(res.StopReason),
		"stop_sequence": nil,
		"usage":         encodeAnthropicUsage(res.Usage),
	})
}

func decodeAnthropicUsageObs(raw any) (usageObservation, bool) {
	u, ok := raw.(map[string]any)
	if !ok {
		return usageObservation{}, false
	}
	return usageObservation{
		hasDirectInput: true,
		directInput:    int64(intFromAny(u["input_tokens"])),
		outputTokens:   int64(intFromAny(u["output_tokens"])),
		cacheRead:      int64(intFromAny(u["cache_read_input_tokens"])),
		cacheWrite:     int64(intFromAny(u["cache_creation_input_tokens"])),
	}, true
}

func decodeAnthropicUsage(raw any) Usage {
	if obs, ok := decodeAnthropicUsageObs(raw); ok {
		return obs.toUsage()
	}
	return Usage{}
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

type anthropicStreamDecoder struct {
	toolIdx     int
	blockToTool map[int]int
}

func newAnthropicStreamDecoder() *anthropicStreamDecoder {
	return &anthropicStreamDecoder{blockToTool: make(map[int]int)}
}

func (d *anthropicStreamDecoder) DecodeEvent(ev map[string]any) []StreamEvent {
	switch strVal(ev["type"]) {
	case "message_start":
		return d.decodeMessageStart(ev)
	case "content_block_start":
		return d.decodeBlockStart(ev)
	case "content_block_delta":
		return d.decodeBlockDelta(ev)
	case "message_delta":
		return d.decodeMessageDelta(ev)
	default:
		return nil
	}
}

func (d *anthropicStreamDecoder) decodeMessageStart(ev map[string]any) []StreamEvent {
	msg, _ := ev["message"].(map[string]any)
	out := []StreamEvent{{Type: EventStart, ID: strVal(msg["id"]), Model: strVal(msg["model"])}}
	if msg != nil {
		if obs, ok := decodeAnthropicUsageObs(msg["usage"]); ok {
			out = append(out, newUsageEvent(obs))
		}
	}
	return out
}

func (d *anthropicStreamDecoder) decodeBlockStart(ev map[string]any) []StreamEvent {
	cb, ok := ev["content_block"].(map[string]any)
	if !ok || strVal(cb["type"]) != "tool_use" {
		return nil
	}
	tIdx := d.toolIdx
	d.toolIdx++
	d.blockToTool[intFromAny(ev["index"])] = tIdx
	return []StreamEvent{{
		Type:     EventToolStart,
		Index:    tIdx,
		ToolID:   DecodeToolID(strVal(cb["id"])),
		ToolName: strVal(cb["name"]),
	}}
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
	if obs, ok := decodeAnthropicUsageObs(ev["usage"]); ok {
		out = append(out, newUsageEvent(obs))
	}
	delta, _ := ev["delta"].(map[string]any)
	if sr := strVal(delta["stop_reason"]); sr != "" {
		out = append(out, StreamEvent{Type: EventDone, StopReason: normalizeAnthropicStop(sr)})
	}
	return out
}

type anthropicToolBuf struct {
	id      string
	name    string
	args    bytes.Buffer
	emitted bool
}

type anthropicStreamEncoder struct {
	id            string
	model         string
	started       bool
	done          bool
	blockIdx      int
	openKind      string // "" | "thinking" | "text" | "tool"
	activeToolIdx int
	toolOrder     []int
	tools         map[int]*anthropicToolBuf
	usage         Usage
	stopReason    string
}

func newAnthropicStreamEncoder(model string) *anthropicStreamEncoder {
	return &anthropicStreamEncoder{
		id:            defaultRespID("", "msg_"),
		model:         model,
		activeToolIdx: -1,
		tools:         make(map[int]*anthropicToolBuf),
	}
}

func (e *anthropicStreamEncoder) Encode(ev StreamEvent) [][]byte {
	if e.done {
		return nil
	}
	switch ev.Type {
	case EventStart:
		return e.encodeStart(ev)
	case EventThinkingDelta, EventThinkingSig, EventTextDelta:
		return e.encodeContentDelta(ev)
	case EventToolStart, EventToolDelta:
		return e.encodeToolEvent(ev)
	case EventUsage:
		if ev.Usage != nil {
			e.usage = *ev.Usage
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
	return [][]byte{anthropicBlockDelta(e.blockIdx, map[string]any{"type": "signature_delta", "signature": ev.Signature})}
}

func (e *anthropicStreamEncoder) encodeToolEvent(ev StreamEvent) [][]byte {
	if ev.Type == EventToolStart {
		return e.encodeToolStart(ev)
	}
	if e.openKind == "tool" && ev.Index == e.activeToolIdx {
		return [][]byte{anthropicBlockDelta(e.blockIdx, map[string]any{"type": "input_json_delta", "partial_json": ev.ToolArgsDelta})}
	}
	if tb := e.tools[ev.Index]; tb != nil && !tb.emitted {
		tb.args.WriteString(ev.ToolArgsDelta)
	}
	return nil
}

func (e *anthropicStreamEncoder) encodeToolStart(ev StreamEvent) [][]byte {
	if e.tools[ev.Index] != nil {
		return nil
	}
	if e.openKind == "tool" {
		e.tools[ev.Index] = &anthropicToolBuf{id: ev.ToolID, name: ev.ToolName}
		e.toolOrder = append(e.toolOrder, ev.Index)
		return nil
	}
	out := e.ensureMessageStart()
	out = append(out, e.closeOpenBlock()...)
	e.openKind = "tool"
	e.activeToolIdx = ev.Index
	e.tools[ev.Index] = &anthropicToolBuf{id: ev.ToolID, name: ev.ToolName, emitted: true}
	return append(out, anthropicToolStartFrame(e.blockIdx, ev.ToolID, ev.ToolName))
}

func (e *anthropicStreamEncoder) flushPendingTools() [][]byte {
	if len(e.toolOrder) == 0 {
		return nil
	}
	var out [][]byte
	for _, idx := range e.toolOrder {
		tb := e.tools[idx]
		if tb == nil || tb.emitted {
			continue
		}
		tb.emitted = true
		out = append(out, anthropicToolStartFrame(e.blockIdx, tb.id, tb.name))
		if tb.args.Len() > 0 {
			out = append(out, anthropicBlockDelta(e.blockIdx, map[string]any{"type": "input_json_delta", "partial_json": tb.args.String()}))
		}
		out = append(out, sseNamedFrame("content_block_stop", map[string]any{"type": "content_block_stop", "index": e.blockIdx}))
		e.blockIdx++
	}
	e.toolOrder = nil
	return out
}

func anthropicToolStartFrame(blockIdx int, id, name string) []byte {
	return sseNamedFrame("content_block_start", map[string]any{
		"type": "content_block_start", "index": blockIdx,
		"content_block": map[string]any{
			"type": "tool_use", "id": EncodeToolID(id, maxSafeToolID),
			"name": name, "input": map[string]any{},
		},
	})
}

func anthropicBlockDelta(blockIdx int, delta map[string]any) []byte {
	return sseNamedFrame("content_block_delta", map[string]any{
		"type": "content_block_delta", "index": blockIdx, "delta": delta,
	})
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
	out := [][]byte{sseNamedFrame("content_block_stop", map[string]any{"type": "content_block_stop", "index": e.blockIdx})}
	e.blockIdx++
	e.openKind = ""
	e.activeToolIdx = -1
	return out
}

func (e *anthropicStreamEncoder) openBlock(kind string, block map[string]any) [][]byte {
	out := e.ensureMessageStart()
	if e.openKind != kind {
		out = append(out, e.closeOpenBlock()...)
		e.openKind = kind
		out = append(out, sseNamedFrame("content_block_start", map[string]any{
			"type": "content_block_start", "index": e.blockIdx, "content_block": block,
		}))
	}
	return out
}

func (e *anthropicStreamEncoder) encodeThinkingDelta(txt string) [][]byte {
	out := e.openBlock("thinking", map[string]any{"type": "thinking", "thinking": "", "signature": ""})
	return append(out, anthropicBlockDelta(e.blockIdx, map[string]any{"type": "thinking_delta", "thinking": txt}))
}

func (e *anthropicStreamEncoder) encodeTextDelta(txt string) [][]byte {
	out := e.openBlock("text", map[string]any{"type": "text", "text": ""})
	return append(out, anthropicBlockDelta(e.blockIdx, map[string]any{"type": "text_delta", "text": txt}))
}

func (e *anthropicStreamEncoder) finish() [][]byte {
	if e.done {
		return nil
	}
	e.done = true
	out := e.ensureMessageStart()
	out = append(out, e.closeOpenBlock()...)
	out = append(out, e.flushPendingTools()...)
	out = append(out, sseNamedFrame("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": normalizeAnthropicStop(e.stopReason), "stop_sequence": nil},
		"usage": encodeAnthropicUsage(e.usage),
	}))
	return append(out, sseNamedFrame("message_stop", map[string]any{"type": "message_stop"}))
}
