package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/futuretea/tea-ai/internal/protocol"
)

const maxLCPSampleBytes = 4096

var (
	isoTimestampRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)
	uuidMaskRe     = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	epochMaskRe    = regexp.MustCompile(`\b1[6789]\d{8}(?:\d{3})?\b`)
)

// ExtractSessionSignal derives a stable session identifier and whether the
// current request is a tool-result continuation inside an active turn.
func ExtractSessionSignal(r *http.Request, body []byte, proto protocol.Protocol) (sessionID string, withinTurn bool) {
	var parsed map[string]any
	if len(body) > 0 {
		_ = json.Unmarshal(body, &parsed)
	}
	withinTurn = detectWithinTurn(parsed, proto)

	if hdr := extractHeaderSession(r); hdr != "" {
		return "hdr:" + hdr, withinTurn
	}
	if field := extractBodySessionField(parsed); field != "" {
		return "body:" + field, withinTurn
	}
	if fp := fingerprintFromParsed(parsed, proto); fp != "" {
		return "lcp:" + fp, withinTurn
	}
	return "", withinTurn
}

func extractHeaderSession(r *http.Request) string {
	if r == nil {
		return ""
	}
	for _, name := range []string{
		"X-Tea-Session-Id",
		"X-Session-Id",
		"X-Claude-Code-Session-Id",
		"Session-Id",
		"Conversation-Id",
	} {
		if v := strings.TrimSpace(r.Header.Get(name)); v != "" {
			return v
		}
	}
	return ""
}

