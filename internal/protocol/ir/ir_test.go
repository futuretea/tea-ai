package ir

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseModelThinkingSuffixAndMapping(t *testing.T) {
	cases := []struct {
		raw       string
		wantBase  string
		wantMode  ThinkingMode
		wantLevel string
		wantBud   int
	}{
		{"anthropic/claude-sonnet-4-6(high)", "anthropic/claude-sonnet-4-6", ThinkingLevel, "high", 0},
		{"group/coding(16384)", "group/coding", ThinkingBudget, "", 16384},
		{"openai/gpt-5(none)", "openai/gpt-5", ThinkingNone, "", 0},
		{"gemini/gemini-2.5-pro(0)", "gemini/gemini-2.5-pro", ThinkingNone, "", 0},
		{"openai/gpt-5(auto)", "openai/gpt-5", ThinkingAuto, "", 0},
		{"vendor/model(unknown)", "vendor/model(unknown)", ThinkingUnset, "", 0},
		{"vendor/model", "vendor/model", ThinkingUnset, "", 0},
	}
	for _, tc := range cases {
		base, spec := ParseModelThinkingSuffix(tc.raw)
		if base != tc.wantBase {
			t.Fatalf("ParseModelThinkingSuffix(%q) base = %q, want %q", tc.raw, base, tc.wantBase)
		}
		if tc.wantMode == ThinkingUnset {
			if spec != nil {
				t.Fatalf("ParseModelThinkingSuffix(%q) expected nil spec, got %+v", tc.raw, spec)
			}
			continue
		}
		if spec == nil || spec.Mode != tc.wantMode || spec.Level != tc.wantLevel || spec.Budget != tc.wantBud {
			t.Fatalf("ParseModelThinkingSuffix(%q) = %+v", tc.raw, spec)
		}
	}

	// Verify native JSON thinking injection enforces max_tokens > budget_tokens on Anthropic.
	anthIn := []byte(`{"model":"claude-sonnet-4-6","max_tokens":4096,"messages":[]}`)
	anthOut, err := ApplyThinkingToNativeJSON(ProtoAnthropicMessages, anthIn, &ThinkingSpec{Mode: ThinkingBudget, Budget: 16384})
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(anthOut, &obj); err != nil {
		t.Fatal(err)
	}
	if intFromAny(obj["max_tokens"]) <= 16384 {
		t.Fatalf("expected max_tokens > 16384, got %v", obj["max_tokens"])
	}
}

func TestToolIDRoundTripAndMessageAlignment(t *testing.T) {
	// Safe short ID passes through untouched; unsafe chars use reversible base64url.
	if got := EncodeToolID("call_abc_123", 40); got != "call_abc_123" {
		t.Fatalf("safe ID mutated: %q", got)
	}
	unsafe := "tool:weird/id.1"
	enc := EncodeToolID(unsafe, 64)
	if !strings.HasPrefix(enc, "tea_tid_v1_") {
		t.Fatalf("expected reversible prefix, got %q", enc)
	}
	if dec := DecodeToolID(enc); dec != unsafe {
		t.Fatalf("DecodeToolID(%q) = %q, want %q", enc, dec, unsafe)
	}
	// Very long ID hashes deterministically within maxLen.
	longID := strings.Repeat("x/", 60)
	hashed := EncodeToolID(longID, 40)
	if len(hashed) > 40 || hashed != EncodeToolID(longID, 40) {
		t.Fatalf("long ID hash invalid: %q (len=%d)", hashed, len(hashed))
	}

	// Alignment: mid-conversation system folds into <system-reminder>, orphan tool_result dropped,
	// dangling tool_use gets synthetic error tool_result, cross-vendor signature stripped.
	msgs := []Message{
		{Role: "user", Parts: []ContentPart{{Kind: PartText, Text: "hi"}}},
		{Role: "tool", Parts: []ContentPart{{Kind: PartToolResult, ToolID: "orphan_1", Text: "stray"}}},
		{Role: "system", Parts: []ContentPart{{Kind: PartText, Text: "stay concise"}}},
		{Role: "assistant", Parts: []ContentPart{
			{Kind: PartThinking, Text: "plan", Signature: "gem_sig_123", Issuer: "gemini"},
			{Kind: PartToolUse, ToolID: "call_1", ToolName: "read", ToolArgs: `{"p":"a.go"}`},
		}},
		{Role: "user", Parts: []ContentPart{{Kind: PartText, Text: "continue"}}},
	}
	aligned := AlignMessages(msgs, "anthropic", true)
	if len(aligned) != 5 {
		t.Fatalf("expected 5 aligned messages (user, reminder, assistant, synthetic tool, user), got %d: %+v", len(aligned), aligned)
	}
	if !strings.Contains(aligned[1].Parts[0].Text, "<system-reminder>") {
		t.Fatalf("mid-conversation system not folded: %+v", aligned[1])
	}
	if aligned[2].Parts[0].Signature != "" {
		t.Fatalf("gemini signature leaked into anthropic target: %+v", aligned[2].Parts[0])
	}
	if aligned[3].Role != "tool" || aligned[3].Parts[0].ToolID != "call_1" || !aligned[3].Parts[0].IsError {
		t.Fatalf("dangling tool_use did not synthesize stub tool_result: %+v", aligned[3])
	}
}

