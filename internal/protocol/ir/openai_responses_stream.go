package ir

import (
	"bytes"
	"sort"
)

func decodeResponsesUsageObs(raw any) (usageObservation, bool) {
	u, ok := raw.(map[string]any)
	if !ok {
		return usageObservation{}, false
	}
	obs := usageObservation{
		promptTotal:  int64(intFromAny(u["input_tokens"])),
		outputTokens: int64(intFromAny(u["output_tokens"])),
	}
	if id, ok := u["input_tokens_details"].(map[string]any); ok {
		obs.cacheRead = int64(intFromAny(id["cached_tokens"]))
	}
	if od, ok := u["output_tokens_details"].(map[string]any); ok {
		obs.reasoning = int64(intFromAny(od["reasoning_tokens"]))
	}
	return obs, true
}

func decodeResponsesUsage(raw any) Usage {
	obs, ok := decodeResponsesUsageObs(raw)
	if !ok {
		return Usage{}
	}
	return obs.toUsage()
}

func encodeResponsesUsage(u Usage) map[string]any {
	inTotal := u.InputTokens + u.CacheReadTokens
	out := map[string]any{
		"input_tokens":  inTotal,
		"output_tokens": u.OutputTokens,
		"total_tokens":  inTotal + u.OutputTokens,
	}
	if u.CacheReadTokens > 0 {
		out["input_tokens_details"] = map[string]any{"cached_tokens": u.CacheReadTokens}
	}
	if u.ReasoningTokens > 0 {
		out["output_tokens_details"] = map[string]any{"reasoning_tokens": u.ReasoningTokens}
	}
	return out
}

type openAIResponsesStreamDecoder struct {
	toolIdx int
	hasTool bool
	outIdx  map[int]int // output_index -> toolIdx
}

func (d *openAIResponsesStreamDecoder) DecodeEvent(ev map[string]any) []StreamEvent {
	evType := strVal(ev["type"])
	switch evType {
	case "response.created":
		resp, _ := ev["response"].(map[string]any)
		return []StreamEvent{{Type: EventStart, ID: strVal(resp["id"]), Model: strVal(resp["model"])}}
	case "response.output_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta":
		return d.decodeDeltaEvent(evType, ev)
	case "response.output_item.added":
		return d.decodeItemAdded(ev)
	case "response.completed", "response.incomplete":
		return d.decodeCompleted(ev)
	default:
		return nil
	}
}

func (d *openAIResponsesStreamDecoder) decodeDeltaEvent(evType string, ev map[string]any) []StreamEvent {
	delta := strVal(ev["delta"])
	if delta == "" {
		return nil
	}
	if evType == "response.output_text.delta" {
		return []StreamEvent{{Type: EventTextDelta, Text: delta}}
	}
	if evType == "response.reasoning_summary_text.delta" {
		return []StreamEvent{{Type: EventThinkingDelta, Text: delta, Issuer: "openai"}}
	}
	idx := d.currentToolIndex()
	if oi, exists := ev["output_index"]; exists && d.outIdx != nil {
		if mapped, ok := d.outIdx[intFromAny(oi)]; ok {
			idx = mapped
		}
	}
	return []StreamEvent{{Type: EventToolDelta, Index: idx, ToolArgsDelta: delta}}
}

func (d *openAIResponsesStreamDecoder) decodeItemAdded(ev map[string]any) []StreamEvent {
	item, ok := ev["item"].(map[string]any)
	if !ok || strVal(item["type"]) != "function_call" {
		return nil
	}
	idx := d.toolIdx
	d.toolIdx++
	d.hasTool = true
	if oi, exists := ev["output_index"]; exists {
		if d.outIdx == nil {
			d.outIdx = make(map[int]int)
		}
		d.outIdx[intFromAny(oi)] = idx
	}
	return []StreamEvent{{
		Type:     EventToolStart,
		Index:    idx,
		ToolID:   DecodeToolID(strVal(item["call_id"])),
		ToolName: strVal(item["name"]),
	}}
}

func (d *openAIResponsesStreamDecoder) decodeCompleted(ev map[string]any) []StreamEvent {
	var out []StreamEvent
	resp, _ := ev["response"].(map[string]any)
	if resp != nil {
		if obs, ok := decodeResponsesUsageObs(resp["usage"]); ok {
			out = append(out, newUsageEvent(obs))
		}
	}
	stop := "end_turn"
	if d.hasTool {
		stop = "tool_use"
	} else if strVal(ev["type"]) == "response.incomplete" {
		stop = "max_tokens"
	}
	out = append(out, StreamEvent{Type: EventDone, StopReason: stop})
	return out
}

