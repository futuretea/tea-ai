package protocol

import (
	"encoding/json"
	"net/http"
	"strings"
)

// InboundSignals captures wire-level metadata extracted in a single pass from
// an inbound LLM request across all four supported protocols.
type InboundSignals struct {
	Stream            bool
	WithinTurn        bool
	ExplicitSessionID string
	SessionSource     string // "hdr" | "body" | ""
	PrefixTexts       []string
}

var sessionHeaderPriority = []string{
	SessionHeaderName,
	"X-Claude-Code-Session-Id",
	"X-Session-Id",
	"X-Session-Affinity",
	"X-Opencode-Session-Id",
	"X-Opencode-Session",
	"Session-Id",
	"Session_id",
	"Thread-Id",
	"X-Thread-Id",
	"Conversation-Id",
	"X-Conversation-Id",
	"X-Deepseek-Harness-Session-Id",
	"Agent-Session-Id",
	"CommandCode-Session-Id",
}

// InspectInboundRequest parses the inbound JSON body at most once to extract
// streaming intent, within-turn tool-result continuation, explicit session IDs,
// and prompt-prefix texts for downstream session affinity fingerprinting.
func InspectInboundRequest(proto Protocol, r *http.Request, body []byte, suffix string) InboundSignals {
	var parsed map[string]any
	if len(body) > 0 {
		_ = json.Unmarshal(body, &parsed)
	}
	sig := InboundSignals{
		Stream:     detectStreamSignal(proto, parsed, suffix),
		WithinTurn: detectWithinTurn(parsed, proto),
	}
	if hdr := extractHeaderSession(r); hdr != "" {
		sig.ExplicitSessionID = hdr
		sig.SessionSource = "hdr"
	} else if field := extractBodySessionField(parsed); field != "" {
		sig.ExplicitSessionID = field
		sig.SessionSource = "body"
	}
	if sysText, firstUser := extractPrefixTexts(parsed, proto); sysText != "" || firstUser != "" {
		sig.PrefixTexts = []string{sysText, firstUser}
	}
	return sig
}

func detectStreamSignal(proto Protocol, parsed map[string]any, suffix string) bool {
	if proto == ProtoGemini {
		return strings.Contains(strings.ToLower(suffix), "stream")
	}
	if parsed == nil {
		return false
	}
	stream, _ := parsed["stream"].(bool)
	return stream
}

func extractHeaderSession(r *http.Request) string {
	if r == nil {
		return ""
	}
	for _, name := range sessionHeaderPriority {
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
			return normalizeMetadataUserSession(strings.TrimSpace(uid))
		}
	}
	for _, key := range []string{"conversation_id", "thread_id"} {
		if v, ok := parsed[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// normalizeMetadataUserSession extracts session_id when Anthropic metadata.user_id
// carries a Claude Code 2.x JSON object string so it aligns with X-Claude-Code-Session-Id.
func normalizeMetadataUserSession(raw string) string {
	if !strings.HasPrefix(raw, "{") {
		return raw
	}
	var obj struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal([]byte(raw), &obj) == nil && strings.TrimSpace(obj.SessionID) != "" {
		return strings.TrimSpace(obj.SessionID)
	}
	return raw
}

func detectWithinTurn(parsed map[string]any, proto Protocol) bool {
	if parsed == nil {
		return false
	}
	switch proto {
	case ProtoOpenAIChat:
		return lastChatMsgIsTool(parsed["messages"])
	case ProtoAnthropicMessages:
		return lastAnthropicMsgIsToolResult(parsed["messages"])
	case ProtoOpenAIResponses:
		return lastResponsesItemIsToolOutput(parsed["input"])
	case ProtoGemini:
		return lastGeminiContentIsToolResponse(parsed["contents"])
	default:
		return false
	}
}

func lastChatMsgIsTool(raw any) bool {
	last := lastObjectItem(raw)
	if last == nil {
		return false
	}
	role, _ := last["role"].(string)
	return role == "tool" || role == "function"
}

func lastAnthropicMsgIsToolResult(raw any) bool {
	last := lastObjectItem(raw)
	if last == nil {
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
	last := lastObjectItem(raw)
	if last == nil {
		return false
	}
	return last["type"] == "function_call_output"
}

func lastGeminiContentIsToolResponse(raw any) bool {
	last := lastObjectItem(raw)
	if last == nil {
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

func lastObjectItem(raw any) map[string]any {
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	last, _ := items[len(items)-1].(map[string]any)
	return last
}

func extractPrefixTexts(parsed map[string]any, proto Protocol) (sysText, firstUser string) {
	if parsed == nil {
		return "", ""
	}
	switch proto {
	case ProtoAnthropicMessages:
		return extractAnyText(parsed["system"]), extractFirstRoleText(parsed["messages"], "user")
	case ProtoOpenAIResponses:
		return extractAnyText(parsed["instructions"]), extractResponsesFirstUser(parsed["input"])
	case ProtoGemini:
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
	return extractFirstRoleText(raw, "user")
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
		if pm, ok := p.(map[string]any); ok {
			if t, ok := pm["text"].(string); ok {
				sb.WriteString(t)
			}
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