func TestAnthropicCacheControlHostRulesAndMaxFour(t *testing.T) {
	cc1h := &CacheControl{Type: "ephemeral", TTL: "1h"}
	req := &Request{
		Model: "claude-sonnet-4-6",
		System: []SystemPart{
			{Text: "sys-1", CacheControl: cc1h},
		},
		Tools: []ToolDef{
			{Name: "t1", CacheControl: cc1h},
		},
		Messages: []Message{
			{Role: "user", Parts: []ContentPart{{Kind: PartText, Text: "u1", CacheControl: cc1h}}},
			{Role: "assistant", Parts: []ContentPart{
				{Kind: PartThinking, Text: "thought", Signature: "sig", CacheControl: cc1h},
				{Kind: PartText, Text: "   ", CacheControl: cc1h},
				{Kind: PartText, Text: "a1", CacheControl: cc1h},
			}},
			{Role: "user", Parts: []ContentPart{{Kind: PartText, Text: "u2", CacheControl: cc1h}}},
			{Role: "user", Parts: []ContentPart{{Kind: PartText, Text: "u3", CacheControl: cc1h}}},
		},
	}
	raw, err := BuildAnthropicRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	// Count cache_control occurrences and ensure zero on thinking blocks.
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	count := countCacheControls(doc)
	if count > 4 {
		t.Fatalf("expected <=4 cache_control breakpoints, got %d:\n%s", count, string(raw))
	}
	if strings.Contains(string(raw), `"type":"thinking","thinking":"thought","signature":"sig","cache_control"`) {
		t.Fatalf("thinking block improperly received cache_control")
	}

	// 1h -> 5m downgrade helper.
	downgraded, changed := DowngradeAnthropicCacheTTL(raw)
	if !changed || strings.Contains(string(downgraded), `"1h"`) || !strings.Contains(string(downgraded), `"5m"`) {
		t.Fatalf("DowngradeAnthropicCacheTTL failed: changed=%v body=%s", changed, string(downgraded))
	}
}

func countCacheControls(v any) int {
	n := 0
	switch node := v.(type) {
	case map[string]any:
		if node["cache_control"] != nil {
			n++
		}
		for _, child := range node {
			n += countCacheControls(child)
		}
	case []any:
		for _, item := range node {
			n += countCacheControls(item)
		}
	}
	return n
}

