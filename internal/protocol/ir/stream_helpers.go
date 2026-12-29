package ir

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// IsInlineErrorJSON reports whether a raw JSON payload (HTTP 200 body or SSE
// data line) represents an upstream inline error across any supported protocol.
func IsInlineErrorJSON(payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return false
	}
	if !bytes.Contains(trimmed, []byte("error")) && !bytes.Contains(trimmed, []byte("response.failed")) {
		return false
	}
	var obj map[string]any
	if json.Unmarshal(trimmed, &obj) != nil || obj == nil {
		return false
	}
	return isInlineStreamError(obj)
}

// ExtractErrorMessageJSON extracts a human-readable error message from a raw
// JSON error payload, falling back to "upstream error" when none is found.
func ExtractErrorMessageJSON(payload []byte) string {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return "upstream error"
	}
	var obj map[string]any
	if json.Unmarshal(trimmed, &obj) != nil || obj == nil {
		return "upstream error"
	}
	return extractErrorMessage(obj)
}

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
	if s := strings.TrimSpace(strVal(ev["error"])); s != "" {
		return s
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

// usageObservation holds raw protocol token counters prior to cross-chunk reconciliation.
type usageObservation struct {
	hasDirectInput   bool
	directInput      int64
	promptTotal      int64
	outputTokens     int64
	outputExclReason bool // true for Gemini where total output = candidates + thoughts
	cacheRead        int64
	cacheWrite       int64
	reasoning        int64
}

func (o usageObservation) toUsage() Usage {
	var acc usageAccumulator
	return acc.observe(o)
}

func newUsageEvent(obs usageObservation) StreamEvent {
	u := obs.toUsage()
	obsCopy := obs
	return StreamEvent{Type: EventUsage, Usage: &u, rawUsage: &obsCopy}
}

// usageAccumulator reconciles multi-chunk streaming usage by taking field-wise
// maxima on raw protocol counters before deriving non-cached InputTokens
// (max(promptTotal - cacheRead, 0)) and inclusive OutputTokens.
type usageAccumulator struct {
	hasDirectInput   bool
	directInput      int64
	promptTotal      int64
	outputTokens     int64
	outputExclReason bool
	cacheRead        int64
	cacheWrite       int64
	reasoning        int64
}

func (a *usageAccumulator) observe(obs usageObservation) Usage {
	if obs.hasDirectInput {
		a.hasDirectInput = true
		a.directInput = max(a.directInput, obs.directInput)
	} else {
		a.promptTotal = max(a.promptTotal, obs.promptTotal)
	}
	if obs.outputExclReason {
		a.outputExclReason = true
	}
	a.outputTokens = max(a.outputTokens, obs.outputTokens)
	a.cacheRead = max(a.cacheRead, obs.cacheRead)
	a.cacheWrite = max(a.cacheWrite, obs.cacheWrite)
	a.reasoning = max(a.reasoning, obs.reasoning)
	return a.reconciled()
}

func (a *usageAccumulator) reconciled() Usage {
	in := a.directInput
	if !a.hasDirectInput {
		in = max(a.promptTotal-a.cacheRead, 0)
	}
	out := a.outputTokens
	if a.outputExclReason {
		out += a.reasoning
	}
	return Usage{
		InputTokens:      in,
		OutputTokens:     out,
		CacheReadTokens:  a.cacheRead,
		CacheWriteTokens: a.cacheWrite,
		ReasoningTokens:  a.reasoning,
	}
}

// toolAcc accumulates streaming tool-call metadata and arguments for encoders
// that emit completed tool items (Gemini and OpenAI Responses).
type toolAcc struct {
	outIdx int
	callID string
	name   string
	args   bytes.Buffer
}

func sseDataFrame(payload any) []byte {
	raw, _ := json.Marshal(payload)
	return fmt.Appendf(nil, "data: %s\n\n", raw)
}

func sseNamedFrame(event string, payload any) []byte {
	raw, _ := json.Marshal(payload)
	return fmt.Appendf(nil, "event: %s\ndata: %s\n\n", event, raw)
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
