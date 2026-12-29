package ir

import (
	"bytes"
	"strings"
)

func isInlineStreamError(ev map[string]any) bool {
	if hasTruthyError(ev["error"]) {
		return true
	}
	switch strVal(ev["type"]) {
	case "error", "response.failed", "overloaded_error":
		return true
	default:
		return false
	}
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

func mergeUsagePtr(dst **Usage, src *Usage) {
	if src == nil {
		return
	}
	if *dst == nil {
		u := *src
		*dst = &u
		return
	}
	merged := mergeUsage(**dst, *src)
	*dst = &merged
}

type anthropicToolBuf struct {
	id      string
	name    string
	args    bytes.Buffer
	emitted bool
}

func (e *anthropicStreamEncoder) encodeToolEvent(ev StreamEvent) [][]byte {
	if ev.Type == EventToolStart {
		return e.encodeToolStart(ev)
	}
	if e.openKind == "tool" && ev.Index == e.activeToolIdx {
		return [][]byte{sseNamedFrame("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": e.blockIdx,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": ev.ToolArgsDelta},
		})}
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
	out = append(out, sseNamedFrame("content_block_start", map[string]any{
		"type": "content_block_start", "index": e.blockIdx,
		"content_block": map[string]any{
			"type": "tool_use", "id": EncodeToolID(ev.ToolID, maxSafeToolID),
			"name": ev.ToolName, "input": map[string]any{},
		},
	}))
	return out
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
		out = append(out, sseNamedFrame("content_block_start", map[string]any{
			"type": "content_block_start", "index": e.blockIdx,
			"content_block": map[string]any{
				"type": "tool_use", "id": EncodeToolID(tb.id, maxSafeToolID),
				"name": tb.name, "input": map[string]any{},
			},
		}))
		if tb.args.Len() > 0 {
			out = append(out, sseNamedFrame("content_block_delta", map[string]any{
				"type": "content_block_delta", "index": e.blockIdx,
				"delta": map[string]any{"type": "input_json_delta", "partial_json": tb.args.String()},
			}))
		}
		out = append(out, sseNamedFrame("content_block_stop", map[string]any{
			"type": "content_block_stop", "index": e.blockIdx,
		}))
		e.blockIdx++
	}
	e.toolOrder = nil
	return out
}