func TestStarIRFourByFourMatrixNonStreamAndStream(t *testing.T) {
	allProtos := []Protocol{
		ProtoOpenAIChat,
		ProtoOpenAIResponses,
		ProtoAnthropicMessages,
		ProtoGemini,
	}

	// Build canonical sample requests, non-stream responses, and SSE streams for all 4 protocols.
	sampleReq := &Request{
		Model:  "test-model",
		Stream: true,
		System: []SystemPart{{Text: "You are concise."}},
		Tools: []ToolDef{{
			Name:        "get_weather",
			Description: "fetch weather",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
		}},
		Messages: []Message{
			{Role: "user", Parts: []ContentPart{{Kind: PartText, Text: "Weather in Tokyo?"}}},
			{Role: "assistant", Parts: []ContentPart{
				{Kind: PartThinking, Text: "Need to call tool"},
				{Kind: PartToolUse, ToolID: "call_w1", ToolName: "get_weather", ToolArgs: `{"city":"Tokyo"}`},
			}},
			{Role: "tool", Parts: []ContentPart{
				{Kind: PartToolResult, ToolID: "call_w1", ToolName: "get_weather", Text: `{"temp":22}`},
			}},
		},
		Thinking: &ThinkingSpec{Mode: ThinkingLevel, Level: "medium"},
	}

	sampleResp := &Response{
		ID:         "resp_1",
		Model:      "test-model",
		StopReason: "end_turn",
		Parts: []ContentPart{
			{Kind: PartThinking, Text: "checking result"},
			{Kind: PartText, Text: "Tokyo is 22C."},
		},
		Usage: Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 40},
	}

	// Verify all 16 (4x4) request translations, response translations, and SSE stream translations.
	for _, from := range allProtos {
		srcReq, err := buildRequest(from, sampleReq)
		if err != nil {
			t.Fatalf("build sample req %s: %v", from, err)
		}
		srcResp, err := encodeResponse(from, sampleResp)
		if err != nil {
			t.Fatalf("encode sample resp %s: %v", from, err)
		}
		srcSSE := encodeSampleSSE(t, from)

		for _, to := range allProtos {
			// 1. Request translation
			dstReq, isStream, err := TranslateRequest(from, to, srcReq, "target-model", nil, true)
			if err != nil || !isStream {
				t.Fatalf("TranslateRequest(%s->%s) err=%v stream=%v", from, to, err, isStream)
			}
			parsedBack, err := parseRequest(to, dstReq, "target-model", true)
			if err != nil || len(parsedBack.Messages) < 3 {
				t.Fatalf("roundtrip request(%s->%s) failed: err=%v msgs=%d", from, to, err, len(parsedBack.Messages))
			}

			// 2. Non-stream response translation
			dstResp, usage, err := TranslateResponse(from, to, srcResp, "target-model")
			if err != nil {
				t.Fatalf("TranslateResponse(%s->%s) err=%v", from, to, err)
			}
			if usage.InputTokens != 100 || usage.OutputTokens != 20 || usage.CacheReadTokens != 40 {
				t.Fatalf("usage drift (%s->%s): %+v", from, to, usage)
			}
			decBack, err := decodeResponse(to, dstResp, "target-model")
			if err != nil || !strings.Contains(joinTextParts(decBack.Parts), "Tokyo is 22C.") {
				t.Fatalf("roundtrip response(%s->%s) lost text: err=%v parts=%+v", from, to, err, decBack.Parts)
			}

			// 3. Streaming SSE translation (from upstream `from` to client `to`), verified via round-trip decode.
			tr, err := NewStreamTranslator(from, to, "target-model")
			if err != nil {
				t.Fatalf("NewStreamTranslator(%s->%s): %v", from, to, err)
			}
			var combined strings.Builder
			for _, payload := range srcSSE {
				frames, _ := tr.FeedData(payload)
				for _, f := range frames {
					combined.Write(f)
				}
			}
			for _, f := range tr.Flush() {
				combined.Write(f)
			}
			gotText, gotThink, gotUsage := decodeStreamSummary(t, to, combined.String())
			if gotText != "Hello world" {
				t.Fatalf("stream translation(%s->%s) text=%q, want %q\nraw:\n%s", from, to, gotText, "Hello world", combined.String())
			}
			if gotThink != "think..." {
				t.Fatalf("stream translation(%s->%s) thinking=%q, want %q", from, to, gotThink, "think...")
			}
			if gotUsage.OutputTokens != 15 || tr.Usage().OutputTokens != 15 {
				t.Fatalf("stream translation(%s->%s) usage got=%+v tr=%+v, want output=15", from, to, gotUsage, tr.Usage())
			}
		}
	}
}

func decodeStreamSummary(t *testing.T, proto Protocol, sse string) (string, string, Usage) {
	t.Helper()
	dec, err := newDecoder(proto, "target-model")
	if err != nil {
		t.Fatal(err)
	}
	var text, think strings.Builder
	var usage Usage
	for _, line := range strings.Split(sse, "\n") {
		if after, ok := strings.CutPrefix(line, "data: "); ok {
			for _, ev := range dec.DecodeData([]byte(after)) {
				switch ev.Type {
				case EventTextDelta:
					text.WriteString(ev.Text)
				case EventThinkingDelta:
					think.WriteString(ev.Text)
				case EventUsage:
					if ev.Usage != nil {
						usage = mergeUsage(usage, *ev.Usage)
					}
				case EventStart, EventThinkingSig, EventToolStart, EventToolDelta, EventDone, EventError:
				}
			}
		}
	}
	return text.String(), think.String(), usage
}

func encodeSampleSSE(t *testing.T, proto Protocol) [][]byte {
	t.Helper()
	enc, err := newEncoder(proto, "test-model")
	if err != nil {
		t.Fatal(err)
	}
	u := Usage{InputTokens: 50, OutputTokens: 15, CacheReadTokens: 10}
	events := []StreamEvent{
		{Type: EventStart, ID: "s1", Model: "test-model"},
		{Type: EventThinkingDelta, Text: "think..."},
		{Type: EventTextDelta, Text: "Hello "},
		{Type: EventTextDelta, Text: "world"},
		{Type: EventUsage, Usage: &u},
		{Type: EventDone, StopReason: "end_turn"},
	}
	var payloads [][]byte
	for _, ev := range events {
		for _, frame := range enc.Encode(ev) {
			for _, line := range strings.Split(string(frame), "\n") {
				if after, ok := strings.CutPrefix(line, "data: "); ok {
					payloads = append(payloads, []byte(after))
				}
			}
		}
	}
	return payloads
}

