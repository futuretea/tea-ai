package ir

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

const maxThinkingBudget = 1048576

// ParseModelThinkingSuffix extracts an optional trailing "(level|budget|none|auto)"
// thinking directive from a model reference (e.g. "anthropic/claude-sonnet-4-6(high)"
// or "group/coding(16384)"). Unrecognized parentheses stay untouched.
func ParseModelThinkingSuffix(raw string) (string, *ThinkingSpec) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasSuffix(trimmed, ")") {
		return trimmed, nil
	}
	open := strings.LastIndexByte(trimmed, '(')
	if open <= 0 {
		return trimmed, nil
	}
	base := strings.TrimSpace(trimmed[:open])
	arg := strings.ToLower(strings.TrimSpace(trimmed[open+1 : len(trimmed)-1]))
	if base == "" || arg == "" {
		return trimmed, nil
	}
	spec := parseThinkingDirective(arg)
	if spec == nil {
		return trimmed, nil
	}
	return base, spec
}

func parseThinkingDirective(arg string) *ThinkingSpec {
	switch arg {
	case "auto":
		return &ThinkingSpec{Mode: ThinkingAuto}
	case "none", "off", "disabled":
		return &ThinkingSpec{Mode: ThinkingNone}
	case "minimal", "low", "medium", "high", "xhigh", "max":
		return &ThinkingSpec{Mode: ThinkingLevel, Level: arg}
	}
	n, err := strconv.Atoi(arg)
	if err != nil || n < 0 || n > maxThinkingBudget {
		return nil
	}
	if n == 0 {
		return &ThinkingSpec{Mode: ThinkingNone}
	}
	return &ThinkingSpec{Mode: ThinkingBudget, Budget: n}
}

var thinkingLevelBudgets = map[string]int{
	"minimal": 1024,
	"low":     2048,
	"medium":  8192,
	"high":    16384,
	"xhigh":   24576,
	"max":     32768,
}

var thinkingLevelEfforts = map[string]string{
	"minimal": "low",
	"low":     "low",
	"medium":  "medium",
	"high":    "high",
	"xhigh":   "high",
	"max":     "high",
}

// EffectiveThinkingBudget converts a ThinkingSpec into a numeric token budget.
func EffectiveThinkingBudget(spec *ThinkingSpec) (int, bool) {
	if spec == nil || spec.Mode == ThinkingUnset || spec.Mode == ThinkingAuto {
		return 0, false
	}
	if spec.Mode == ThinkingNone {
		return 0, true
	}
	if spec.Mode == ThinkingBudget && spec.Budget > 0 {
		return spec.Budget, true
	}
	if b, ok := thinkingLevelBudgets[spec.Level]; ok {
		return b, true
	}
	return 8192, true
}

// EffectiveReasoningEffort maps a ThinkingSpec to an OpenAI effort string.
func EffectiveReasoningEffort(spec *ThinkingSpec) string {
	if spec == nil || spec.Mode == ThinkingUnset || spec.Mode == ThinkingAuto {
		return ""
	}
	if spec.Mode == ThinkingNone {
		return "none"
	}
	if spec.Mode == ThinkingLevel {
		if eff, ok := thinkingLevelEfforts[spec.Level]; ok {
			return eff
		}
	}
	return effortFromBudget(spec.Budget)
}

func effortFromBudget(budget int) string {
	if budget <= 2048 {
		return "low"
	}
	if budget <= 10240 {
		return "medium"
	}
	return "high"
}

var nativeThinkingAppliers = map[Protocol]func(map[string]any, *ThinkingSpec){
	ProtoOpenAIChat:        applyThinkingOpenAIChat,
	ProtoOpenAIResponses:   applyThinkingOpenAIResponses,
	ProtoAnthropicMessages: applyThinkingAnthropic,
	ProtoGemini:            applyThinkingGemini,
}

// ApplyThinkingToNativeJSON injects a model-suffix ThinkingSpec directly into
// a native-passthrough JSON request body without running full star-IR translation.
func ApplyThinkingToNativeJSON(proto Protocol, body []byte, spec *ThinkingSpec) ([]byte, error) {
	if spec == nil || spec.Mode == ThinkingUnset || spec.Mode == ThinkingAuto || len(bytes.TrimSpace(body)) == 0 {
		return body, nil
	}
	root, ok := decodeJSONObjectNumber(body)
	if !ok {
		return body, nil
	}
	if fn, ok := nativeThinkingAppliers[proto]; ok {
		fn(root, spec)
	}
	return json.Marshal(root)
}

func decodeJSONObjectNumber(body []byte) (map[string]any, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root map[string]any
	if dec.Decode(&root) != nil || root == nil {
		return nil, false
	}
	return root, true
}

func applyThinkingOpenAIChat(root map[string]any, spec *ThinkingSpec) {
	effort := EffectiveReasoningEffort(spec)
	if effort == "" {
		return
	}
	if effort == "none" {
		delete(root, "reasoning_effort")
		return
	}
	root["reasoning_effort"] = effort
}

func applyThinkingOpenAIResponses(root map[string]any, spec *ThinkingSpec) {
	effort := EffectiveReasoningEffort(spec)
	if effort == "" {
		return
	}
	if effort == "none" {
		delete(root, "reasoning")
		return
	}
	root["reasoning"] = map[string]any{"effort": effort}
}

func applyThinkingAnthropic(root map[string]any, spec *ThinkingSpec) {
	budget, ok := EffectiveThinkingBudget(spec)
	if !ok {
		return
	}
	if budget == 0 {
		root["thinking"] = map[string]any{"type": "disabled"}
		return
	}
	if budget < 1024 {
		budget = 1024
	}
	root["thinking"] = map[string]any{"type": "enabled", "budget_tokens": budget}
	ensureAnthropicMaxTokens(root, budget)
	sanitizeAnthropicThinkingSampling(root)
}

func sanitizeAnthropicThinkingSampling(root map[string]any) {
	delete(root, "top_k")
	if temp, ok := floatFromAny(root["temperature"]); ok && temp != 1 {
		delete(root, "temperature")
	}
	if topP, ok := floatFromAny(root["top_p"]); ok && topP < 0.95 {
		delete(root, "top_p")
	}
}

func floatFromAny(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func ensureAnthropicMaxTokens(root map[string]any, budget int) {
	cur := intFromAny(root["max_tokens"])
	if cur <= budget {
		root["max_tokens"] = budget + 4096
	}
}

func applyThinkingGemini(root map[string]any, spec *ThinkingSpec) {
	budget, ok := EffectiveThinkingBudget(spec)
	if !ok {
		return
	}
	gc, ok := root["generationConfig"].(map[string]any)
	if !ok {
		gc = make(map[string]any)
		root["generationConfig"] = gc
	}
	if budget == 0 {
		gc["thinkingConfig"] = map[string]any{"thinkingBudget": 0}
		return
	}
	gc["thinkingConfig"] = map[string]any{"thinkingBudget": budget, "includeThoughts": true}
}

func intFromAny(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n)
		}
	}
	return 0
}
