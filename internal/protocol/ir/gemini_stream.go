package ir

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// DecodeGeminiResponse decodes a non-streaming Gemini generateContent response into star IR.
func DecodeGeminiResponse(body []byte, model string) (*Response, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode gemini response: %w", err)
	}
	res := &Response{
		ID:         defaultRespID(strVal(raw["responseId"]), "gem_"),
		Model:      firstNonEmptyStr(strVal(raw["modelVersion"]), model),
		StopReason: "end_turn",
		Usage:      decodeGeminiUsage(raw["usageMetadata"]),
	}
	if cands, ok := raw["candidates"].([]any); ok && len(cands) > 0 {
		if c0, ok := cands[0].(map[string]any); ok {
			res.StopReason = normalizeGeminiStop(strVal(c0["finishReason"]))
			if content, ok := c0["content"].(map[string]any); ok {
				for _, m := range parseGeminiContent(content, nil, nil) {
					res.Parts = append(res.Parts, m.Parts...)
				}
			}
			for _, p := range res.Parts {
				if p.Kind == PartToolUse {
					res.StopReason = "tool_use"
				}
			}
		}
	}
	return res, nil
}

// EncodeGeminiResponse encodes star IR Response into Gemini generateContent JSON.
func EncodeGeminiResponse(res *Response) ([]byte, error) {
	parts := buildGeminiParts(res.Parts)
	if len(parts) == 0 {
		parts = []any{map[string]any{"text": ""}}
	}
	return json.Marshal(map[string]any{
		"candidates": []any{map[string]any{
			"index":        0,
			"content":      map[string]any{"role": "model", "parts": parts},
			"finishReason": geminiFinishReason(res.StopReason),
		}},
		"usageMetadata": encodeGeminiUsage(res.Usage),
		"modelVersion":  res.Model,
	})
}

type geminiStreamDecoder struct {
	started bool
	toolIdx int
	callSeq int
	hasTool bool
	model   string
}

func (d *geminiStreamDecoder) DecodeData(payload []byte) []StreamEvent {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return nil
	}
	var chunk map[string]any
	if json.Unmarshal(trimmed, &chunk) != nil {
		return nil
	}
	if isInlineStreamError(chunk) {
		return []StreamEvent{{Type: EventError, ErrorType: "upstream_error", ErrorMessage: extractErrorMessage(chunk)}}
	}
	var out []StreamEvent
	if !d.started {
		d.started = true
		d.model = firstNonEmptyStr(strVal(chunk["modelVersion"]), d.model)
		out = append(out, StreamEvent{Type: EventStart, ID: strVal(chunk["responseId"]), Model: d.model})
	}
	if chunk["usageMetadata"] != nil {
		u := decodeGeminiUsage(chunk["usageMetadata"])
		out = append(out, StreamEvent{Type: EventUsage, Usage: &u})
	}
	if cands, ok := chunk["candidates"].([]any); ok && len(cands) > 0 {
		if c0, ok := cands[0].(map[string]any); ok {
			out = append(out, d.decodeCandidate(c0)...)
		}
	}
	return out
}

func (d *geminiStreamDecoder) decodeCandidate(c0 map[string]any) []StreamEvent {
	var out []StreamEvent
	if content, ok := c0["content"].(map[string]any); ok {
		if parts, ok := content["parts"].([]any); ok {
			for idx, rp := range parts {
				pm, ok := rp.(map[string]any)
				if !ok {
					continue
				}
				out = append(out, d.decodePart(pm, idx)...)
			}
		}
	}
	if fr := strVal(c0["finishReason"]); fr != "" {
		stop := normalizeGeminiStop(fr)
		if d.hasTool {
			stop = "tool_use"
		}
		out = append(out, StreamEvent{Type: EventDone, StopReason: stop})
	}
	return out
}

func (d *geminiStreamDecoder) decodePart(pm map[string]any, idx int) []StreamEvent {
	p, ok := parseGeminiPart(pm, idx, nil, &d.callSeq)
	if !ok {
		return nil
	}
	switch p.Kind {
	case PartText:
		return []StreamEvent{{Type: EventTextDelta, Text: p.Text}}
	case PartThinking:
		var evs []StreamEvent
		if p.Text != "" {
			evs = append(evs, StreamEvent{Type: EventThinkingDelta, Text: p.Text, Issuer: "gemini"})
		}
		if p.Signature != "" {
			evs = append(evs, StreamEvent{Type: EventThinkingSig, Signature: p.Signature, Issuer: "gemini"})
		}
		return evs
	case PartToolUse:
		tIdx := d.toolIdx
		d.toolIdx++
		d.hasTool = true
		return []StreamEvent{
			{Type: EventToolStart, Index: tIdx, ToolID: p.ToolID, ToolName: p.ToolName},
			{Type: EventToolDelta, Index: tIdx, ToolArgsDelta: p.ToolArgs},
		}
	default:
		return nil
	}
}

type geminiStreamEncoder struct {
	model      string
	done       bool
	usage      *Usage
	stopReason string
	tools      map[int]*responsesToolAcc
}

