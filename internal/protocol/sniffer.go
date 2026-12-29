package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// UsageSniffer tracks cumulative token counts across non-streaming responses or
// SSE chunks without mutating or failing the client response stream.
type UsageSniffer struct {
	proto        Protocol
	promptTotal  int64
	inputDirect  int64
	outputTokens int64
	cacheRead    int64
	cacheWrite   int64
	reasoning    int64
	hasDirectIn  bool
}

func NewUsageSniffer(proto Protocol) *UsageSniffer {
	return &UsageSniffer{proto: proto}
}

// ObserveJSON parses usage fields from a single JSON response or SSE data line.
// Malformed JSON is silently ignored so the client stream is never disrupted.
func (s *UsageSniffer) ObserveJSON(data []byte) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) < 2 || trimmed[0] != '{' || !bytes.Contains(trimmed, []byte("usage")) {
		return
	}
	switch s.proto {
	case ProtoOpenAIChat:
		s.observeOpenAIChat(trimmed)
	case ProtoOpenAIResponses:
		s.observeOpenAIResponses(trimmed)
	case ProtoAnthropicMessages:
		s.observeAnthropic(trimmed)
	case ProtoGemini:
		s.observeGemini(trimmed)
	}
}

func (s *UsageSniffer) observeOpenAIChat(data []byte) {
	var p struct {
		Usage *struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
			PromptDetails    *struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
			CompletionDetails *struct {
				ReasoningTokens int64 `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(data, &p) != nil || p.Usage == nil {
		return
	}
	s.promptTotal = maxInt64(s.promptTotal, p.Usage.PromptTokens)
	s.outputTokens = maxInt64(s.outputTokens, p.Usage.CompletionTokens)
	if p.Usage.PromptDetails != nil {
		s.cacheRead = maxInt64(s.cacheRead, p.Usage.PromptDetails.CachedTokens)
	}
	if p.Usage.CompletionDetails != nil {
		s.reasoning = maxInt64(s.reasoning, p.Usage.CompletionDetails.ReasoningTokens)
	}
}

func (s *UsageSniffer) observeOpenAIResponses(data []byte) {
	var p struct {
		Usage    *responsesUsage `json:"usage"`
		Response *struct {
			Usage *responsesUsage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &p) != nil {
		return
	}
	u := p.Usage
	if u == nil && p.Response != nil {
		u = p.Response.Usage
	}
	if u == nil {
		return
	}
	s.promptTotal = maxInt64(s.promptTotal, u.InputTokens)
	s.outputTokens = maxInt64(s.outputTokens, u.OutputTokens)
	if u.InputDetails != nil {
		s.cacheRead = maxInt64(s.cacheRead, u.InputDetails.CachedTokens)
	}
	if u.OutputDetails != nil {
		s.reasoning = maxInt64(s.reasoning, u.OutputDetails.ReasoningTokens)
	}
}

type responsesUsage struct {
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
	InputDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (s *UsageSniffer) observeAnthropic(data []byte) {
	var p struct {
		Usage   *anthropicUsage `json:"usage"`
		Message *struct {
			Usage *anthropicUsage `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(data, &p) != nil {
		return
	}
	u := p.Usage
	if u == nil && p.Message != nil {
		u = p.Message.Usage
	}
	if u == nil {
		return
	}
	s.hasDirectIn = true
	s.inputDirect = maxInt64(s.inputDirect, u.InputTokens)
	s.outputTokens = maxInt64(s.outputTokens, u.OutputTokens)
	s.cacheRead = maxInt64(s.cacheRead, u.CacheReadInputTokens)
	s.cacheWrite = maxInt64(s.cacheWrite, u.CacheCreationInputTokens)
}

type anthropicUsage struct {
	InputTokens              int64 `json:"input_tokens"`
	OutputTokens             int64 `json:"output_tokens"`
	CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
}

func (s *UsageSniffer) observeGemini(data []byte) {
	var p struct {
		UsageMetadata *struct {
			PromptTokenCount        int64 `json:"promptTokenCount"`
			CandidatesTokenCount    int64 `json:"candidatesTokenCount"`
			CachedContentTokenCount int64 `json:"cachedContentTokenCount"`
			ThoughtsTokenCount      int64 `json:"thoughtsTokenCount"`
		} `json:"usageMetadata"`
	}
	if json.Unmarshal(data, &p) != nil || p.UsageMetadata == nil {
		return
	}
	u := p.UsageMetadata
	s.promptTotal = maxInt64(s.promptTotal, u.PromptTokenCount)
	s.outputTokens = maxInt64(s.outputTokens, u.CandidatesTokenCount)
	s.cacheRead = maxInt64(s.cacheRead, u.CachedContentTokenCount)
	s.reasoning = maxInt64(s.reasoning, u.ThoughtsTokenCount)
}

// Usage returns the reconciled token counts:
// - InputTokens excludes cached reads across all 4 protocols.
// - OutputTokens is always inclusive of ReasoningTokens (Gemini thoughtsTokenCount
//   is added to candidatesTokenCount to align with OpenAI and Anthropic billing).
func (s *UsageSniffer) Usage() Usage {
	in := s.inputDirect
	if !s.hasDirectIn {
		in = max(s.promptTotal-s.cacheRead, 0)
	}
	out := s.outputTokens
	if s.proto == ProtoGemini {
		out += s.reasoning
	}
	return Usage{
		InputTokens:      in,
		OutputTokens:     out,
		CacheReadTokens:  s.cacheRead,
		CacheWriteTokens: s.cacheWrite,
		ReasoningTokens:  s.reasoning,
	}
}

func maxInt64(a, b int64) int64 {
	if b > a {
		return b
	}
	return a
}

// PatchRelayJSON applies narrow relay compatibility fixes on SSE or JSON bodies:
// 1) fills missing `"signature": ""` on Anthropic thinking blocks;
// 2) replaces non-standard `null` values ONLY on allowlisted numeric token
//    counter fields inside usage objects with `0` (leaving nullable object or
//    string fields such as prompt_tokens_details or service_tier intact).
// Fast-paths untouched lines without JSON decoding; falls back untouched on error.
func PatchRelayJSON(proto Protocol, data []byte) ([]byte, bool) {
	needsSig := proto == ProtoAnthropicMessages && bytes.Contains(data, []byte(`"thinking"`))
	needsNull := bytes.Contains(data, []byte("null")) && bytes.Contains(data, []byte("usage"))
	if !needsSig && !needsNull {
		return data, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return data, false
	}
	var trailing struct{}
	if !errors.Is(dec.Decode(&trailing), io.EOF) {
		return data, false
	}
	changed := applyRelayPatches(obj, needsSig, needsNull)
	if !changed {
		return data, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return data, false
	}
	return out, true
}

func applyRelayPatches(obj map[string]any, needsSig, needsNull bool) bool {
	changed := false
	if needsSig {
		changed = ensureThinkingSignature(obj) || changed
	}
	if needsNull {
		changed = sanitizeNullUsageCounters(obj) || changed
	}
	return changed
}

func ensureThinkingSignature(obj map[string]any) bool {
	changed := patchThinkingBlock(obj["content_block"])
	if content, ok := obj["content"].([]any); ok {
		for _, item := range content {
			if patchThinkingBlock(item) {
				changed = true
			}
		}
	}
	return changed
}

func patchThinkingBlock(raw any) bool {
	m, ok := raw.(map[string]any)
	if !ok || m["type"] != "thinking" {
		return false
	}
	if _, has := m["signature"]; has {
		return false
	}
	m["signature"] = ""
	return true
}

func sanitizeNullUsageCounters(obj map[string]any) bool {
	changed := zeroMapField(obj, "usage")
	changed = zeroMapField(obj, "usageMetadata") || changed
	changed = zeroNestedUsage(obj, "message") || changed
	changed = zeroNestedUsage(obj, "response") || changed
	return changed
}

func zeroNestedUsage(obj map[string]any, parentKey string) bool {
	parent, ok := obj[parentKey].(map[string]any)
	if !ok {
		return false
	}
	return zeroMapField(parent, "usage")
}

var usageDetailSubfields = []string{
	"prompt_tokens_details",
	"completion_tokens_details",
	"input_tokens_details",
	"output_tokens_details",
}

func zeroMapField(obj map[string]any, field string) bool {
	m, ok := obj[field].(map[string]any)
	if !ok {
		return false
	}
	changed := zeroNilValues(m)
	for _, sub := range usageDetailSubfields {
		if subMap, ok := m[sub].(map[string]any); ok {
			if zeroNilValues(subMap) {
				changed = true
			}
		}
	}
	return changed
}

var numericUsageCounterFields = map[string]struct{}{
	"input_tokens":               {},
	"output_tokens":              {},
	"prompt_tokens":              {},
	"completion_tokens":          {},
	"total_tokens":               {},
	"cache_read_input_tokens":    {},
	"cache_creation_input_tokens": {},
	"cached_tokens":              {},
	"reasoning_tokens":           {},
	"promptTokenCount":           {},
	"candidatesTokenCount":       {},
	"totalTokenCount":            {},
	"cachedContentTokenCount":    {},
	"thoughtsTokenCount":         {},
}

func zeroNilValues(m map[string]any) bool {
	changed := false
	for k, v := range m {
		if v != nil {
			continue
		}
		if _, allow := numericUsageCounterFields[k]; allow {
			m[k] = 0
			changed = true
		}
	}
	return changed
}