func FuzzToolIDAndThinkingSuffix(f *testing.F) {
	f.Add("call_123", "anthropic/claude(high)")
	f.Add("weird:tool/id.9", "group/daily(16384)")
	f.Add(strings.Repeat("a/b", 30), "openai/gpt-5(none)")
	f.Fuzz(func(t *testing.T, rawID, rawModel string) {
		enc := EncodeToolID(rawID, 40)
		if len(enc) > 40 || enc == "" {
			t.Fatalf("EncodeToolID(%q, 40) invalid len: %q", rawID, enc)
		}
		if !safeToolIDRe.MatchString(enc) {
			t.Fatalf("EncodeToolID(%q, 40) emitted unsafe chars: %q", rawID, enc)
		}
		if strings.HasPrefix(enc, toolIDPrefix) {
			if dec := DecodeToolID(enc); dec != strings.TrimSpace(rawID) {
				t.Fatalf("reversible ToolID mismatch: got %q want %q", dec, strings.TrimSpace(rawID))
			}
		}
		base, _ := ParseModelThinkingSuffix(rawModel)
		if base == "" && strings.TrimSpace(rawModel) != "" {
			t.Fatalf("ParseModelThinkingSuffix(%q) returned empty base", rawModel)
		}
	})
}

func TestGeminiIDlessToolPairingTextThoughtSignatureAndAnthropicSignatureIsolation(t *testing.T) {
	// 1. Gemini standard tool calls without `id` must match functionResponse by tool name FIFO.
	gemReq := `{
		"contents": [
			{"role":"user","parts":[{"text":"check weather"}]},
			{"role":"model","parts":[{"functionCall":{"name":"get_weather","args":{"city":"Tokyo"}}}]},
			{"role":"user","parts":[{"functionResponse":{"name":"get_weather","response":{"temp":21}}}]}
		]
	}`
	parsed, err := ParseGeminiRequest([]byte(gemReq), "gemini-2.5-pro", false)
	if err != nil {
		t.Fatal(err)
	}
	aligned := AlignMessages(parsed.Messages, "anthropic", true)
	if len(aligned) != 3 || aligned[2].Role != "tool" || aligned[2].Parts[0].IsError {
		t.Fatalf("ID-less Gemini tool_result dropped or turned into error stub: %+v", aligned)
	}

	// 2. Gemini non-thought answer text carrying thoughtSignature must stay PartText.
	gemResp := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Final answer","thoughtSignature":"gem_sig_xyz"}]},"finishReason":"STOP"}]}`
	dec, err := DecodeGeminiResponse([]byte(gemResp), "gemini-2.5-pro")
	if err != nil {
		t.Fatal(err)
	}
	if len(dec.Parts) != 1 || dec.Parts[0].Kind != PartText || dec.Parts[0].Text != "Final answer" {
		t.Fatalf("regular Gemini text with thoughtSignature misclassified: %+v", dec.Parts)
	}

	// 3. Gemini thoughtSignature must NOT leak into Anthropic response/SSE or outbound requests.
	tr, err := NewStreamTranslator(ProtoGemini, ProtoAnthropicMessages, "claude-sonnet-4-6")
	if err != nil {
		t.Fatal(err)
	}
	frames, _ := tr.FeedData([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"hmm","thoughtSignature":"gem_secret_sig"}]}}]}`))
	var sb strings.Builder
	for _, f := range frames {
		sb.Write(f)
	}
	if strings.Contains(sb.String(), "gem_secret_sig") {
		t.Fatalf("Gemini thoughtSignature leaked into Anthropic SSE: %s", sb.String())
	}
	// Unsigned cross-protocol thinking blocks must be omitted from outbound Anthropic requests.
	anthReq, err := BuildAnthropicRequest(&Request{
		Model: "claude-sonnet-4-6",
		Messages: []Message{
			{Role: "user", Parts: []ContentPart{{Kind: PartText, Text: "hi"}}},
			{Role: "assistant", Parts: []ContentPart{
				{Kind: PartThinking, Text: "deepseek thought", Issuer: "openai"},
				{Kind: PartText, Text: "answer"},
			}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(anthReq), `"type":"thinking"`) {
		t.Fatalf("unsigned cross-protocol thinking block emitted in Anthropic request: %s", string(anthReq))
	}
}
