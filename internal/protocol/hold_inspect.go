package protocol

import (
	"bytes"
	"encoding/json"
	"strings"
)

func isInlineErrorJSON(payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return false
	}
	lower := strings.ToLower(string(trimmed))
	if !strings.Contains(lower, `"error"`) && !strings.Contains(lower, `response.failed`) && !strings.Contains(lower, `overloaded_error`) {
		return false
	}
	var obj map[string]any
	if json.Unmarshal(trimmed, &obj) != nil {
		return false
	}
	if hasTruthyErrorField(obj["error"]) {
		return true
	}
	t, _ := obj["type"].(string)
	return t == "error" || t == "response.failed" || t == "overloaded_error"
}

func hasTruthyErrorField(v any) bool {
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

func isSubstantiveSSEPayload(proto Protocol, payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return false
	}
	var obj map[string]any
	if json.Unmarshal(trimmed, &obj) != nil {
		return false
	}
	switch proto {
	case ProtoAnthropicMessages:
		return isSubstantiveAnthropicEvent(obj)
	case ProtoOpenAIResponses:
		return isSubstantiveResponsesEvent(obj)
	case ProtoGemini:
		return isSubstantiveGeminiEvent(obj)
	default:
		return isSubstantiveChatEvent(obj)
	}
}

func isSubstantiveChatEvent(obj map[string]any) bool {
	choices, ok := obj["choices"].([]any)
	if !ok || len(choices) == 0 {
		return false
	}
	c0, ok := choices[0].(map[string]any)
	if !ok {
		return false
	}
	if fr, _ := c0["finish_reason"].(string); fr != "" {
		return true
	}
	delta, ok := c0["delta"].(map[string]any)
	if !ok {
		return false
	}
	if hasDeltaText(delta) {
		return true
	}
	tc, ok := delta["tool_calls"].([]any)
	return ok && len(tc) > 0
}

func hasDeltaText(delta map[string]any) bool {
	for _, key := range []string{"content", "reasoning_content", "reasoning"} {
		if s, _ := delta[key].(string); s != "" {
			return true
		}
	}
	return false
}

func isSubstantiveAnthropicEvent(obj map[string]any) bool {
	t, _ := obj["type"].(string)
	return t == "content_block_start" || t == "content_block_delta" || t == "message_delta"
}

func isSubstantiveResponsesEvent(obj map[string]any) bool {
	t, _ := obj["type"].(string)
	switch t {
	case "response.output_text.delta", "response.reasoning_summary_text.delta",
		"response.function_call_arguments.delta", "response.output_item.added",
		"response.completed":
		return true
	default:
		return false
	}
}

func isSubstantiveGeminiEvent(obj map[string]any) bool {
	cands, ok := obj["candidates"].([]any)
	if !ok || len(cands) == 0 {
		return false
	}
	c0, ok := cands[0].(map[string]any)
	if !ok {
		return false
	}
	content, ok := c0["content"].(map[string]any)
	if !ok {
		return false
	}
	parts, ok := content["parts"].([]any)
	return ok && len(parts) > 0
}