func (d *openAIResponsesStreamDecoder) currentToolIndex() int {
	if d.toolIdx > 0 {
		return d.toolIdx - 1
	}
	return 0
}

type openAIResponsesStreamEncoder struct {
	id              string
	model           string
	started         bool
	done            bool
	usage           *Usage
	stopReason      string
	nextOutIdx      int
	hasReasoning    bool
	reasoningOutIdx int
	reasoningBuf    bytes.Buffer
	hasText         bool
	textOutIdx      int
	textBuf         bytes.Buffer
	tools           map[int]*toolAcc
}

func newOpenAIResponsesStreamEncoder(model string) *openAIResponsesStreamEncoder {
	return &openAIResponsesStreamEncoder{
		id:              defaultRespID("", "resp_"),
		model:           model,
		reasoningOutIdx: -1,
		textOutIdx:      -1,
		tools:           make(map[int]*toolAcc),
	}
}

func (e *openAIResponsesStreamEncoder) allocOutputIndex() int {
	idx := e.nextOutIdx
	e.nextOutIdx++
	return idx
}

func (e *openAIResponsesStreamEncoder) Encode(ev StreamEvent) [][]byte {
	if e.done {
		return nil
	}
	switch ev.Type {
	case EventStart:
		return e.encodeStart(ev)
	case EventTextDelta, EventThinkingDelta:
		return e.encodeDelta(ev)
	case EventToolStart, EventToolDelta:
		return e.encodeTool(ev)
	case EventUsage:
		if ev.Usage != nil {
			u := *ev.Usage
			e.usage = &u
		}
		return nil
	case EventDone:
		e.stopReason = ev.StopReason
		return e.finish()
	case EventError:
		e.done = true
		return [][]byte{sseNamedFrame("response.failed", map[string]any{"type": "response.failed", "error": map[string]any{"type": ev.ErrorType, "message": ev.ErrorMessage}})}
	default:
		return nil
	}
}

func (e *openAIResponsesStreamEncoder) encodeStart(ev StreamEvent) [][]byte {
	if ev.ID != "" {
		e.id = ev.ID
	}
	if ev.Model != "" {
		e.model = ev.Model
	}
	return e.ensureCreated()
}

func (e *openAIResponsesStreamEncoder) encodeDelta(ev StreamEvent) [][]byte {
	out := e.ensureCreated()
	if ev.Type == EventThinkingDelta {
		if !e.hasReasoning {
			e.hasReasoning = true
			e.reasoningOutIdx = e.allocOutputIndex()
			out = append(out, sseNamedFrame("response.output_item.added", map[string]any{
				"type": "response.output_item.added", "output_index": e.reasoningOutIdx,
				"item": map[string]any{"type": "reasoning", "summary": []any{}},
			}))
		}
		e.reasoningBuf.WriteString(ev.Text)
		return append(out, sseNamedFrame("response.reasoning_summary_text.delta", map[string]any{
			"type": "response.reasoning_summary_text.delta", "output_index": e.reasoningOutIdx, "delta": ev.Text,
		}))
	}
	if !e.hasText {
		e.hasText = true
		e.textOutIdx = e.allocOutputIndex()
		out = append(out, sseNamedFrame("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": e.textOutIdx,
			"item": map[string]any{"type": "message", "role": "assistant", "status": "in_progress", "content": []any{}},
		}))
	}
	e.textBuf.WriteString(ev.Text)
	return append(out, sseNamedFrame("response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "output_index": e.textOutIdx, "delta": ev.Text,
	}))
}

func (e *openAIResponsesStreamEncoder) encodeTool(ev StreamEvent) [][]byte {
	if ev.Type == EventToolStart {
		if e.tools[ev.Index] != nil {
			return nil
		}
		out := e.ensureCreated()
		cid := EncodeToolID(ev.ToolID, maxOpenAIToolID)
		outIdx := e.allocOutputIndex()
		e.tools[ev.Index] = &toolAcc{outIdx: outIdx, callID: cid, name: ev.ToolName}
		return append(out, sseNamedFrame("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": outIdx,
			"item": map[string]any{"type": "function_call", "call_id": cid, "name": ev.ToolName, "arguments": ""},
		}))
	}
	acc := e.tools[ev.Index]
	if acc == nil {
		return nil
	}
	acc.args.WriteString(ev.ToolArgsDelta)
	return [][]byte{sseNamedFrame("response.function_call_arguments.delta", map[string]any{
		"type": "response.function_call_arguments.delta", "output_index": acc.outIdx, "delta": ev.ToolArgsDelta,
	})}
}

