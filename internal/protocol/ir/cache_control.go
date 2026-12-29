package ir

import (
	"bytes"
	"encoding/json"
	"strings"
)

const maxAnthropicCacheBreakpoints = 4

func parseCacheControl(raw any) *CacheControl {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	t := strVal(m["type"])
	if t == "" {
		return nil
	}
	return &CacheControl{Type: t, TTL: strVal(m["ttl"])}
}

func cacheControlMap(cc *CacheControl) map[string]any {
	m := map[string]any{"type": cc.Type}
	if cc.TTL != "" {
		m["ttl"] = cc.TTL
	}
	return m
}

// EnforceAnthropicCacheControlRules strips cache_control from forbidden hosts
// (thinking, redacted_thinking, empty text blocks) and caps the total number
// of cache_control breakpoints across system, tools, and messages at 4
// (preserving system/tools and the most recent message breakpoints).
func EnforceAnthropicCacheControlRules(payload map[string]any) {
	if payload == nil {
		return
	}
	prefix := collectSystemAndToolCacheSlots(payload)
	msgSlots := collectMessageCacheSlots(payload["messages"])
	trimExcessCacheSlots(prefix, msgSlots)
}

func collectSystemAndToolCacheSlots(payload map[string]any) []map[string]any {
	var slots []map[string]any
	if sys, ok := payload["system"].([]any); ok {
		slots = append(slots, collectAndSanitizeBlocks(sys)...)
	}
	if tools, ok := payload["tools"].([]any); ok {
		for _, item := range tools {
			if m, ok := item.(map[string]any); ok && m["cache_control"] != nil {
				slots = append(slots, m)
			}
		}
	}
	return slots
}

func collectMessageCacheSlots(raw any) []map[string]any {
	msgs, ok := raw.([]any)
	if !ok {
		return nil
	}
	var slots []map[string]any
	for _, item := range msgs {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if blocks, ok := m["content"].([]any); ok {
			slots = append(slots, collectAndSanitizeBlocks(blocks)...)
		}
	}
	return slots
}

func trimExcessCacheSlots(prefix, msgSlots []map[string]any) {
	total := len(prefix) + len(msgSlots)
	if total <= maxAnthropicCacheBreakpoints {
		return
	}
	excess := total - maxAnthropicCacheBreakpoints
	// Drop earliest message breakpoints first so stable system+tools prefixes
	// and the most recent message breakpoints are preserved.
	for i := 0; i < len(msgSlots) && excess > 0; i++ {
		delete(msgSlots[i], "cache_control")
		excess--
	}
	for i := len(prefix) - 1; i >= 0 && excess > 0; i-- {
		delete(prefix[i], "cache_control")
		excess--
	}
}

func collectAndSanitizeBlocks(blocks []any) []map[string]any {
	var slots []map[string]any
	for _, b := range blocks {
		m, ok := b.(map[string]any)
		if !ok || m["cache_control"] == nil {
			continue
		}
		if !isValidCacheControlHost(m) {
			delete(m, "cache_control")
			continue
		}
		slots = append(slots, m)
	}
	return slots
}

func isValidCacheControlHost(block map[string]any) bool {
	bType, _ := block["type"].(string)
	switch bType {
	case "thinking", "redacted_thinking":
		return false
	case "text":
		txt, _ := block["text"].(string)
		return strings.TrimSpace(txt) != ""
	default:
		return bType != ""
	}
}

// DowngradeAnthropicCacheTTL rewrites any `"ttl": "1h"` inside `cache_control`
// objects to `"ttl": "5m"` (used as an automatic one-shot retry when a relay
// rejects 1h extended prompt-cache TTL with HTTP 400).
func DowngradeAnthropicCacheTTL(body []byte) ([]byte, bool) {
	if !bytes.Contains(body, []byte(`"1h"`)) || !bytes.Contains(body, []byte(`cache_control`)) {
		return body, false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil || root == nil {
		return body, false
	}
	if !walkDowngradeTTL(root) {
		return body, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return body, false
	}
	return out, true
}

func walkDowngradeTTL(v any) bool {
	changed := false
	switch node := v.(type) {
	case map[string]any:
		if cc, ok := node["cache_control"].(map[string]any); ok {
			if ttl, _ := cc["ttl"].(string); strings.EqualFold(ttl, "1h") {
				cc["ttl"] = "5m"
				changed = true
			}
		}
		for _, child := range node {
			if walkDowngradeTTL(child) {
				changed = true
			}
		}
	case []any:
		for _, item := range node {
			if walkDowngradeTTL(item) {
				changed = true
			}
		}
	}
	return changed
}