func newGeminiStreamEncoder(model string) *geminiStreamEncoder {
	return &geminiStreamEncoder{model: model, tools: make(map[int]*responsesToolAcc)}
}

func (e *geminiStreamEncoder) Encode(ev StreamEvent) [][]byte {
	if e.done {
		return nil
	}
	switch ev.Type {
	case EventStart:
		if ev.Model != "" {
			e.model = ev.Model
		}
		return nil
	case EventTextDelta, EventThinkingDelta, EventThinkingSig:
		return e.encodeContentEvent(ev)
	case EventToolStart, EventToolDelta:
		e.recordToolEvent(ev)
		return nil
	case EventUsage:
		mergeUsagePtr(&e.usage, ev.Usage)
		return nil
	case EventDone:
		e.stopReason = ev.StopReason
		return e.finish()
	case EventError:
		e.done = true
		return [][]byte{sseDataFrame(map[string]any{"error": map[string]any{"status": ev.ErrorType, "message": ev.ErrorMessage}})}
	default:
		return nil
	}
}

func (e *geminiStreamEncoder) encodeContentEvent(ev StreamEvent) [][]byte {
	if ev.Type == EventTextDelta {
		return [][]byte{e.partFrame(map[string]any{"text": ev.Text})}
	}
	if ev.Type == EventThinkingDelta {
		return [][]byte{e.partFrame(map[string]any{"thought": true, "text": ev.Text})}
	}
	if ev.Issuer == "" || ev.Issuer == "gemini" {
		return [][]byte{e.partFrame(map[string]any{"thought": true, "thoughtSignature": ev.Signature})}
	}
	return nil
}

func (e *geminiStreamEncoder) recordToolEvent(ev StreamEvent) {
	if ev.Type == EventToolStart {
		e.tools[ev.Index] = &responsesToolAcc{callID: EncodeToolID(ev.ToolID, maxSafeToolID), name: ev.ToolName}
		return
	}
	if acc := e.tools[ev.Index]; acc != nil {
		acc.args.WriteString(ev.ToolArgsDelta)
	}
}

func (e *geminiStreamEncoder) Flush() [][]byte {
	if e.done {
		return nil
	}
	return e.finish()
}

func (e *geminiStreamEncoder) partFrame(part map[string]any) []byte {
	return sseDataFrame(map[string]any{
		"candidates": []any{map[string]any{
			"index":   0,
			"content": map[string]any{"role": "model", "parts": []any{part}},
		}},
		"modelVersion": e.model,
	})
}

func (e *geminiStreamEncoder) finish() [][]byte {
	if e.done {
		return nil
	}
	e.done = true
	var parts []any
	if len(e.tools) > 0 {
		keys := make([]int, 0, len(e.tools))
		for k := range e.tools {
			keys = append(keys, k)
		}
		sort.Ints(keys)
		for _, k := range keys {
			acc := e.tools[k]
			args := unmarshalJSONObjectArgs(acc.args.String())
			parts = append(parts, map[string]any{"functionCall": map[string]any{
				"id": acc.callID, "name": acc.name, "args": args,
			}})
		}
	}
	cand := map[string]any{"index": 0, "finishReason": geminiFinishReason(e.stopReason)}
	if len(parts) > 0 {
		cand["content"] = map[string]any{"role": "model", "parts": parts}
	}
	payload := map[string]any{"candidates": []any{cand}, "modelVersion": e.model}
	if e.usage != nil {
		payload["usageMetadata"] = encodeGeminiUsage(*e.usage)
	}
	return [][]byte{sseDataFrame(payload)}
}

func decodeGeminiUsage(raw any) Usage {
	u, ok := raw.(map[string]any)
	if !ok {
		return Usage{}
	}
	prompt := int64(intFromAny(u["promptTokenCount"]))
	out := int64(intFromAny(u["candidatesTokenCount"]))
	cached := int64(intFromAny(u["cachedContentTokenCount"]))
	thoughts := int64(intFromAny(u["thoughtsTokenCount"]))
	inDirect := max(prompt-cached, 0)
	return Usage{InputTokens: inDirect, OutputTokens: out + thoughts, CacheReadTokens: cached, ReasoningTokens: thoughts}
}

func encodeGeminiUsage(u Usage) map[string]any {
	promptTotal := u.InputTokens + u.CacheReadTokens
	candTokens := max(u.OutputTokens-u.ReasoningTokens, 0)
	out := map[string]any{
		"promptTokenCount":     promptTotal,
		"candidatesTokenCount": candTokens,
		"totalTokenCount":      promptTotal + u.OutputTokens,
	}
	if u.CacheReadTokens > 0 {
		out["cachedContentTokenCount"] = u.CacheReadTokens
	}
	if u.ReasoningTokens > 0 {
		out["thoughtsTokenCount"] = u.ReasoningTokens
	}
	return out
}

func normalizeGeminiStop(r string) string {
	switch r {
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY", "RECITATION":
		return "content_filter"
	default:
		return "end_turn"
	}
}

func geminiFinishReason(stop string) string {
	switch stop {
	case "max_tokens":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	default:
		return "STOP"
	}
}