func (e *openAIResponsesStreamEncoder) Flush() [][]byte {
	if e.done {
		return nil
	}
	return e.finish()
}

func (e *openAIResponsesStreamEncoder) ensureCreated() [][]byte {
	if e.started {
		return nil
	}
	e.started = true
	return [][]byte{sseNamedFrame("response.created", map[string]any{
		"type":     "response.created",
		"response": map[string]any{"id": e.id, "object": "response", "status": "in_progress", "model": e.model},
	})}
}

type indexedOutputItem struct {
	outIdx int
	item   map[string]any
}

func (e *openAIResponsesStreamEncoder) collectFinalOutputItems() ([][]byte, []any) {
	var frames [][]byte
	var indexed []indexedOutputItem
	if e.hasReasoning {
		item := map[string]any{
			"type":    "reasoning",
			"summary": []any{map[string]any{"type": "summary_text", "text": e.reasoningBuf.String()}},
		}
		frames = append(frames, sseNamedFrame("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": e.reasoningOutIdx, "item": item,
		}))
		indexed = append(indexed, indexedOutputItem{outIdx: e.reasoningOutIdx, item: item})
	}
	if e.hasText {
		txt := e.textBuf.String()
		item := map[string]any{
			"type": "message", "role": "assistant", "status": "completed",
			"content": []any{map[string]any{"type": "output_text", "text": txt}},
		}
		frames = append(frames, sseNamedFrame("response.output_text.done", map[string]any{
			"type": "response.output_text.done", "output_index": e.textOutIdx, "text": txt,
		}))
		frames = append(frames, sseNamedFrame("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": e.textOutIdx, "item": item,
		}))
		indexed = append(indexed, indexedOutputItem{outIdx: e.textOutIdx, item: item})
	}
	toolFrames, toolItems := e.finalizeToolOutputs()
	frames = append(frames, toolFrames...)
	indexed = append(indexed, toolItems...)
	sort.Slice(indexed, func(i, j int) bool { return indexed[i].outIdx < indexed[j].outIdx })
	outputItems := make([]any, 0, len(indexed))
	for _, entry := range indexed {
		outputItems = append(outputItems, entry.item)
	}
	return frames, outputItems
}

func (e *openAIResponsesStreamEncoder) finalizeToolOutputs() ([][]byte, []indexedOutputItem) {
	if len(e.tools) == 0 {
		return nil, nil
	}
	keys := make([]int, 0, len(e.tools))
	for k := range e.tools {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	var frames [][]byte
	var items []indexedOutputItem
	for _, k := range keys {
		acc := e.tools[k]
		args := defaultJSONArgs(acc.args.String())
		item := map[string]any{
			"type": "function_call", "call_id": acc.callID, "name": acc.name, "arguments": args,
		}
		frames = append(frames, sseNamedFrame("response.function_call_arguments.done", map[string]any{
			"type": "response.function_call_arguments.done", "output_index": acc.outIdx, "arguments": args,
		}))
		frames = append(frames, sseNamedFrame("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": acc.outIdx, "item": item,
		}))
		items = append(items, indexedOutputItem{outIdx: acc.outIdx, item: item})
	}
	clear(e.tools)
	return frames, items
}

func (e *openAIResponsesStreamEncoder) finish() [][]byte {
	if e.done {
		return nil
	}
	e.done = true
	out := e.ensureCreated()
	doneFrames, outputItems := e.collectFinalOutputItems()
	out = append(out, doneFrames...)
	status := "completed"
	eventName := "response.completed"
	if e.stopReason == "max_tokens" {
		status = "incomplete"
		eventName = "response.incomplete"
	}
	resp := map[string]any{"id": e.id, "object": "response", "status": status, "model": e.model, "output": outputItems}
	if e.usage != nil {
		resp["usage"] = encodeResponsesUsage(*e.usage)
	}
	out = append(out, sseNamedFrame(eventName, map[string]any{"type": eventName, "response": resp}))
	return out
}
