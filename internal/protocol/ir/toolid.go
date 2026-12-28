package ir

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"regexp"
	"strings"
)

const (
	toolIDPrefix    = "tea_tid_v1_"
	toolIDHashPref  = "tea_th1_"
	maxOpenAIToolID = 40
	maxSafeToolID   = 64
)

var safeToolIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// EncodeToolID maps an arbitrary upstream/client tool call ID into a stateless,
// target-safe identifier. Safe IDs already within maxLen pass through untouched;
// otherwise reversible base64url encoding is used when it fits, falling back to
// a deterministic SHA-256 digest when raw is too long to encode reversibly.
func EncodeToolID(raw string, maxLen int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "call_0"
	}
	if maxLen <= 0 {
		maxLen = maxSafeToolID
	}
	if len(trimmed) <= maxLen && safeToolIDRe.MatchString(trimmed) {
		return trimmed
	}
	encoded := toolIDPrefix + base64.RawURLEncoding.EncodeToString([]byte(trimmed))
	if len(encoded) <= maxLen {
		return encoded
	}
	sum := sha256.Sum256([]byte(trimmed))
	hexStr := hex.EncodeToString(sum[:])
	avail := maxLen - len(toolIDHashPref)
	if avail < 8 {
		avail = 8
	}
	if avail > len(hexStr) {
		avail = len(hexStr)
	}
	return toolIDHashPref + hexStr[:avail]
}

// DecodeToolID reverses a tea_tid_v1_<base64url> ID back to its original string.
// Unencoded or hashed IDs pass through unchanged.
func DecodeToolID(id string) string {
	after, ok := strings.CutPrefix(id, toolIDPrefix)
	if !ok || after == "" {
		return id
	}
	raw, err := base64.RawURLEncoding.DecodeString(after)
	if err != nil || len(raw) == 0 {
		return id
	}
	return string(raw)
}

// AlignMessages normalizes cross-protocol message histories before building
// a target vendor request:
//  1. Mid-conversation system messages fold into `<system-reminder>` user blocks
//     when foldMidSystem is true (required by Anthropic and Gemini).
//  2. Tool-call pairing is conservatively repaired: dangling assistant tool_use
//     blocks receive synthetic error tool_result blocks immediately after, and
//     orphan tool_result blocks without a matching preceding tool_use are
//     dropped so strict vendors never fail with HTTP 400.
//  3. Thinking signatures are kept only when Issuer matches targetIssuer (or
//     when targetIssuer is empty), preventing cross-vendor signature rejection.
func AlignMessages(msgs []Message, targetIssuer string, foldMidSystem bool) []Message {
	folded := foldMidConversationSystem(msgs, foldMidSystem)
	repaired := repairToolPairing(folded)
	return filterThinkingSignatures(repaired, targetIssuer)
}

func foldMidConversationSystem(msgs []Message, fold bool) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "system" && fold {
			txt := joinTextParts(m.Parts)
			if txt == "" {
				continue
			}
			out = append(out, Message{
				Role:  "user",
				Parts: []ContentPart{{Kind: PartText, Text: "<system-reminder>\n" + txt + "\n</system-reminder>"}},
			})
			continue
		}
		out = append(out, m)
	}
	return out
}

type toolPairRepairer struct {
	out          []Message
	pendingTools map[string]string
	pendingOrder []string
}

func repairToolPairing(msgs []Message) []Message {
	r := &toolPairRepairer{
		out:          make([]Message, 0, len(msgs)),
		pendingTools: make(map[string]string),
	}
	for _, m := range msgs {
		r.process(m)
	}
	r.flushMissing()
	return r.out
}

func (r *toolPairRepairer) process(m Message) {
	if m.Role == "tool" || hasOnlyToolResults(m.Parts) {
		if kept := filterMatchingToolResults(m.Parts, r.pendingTools); len(kept) > 0 {
			r.out = append(r.out, Message{Role: "tool", Parts: kept})
		}
		return
	}
	r.flushMissing()
	if m.Role == "assistant" {
		r.recordToolUses(m.Parts)
	}
	r.out = append(r.out, m)
}

func (r *toolPairRepairer) recordToolUses(parts []ContentPart) {
	for _, p := range parts {
		if p.Kind == PartToolUse && p.ToolID != "" {
			r.pendingTools[p.ToolID] = p.ToolName
			r.pendingOrder = append(r.pendingOrder, p.ToolID)
		}
	}
}

func (r *toolPairRepairer) flushMissing() {
	if len(r.pendingOrder) == 0 {
		return
	}
	var stubParts []ContentPart
	for _, id := range r.pendingOrder {
		if name, stillMissing := r.pendingTools[id]; stillMissing {
			stubParts = append(stubParts, ContentPart{
				Kind: PartToolResult, ToolID: id, ToolName: name,
				Text: "Tool execution interrupted before result was recorded.", IsError: true,
			})
			delete(r.pendingTools, id)
		}
	}
	r.pendingOrder = nil
	if len(stubParts) > 0 {
		r.out = append(r.out, Message{Role: "tool", Parts: stubParts})
	}
}

func hasOnlyToolResults(parts []ContentPart) bool {
	if len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		if p.Kind != PartToolResult {
			return false
		}
	}
	return true
}

func filterMatchingToolResults(parts []ContentPart, pending map[string]string) []ContentPart {
	var kept []ContentPart
	for _, p := range parts {
		if p.Kind != PartToolResult {
			continue
		}
		if name, ok := pending[p.ToolID]; ok {
			if p.ToolName == "" {
				p.ToolName = name
			}
			delete(pending, p.ToolID)
			kept = append(kept, p)
		}
	}
	return kept
}

func filterThinkingSignatures(msgs []Message, targetIssuer string) []Message {
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		cpParts := make([]ContentPart, len(m.Parts))
		for j, p := range m.Parts {
			if p.Kind == PartThinking && p.Signature != "" && targetIssuer != "" && p.Issuer != "" && p.Issuer != targetIssuer {
				p.Signature = ""
				p.Issuer = ""
			}
			cpParts[j] = p
		}
		out[i] = Message{Role: m.Role, Parts: cpParts}
	}
	return out
}

func joinTextParts(parts []ContentPart) string {
	var sb strings.Builder
	for _, p := range parts {
		if p.Kind == PartText && p.Text != "" {
			if sb.Len() > 0 {
				sb.WriteByte('\n')
			}
			sb.WriteString(p.Text)
		}
	}
	return sb.String()
}