func extractBodySessionField(parsed map[string]any) string {
	if parsed == nil {
		return ""
	}
	if v, ok := parsed["prompt_cache_key"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if meta, ok := parsed["metadata"].(map[string]any); ok {
		if uid, ok := meta["user_id"].(string); ok && strings.TrimSpace(uid) != "" {
			return strings.TrimSpace(uid)
		}
	}
	return ""
}

// SessionFingerprint computes a deterministic cross-protocol LCP hash over the
// masked system prompt and initial user message so changing timestamps/UUIDs
// never bust prompt-cache session affinity.
func SessionFingerprint(body []byte, proto protocol.Protocol) string {
	if len(body) == 0 {
		return ""
	}
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err != nil || parsed == nil {
		return ""
	}
	return fingerprintFromParsed(parsed, proto)
}

func fingerprintFromParsed(parsed map[string]any, proto protocol.Protocol) string {
	if parsed == nil {
		return ""
	}
	sysText, firstUser := extractPrefixTexts(parsed, proto)
	if sysText == "" && firstUser == "" {
		return ""
	}
	h := sha256.New()
	_, _ = h.Write([]byte(maskDynamicTokens(sampleBounded(sysText))))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(maskDynamicTokens(sampleBounded(firstUser))))
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func maskDynamicTokens(s string) string {
	s = isoTimestampRe.ReplaceAllString(s, "<TS>")
	s = uuidMaskRe.ReplaceAllString(s, "<UUID>")
	s = epochMaskRe.ReplaceAllString(s, "<EPOCH>")
	return strings.TrimSpace(s)
}

func sampleBounded(s string) string {
	if len(s) <= maxLCPSampleBytes {
		return s
	}
	third := maxLCPSampleBytes / 3
	mid := len(s) / 2
	return s[:third] + "|" + s[mid-third/2:mid+third/2] + "|" + s[len(s)-third:]
}

func detectWithinTurn(parsed map[string]any, proto protocol.Protocol) bool {
	if parsed == nil {
		return false
	}
	switch proto {
	case protocol.ProtoOpenAIChat:
		return lastChatMsgIsTool(parsed["messages"])
	case protocol.ProtoAnthropicMessages:
		return lastAnthropicMsgIsToolResult(parsed["messages"])
	case protocol.ProtoOpenAIResponses:
		return lastResponsesItemIsToolOutput(parsed["input"])
	case protocol.ProtoGemini:
		return lastGeminiContentIsToolResponse(parsed["contents"])
	default:
		return false
	}
}

func lastChatMsgIsTool(raw any) bool {
	msgs, ok := raw.([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	last, ok := msgs[len(msgs)-1].(map[string]any)
	if !ok {
		return false
	}
	role, _ := last["role"].(string)
	return role == "tool" || role == "function"
}

func lastAnthropicMsgIsToolResult(raw any) bool {
	msgs, ok := raw.([]any)
	if !ok || len(msgs) == 0 {
		return false
	}
	last, ok := msgs[len(msgs)-1].(map[string]any)
	if !ok {
		return false
	}
	blocks, ok := last["content"].([]any)
	if !ok {
		return false
	}
	for _, b := range blocks {
		if m, ok := b.(map[string]any); ok && m["type"] == "tool_result" {
			return true
		}
	}
	return false
}

func lastResponsesItemIsToolOutput(raw any) bool {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return false
	}
	last, ok := items[len(items)-1].(map[string]any)
	if !ok {
		return false
	}
	return last["type"] == "function_call_output"
}

func lastGeminiContentIsToolResponse(raw any) bool {
	contents, ok := raw.([]any)
	if !ok || len(contents) == 0 {
		return false
	}
	last, ok := contents[len(contents)-1].(map[string]any)
	if !ok {
		return false
	}
	parts, ok := last["parts"].([]any)
	if !ok {
		return false
	}
	for _, p := range parts {
		if m, ok := p.(map[string]any); ok && m["functionResponse"] != nil {
			return true
		}
	}
	return false
}

func extractPrefixTexts(parsed map[string]any, proto protocol.Protocol) (sysText, firstUser string) {
	switch proto {
	case protocol.ProtoAnthropicMessages:
		return extractAnyText(parsed["system"]), extractFirstRoleText(parsed["messages"], "user")
	case protocol.ProtoOpenAIResponses:
		return extractAnyText(parsed["instructions"]), extractResponsesFirstUser(parsed["input"])
	case protocol.ProtoGemini:
		return extractGeminiParts(parsed["systemInstruction"]), extractGeminiFirstUser(parsed["contents"])
	default:
		sys := extractFirstRoleText(parsed["messages"], "system")
		if sys == "" {
			sys = extractFirstRoleText(parsed["messages"], "developer")
		}
		return sys, extractFirstRoleText(parsed["messages"], "user")
	}
}

func extractFirstRoleText(raw any, wantRole string) string {
	msgs, ok := raw.([]any)
	if !ok {
		return ""
	}
	for _, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == wantRole {
			if txt := extractAnyText(m["content"]); txt != "" {
				return txt
			}
		}
	}
	return ""
}

func extractResponsesFirstUser(raw any) string {
	if s, ok := raw.(string); ok {
		return s
	}
	items, ok := raw.([]any)
	if !ok {
		return ""
	}
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == "user" {
			if txt := extractAnyText(m["content"]); txt != "" {
				return txt
			}
		}
	}
	return ""
}

func extractGeminiFirstUser(raw any) string {
	contents, ok := raw.([]any)
	if !ok {
		return ""
	}
	for _, item := range contents {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := m["role"].(string); role == "" || role == "user" {
			if txt := extractGeminiParts(m); txt != "" {
				return txt
			}
		}
	}
	return ""
}

func extractGeminiParts(raw any) string {
	m, ok := raw.(map[string]any)
	if !ok {
		return ""
	}
	parts, ok := m["parts"].([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	for _, p := range parts {
		pm, ok := p.(map[string]any)
		if !ok {
			continue
		}
		if t, ok := pm["text"].(string); ok {
			sb.WriteString(t)
		}
	}
	return sb.String()
}

func extractAnyText(raw any) string {
	switch v := raw.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					sb.WriteString(t)
				}
			}
		}
		return sb.String()
	default:
		return ""
	}
}
