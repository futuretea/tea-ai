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
	raw, err := buildAnthropicRequest(req)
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
	var acc usageAccumulator
	for _, line := range strings.Split(sse, "\n") {
		after, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		trimmed := strings.TrimSpace(after)
		if trimmed == "" || trimmed == "[DONE]" {
			continue
		}
		var evMap map[string]any
		if json.Unmarshal([]byte(trimmed), &evMap) != nil || evMap == nil {
			continue
		}
		for _, ev := range dec.DecodeEvent(evMap) {
			switch ev.Type {
			case EventTextDelta:
				text.WriteString(ev.Text)
			case EventThinkingDelta:
				think.WriteString(ev.Text)
			case EventUsage:
				if ev.rawUsage != nil {
					acc.observe(*ev.rawUsage)
				}
			case EventStart, EventThinkingSig, EventToolStart, EventToolDelta, EventDone, EventError:
			}
		}
	}
	return text.String(), think.String(), acc.reconciled()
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
	parsed, err := parseGeminiRequest([]byte(gemReq), "gemini-2.5-pro", false)
	if err != nil {
		t.Fatal(err)
	}
	aligned := AlignMessages(parsed.Messages, "anthropic", true)
	if len(aligned) != 3 || aligned[2].Role != "tool" || aligned[2].Parts[0].IsError {
		t.Fatalf("ID-less Gemini tool_result dropped or turned into error stub: %+v", aligned)
	}

	// 2. Gemini non-thought answer text carrying thoughtSignature must stay PartText.
	gemResp := `{"candidates":[{"content":{"role":"model","parts":[{"text":"Final answer","thoughtSignature":"gem_sig_xyz"}]},"finishReason":"STOP"}]}`
	dec, err := decodeGeminiResponse([]byte(gemResp), "gemini-2.5-pro")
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
	anthReq, err := buildAnthropicRequest(&Request{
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

func TestIRBatch2StreamPrecisionThinkingToolChoiceAndCacheControl(t *testing.T) {
	// P1-12 + P1-13: Interleaved parallel OpenAI Chat tool calls + duplicate tool_start + interleaved text -> Anthropic SSE must not drop tool 1 args.
	trOA2Anth, err := NewStreamTranslator(ProtoOpenAIChat, ProtoAnthropicMessages, "claude-sonnet-4-6")
	if err != nil {
		t.Fatal(err)
	}
	oaChunks := []string{
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_0","function":{"name":"weather","arguments":""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"call_1","function":{"name":"clock","arguments":""}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_0","function":{"name":"weather","arguments":"{\"city\":\"NYC\"}"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"content":"checking..."}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"tz\":\"UTC\"}"}}]}}]}`,
		`{"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`,
	}
	var anthOut strings.Builder
	for _, c := range oaChunks {
		frames, _ := trOA2Anth.FeedData([]byte(c))
		for _, f := range frames {
			anthOut.Write(f)
		}
	}
	for _, f := range trOA2Anth.Flush() {
		anthOut.Write(f)
	}
	rendered := anthOut.String()
	if strings.Count(rendered, `"type":"tool_use"`) != 2 || !strings.Contains(rendered, `\"city\":\"NYC\"`) || !strings.Contains(rendered, `\"tz\":\"UTC\"`) {
		t.Fatalf("parallel tool isolation failed across interleaved text:\n%s", rendered)
	}

	// P1-14: Gemini multi-chunk unnamed functionCalls get unique IDs gem_call_0 & gem_call_1.
	gemDec := &geminiStreamDecoder{model: "gemini-2.5-pro"}
	var gemChunk1, gemChunk2 map[string]any
	_ = json.Unmarshal([]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"fn_a","args":{}}}]}}]}`), &gemChunk1)
	_ = json.Unmarshal([]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"name":"fn_b","args":{}}}]}}]}`), &gemChunk2)
	ev1 := gemDec.DecodeEvent(gemChunk1)
	ev2 := gemDec.DecodeEvent(gemChunk2)
	if len(ev1) == 0 || len(ev2) == 0 || ev1[0].ToolID == ev2[0].ToolID {
		t.Fatalf("Gemini multi-chunk tool IDs collided: %+v vs %+v", ev1, ev2)
	}

	// P1-15 + post-done encoder guard: all 4 decoders catch overloaded_error; all 4 encoders ignore post-done/post-error EventToolStart without panicking.
	for _, proto := range []Protocol{ProtoOpenAIChat, ProtoOpenAIResponses, ProtoAnthropicMessages, ProtoGemini} {
		tr, _ := NewStreamTranslator(proto, ProtoOpenAIChat, "m")
		if _, _ = tr.FeedData([]byte(`{"type":"overloaded_error","message":"busy"}`)); !tr.InlineError() {
			t.Fatalf("decoder %s missed overloaded_error", proto)
		}
		enc, _ := newEncoder(proto, "m")
		enc.Encode(StreamEvent{Type: EventToolStart, Index: 0, ToolID: "t0", ToolName: "fn"})
		enc.Encode(StreamEvent{Type: EventDone, StopReason: "tool_use"})
		if trailing := enc.Encode(StreamEvent{Type: EventToolStart, Index: 1, ToolID: "t1", ToolName: "late"}); len(trailing) != 0 {
			t.Fatalf("encoder %s emitted %d frames after EventDone", proto, len(trailing))
		}
		encErr, _ := newEncoder(proto, "m")
		encErr.Encode(StreamEvent{Type: EventError, ErrorType: "err", ErrorMessage: "boom"})
		if trailing := encErr.Encode(StreamEvent{Type: EventTextDelta, Text: "late"}); len(trailing) != 0 {
			t.Fatalf("encoder %s emitted %d frames after EventError", proto, len(trailing))
		}
	}

	// P1-16: applyThinkingAnthropic enforces budget >= 1024 and strips incompatible sampling params.
	patched, err := ApplyThinkingToNativeJSON(ProtoAnthropicMessages,
		[]byte(`{"model":"claude-sonnet-4-6","temperature":0.5,"top_p":0.8,"top_k":40,"messages":[{"role":"user","content":"hi"}]}`),
		&ThinkingSpec{Mode: ThinkingBudget, Budget: 256})
	if err != nil {
		t.Fatal(err)
	}
	var anthMap map[string]any
	_ = json.Unmarshal(patched, &anthMap)
	if _, has := anthMap["temperature"]; has || anthMap["top_p"] != nil || anthMap["top_k"] != nil || intFromAny(anthMap["thinking"].(map[string]any)["budget_tokens"]) != 1024 {
		t.Fatalf("applyThinkingAnthropic invalid result: %s", string(patched))
	}

	// P1-17: openAIResponsesStreamEncoder includes reasoning + message + function_call in response.completed.response.output.
	tr2Resp, _ := NewStreamTranslator(ProtoAnthropicMessages, ProtoOpenAIResponses, "gpt-5")
	var completedResp map[string]any
	for _, line := range []string{
		`{"type":"message_start","message":{"id":"msg_1","model":"claude-sonnet-4-6"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"plan"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"hello"}}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu_1","name":"ping","input":{}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
	} {
		fs, _ := tr2Resp.FeedData([]byte(line))
		for _, f := range fs {
			if strings.Contains(string(f), "event: response.completed\n") {
				if _, data, ok := strings.Cut(string(f), "data: "); ok {
					_ = json.Unmarshal([]byte(strings.TrimSpace(data)), &completedResp)
				}
			}
		}
	}
	outItems, _ := completedResp["response"].(map[string]any)["output"].([]any)
	if len(outItems) != 3 || strVal(outItems[0].(map[string]any)["type"]) != "reasoning" || strVal(outItems[1].(map[string]any)["type"]) != "message" || strVal(outItems[2].(map[string]any)["type"]) != "function_call" {
		t.Fatalf("response.completed output = %+v", outItems)
	}

	// P1-18: Anthropic 0-arg tool -> OpenAI Chat SSE emits valid "{}" arguments.
	trAnth2OA, _ := NewStreamTranslator(ProtoAnthropicMessages, ProtoOpenAIChat, "gpt-5")
	var chatOut strings.Builder
	for _, line := range []string{
		`{"type":"message_start","message":{"id":"msg_2","model":"claude-sonnet-4-6"}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"tu_zero","name":"get_time","input":{}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`,
	} {
		fs, _ := trAnth2OA.FeedData([]byte(line))
		for _, f := range fs {
			chatOut.Write(f)
		}
	}
	if !strings.Contains(chatOut.String(), `"arguments":"{}"`) {
		t.Fatalf("0-arg tool missing {} in OpenAI Chat stream:\n%s", chatOut.String())
	}

	// P1-19: Gemini ToolChoice bidirectional round-trip.
	for _, tc := range []*ToolChoice{{Mode: "auto"}, {Mode: "none"}, {Mode: "required"}, {Mode: "tool", Name: "lookup_weather"}} {
		built, err := buildGeminiRequest(&Request{Model: "gemini-2.5-pro", Messages: []Message{{Role: "user", Parts: []ContentPart{{Kind: PartText, Text: "hi"}}}}, ToolChoice: tc})
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parseGeminiRequest(built, "gemini-2.5-pro", false)
		if err != nil || parsed.ToolChoice == nil || parsed.ToolChoice.Mode != tc.Mode || parsed.ToolChoice.Name != tc.Name {
			t.Fatalf("Gemini ToolChoice round-trip mismatch: got %+v, want %+v (err=%v)", parsed.ToolChoice, tc, err)
		}
	}

	// P2-16: parseResponsesRoleMessage merges consecutive assistant items.
	parsedRespReq, err := parseOpenAIResponsesRequest([]byte(`{"model":"gpt-5","input":[{"type":"reasoning","summary":[{"text":"think"}]},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"part1"}]},{"type":"function_call","call_id":"c1","name":"fn","arguments":"{}"}]}`))
	if err != nil || len(parsedRespReq.Messages) != 1 || len(parsedRespReq.Messages[0].Parts) != 3 {
		t.Fatalf("consecutive assistant items not merged: %+v (err=%v)", parsedRespReq.Messages, err)
	}

	// P2-18: EnforceAnthropicCacheControlRules drops earliest message slots before system/tools.
	payload := map[string]any{
		"system": []any{map[string]any{"type": "text", "text": "sys", "cache_control": map[string]any{"type": "ephemeral"}}},
		"tools":  []any{map[string]any{"name": "t1", "cache_control": map[string]any{"type": "ephemeral"}}},
		"messages": []any{
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "m1", "cache_control": map[string]any{"type": "ephemeral"}}}},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "m2", "cache_control": map[string]any{"type": "ephemeral"}}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "m3", "cache_control": map[string]any{"type": "ephemeral"}}}},
		},
	}
	EnforceAnthropicCacheControlRules(payload)
	sysCC := payload["system"].([]any)[0].(map[string]any)["cache_control"]
	toolCC := payload["tools"].([]any)[0].(map[string]any)["cache_control"]
	m1CC := payload["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["cache_control"]
	m3CC := payload["messages"].([]any)[2].(map[string]any)["content"].([]any)[0].(map[string]any)["cache_control"]
	if sysCC == nil || toolCC == nil || m3CC == nil || m1CC != nil {
		t.Fatalf("cache_control trim wrong: sys=%v tool=%v m1=%v m3=%v", sysCC, toolCC, m1CC, m3CC)
	}
}

func parseSSEDataJSON(frames [][]byte) []map[string]any {
	var docs []map[string]any
	for _, frame := range frames {
		for _, line := range strings.Split(string(frame), "\n") {
			after, ok := strings.CutPrefix(line, "data: ")
			if !ok {
				continue
			}
			trimmed := strings.TrimSpace(after)
			if trimmed == "" || trimmed == "[DONE]" {
				continue
			}
			var doc map[string]any
			if json.Unmarshal([]byte(trimmed), &doc) == nil && doc != nil {
				docs = append(docs, doc)
			}
		}
	}
	return docs
}

func TestStreamTranslatorMultiChunkCachedTokensNoDoubleCount(t *testing.T) {
	chunks := []string{
		`{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hello"}}],"usage":{"prompt_tokens":100,"completion_tokens":5}}`,
		`{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":80}}}`,
		`[DONE]`,
	}

	feedAll := func(t *testing.T, to Protocol) (*StreamTranslator, []map[string]any) {
		t.Helper()
		tr, err := NewStreamTranslator(ProtoOpenAIChat, to, "gpt-4o")
		if err != nil {
			t.Fatalf("NewStreamTranslator(openai-chat->%s): %v", to, err)
		}
		var frames [][]byte
		for _, c := range chunks {
			fs, _ := tr.FeedData([]byte(c))
			frames = append(frames, fs...)
		}
		frames = append(frames, tr.Flush()...)
		return tr, parseSSEDataJSON(frames)
	}

	assertTranslatorUsage := func(t *testing.T, tr *StreamTranslator) {
		t.Helper()
		u := tr.Usage()
		if u.InputTokens != 20 || u.CacheReadTokens != 80 || u.OutputTokens != 10 {
			t.Errorf("tr.Usage() = %+v, want InputTokens=20 CacheReadTokens=80 OutputTokens=10 (total prompt=100, not double-counted 180)", u)
		}
	}

	t.Run("openai_chat_to_openai_chat", func(t *testing.T) {
		tr, docs := feedAll(t, ProtoOpenAIChat)
		assertTranslatorUsage(t, tr)

		var usageMap map[string]any
		for _, doc := range docs {
			if u, ok := doc["usage"].(map[string]any); ok {
				usageMap = u
			}
		}
		if usageMap == nil {
			t.Fatalf("emitted OpenAI Chat SSE missing usage frame; docs=%+v", docs)
		}
		if got := intFromAny(usageMap["prompt_tokens"]); got != 100 {
			t.Errorf("wire usage.prompt_tokens = %d, want 100 (must not double-count cached tokens)", got)
		}
		if got := intFromAny(usageMap["completion_tokens"]); got != 10 {
			t.Errorf("wire usage.completion_tokens = %d, want 10", got)
		}
		pd, _ := usageMap["prompt_tokens_details"].(map[string]any)
		if got := intFromAny(pd["cached_tokens"]); got != 80 {
			t.Errorf("wire usage.prompt_tokens_details.cached_tokens = %d, want 80", got)
		}
	})

	t.Run("openai_chat_to_anthropic", func(t *testing.T) {
		tr, docs := feedAll(t, ProtoAnthropicMessages)
		assertTranslatorUsage(t, tr)

		var usageMap map[string]any
		for _, doc := range docs {
			if strVal(doc["type"]) == "message_delta" {
				if u, ok := doc["usage"].(map[string]any); ok {
					usageMap = u
				}
			}
		}
		if usageMap == nil {
			t.Fatalf("emitted Anthropic SSE missing message_delta usage frame; docs=%+v", docs)
		}
		if got := intFromAny(usageMap["input_tokens"]); got != 20 {
			t.Errorf("wire message_delta usage.input_tokens = %d, want 20", got)
		}
		if got := intFromAny(usageMap["cache_read_input_tokens"]); got != 80 {
			t.Errorf("wire message_delta usage.cache_read_input_tokens = %d, want 80", got)
		}
		if got := intFromAny(usageMap["output_tokens"]); got != 10 {
			t.Errorf("wire message_delta usage.output_tokens = %d, want 10", got)
		}
	})

	t.Run("openai_chat_to_gemini", func(t *testing.T) {
		tr, docs := feedAll(t, ProtoGemini)
		assertTranslatorUsage(t, tr)

		var um map[string]any
		for _, doc := range docs {
			if m, ok := doc["usageMetadata"].(map[string]any); ok {
				um = m
			}
		}
		if um == nil {
			t.Fatalf("emitted Gemini SSE missing usageMetadata frame; docs=%+v", docs)
		}
		if got := intFromAny(um["promptTokenCount"]); got != 100 {
			t.Errorf("wire usageMetadata.promptTokenCount = %d, want 100", got)
		}
		if got := intFromAny(um["cachedContentTokenCount"]); got != 80 {
			t.Errorf("wire usageMetadata.cachedContentTokenCount = %d, want 80", got)
		}
		if got := intFromAny(um["candidatesTokenCount"]); got != 10 {
			t.Errorf("wire usageMetadata.candidatesTokenCount = %d, want 10", got)
		}
	})
}

func TestStreamTranslatorIgnoresTrailingChunksAfterTerminalState(t *testing.T) {
	bogusTrailing := []byte(`{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"late ghost"}}],"usage":{"prompt_tokens":99999,"completion_tokens":99999}}`)

	t.Run("after_done", func(t *testing.T) {
		tr, err := NewStreamTranslator(ProtoOpenAIChat, ProtoOpenAIChat, "gpt-4o")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = tr.FeedData([]byte(`{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
		_, _ = tr.FeedData([]byte(`[DONE]`))

		usageBefore := tr.Usage()
		subBefore := tr.SubstantiveSeen()
		if usageBefore.InputTokens != 10 || usageBefore.OutputTokens != 5 || !subBefore {
			t.Fatalf("unexpected pre-trailing state: usage=%+v substantive=%v", usageBefore, subBefore)
		}

		frames, substantive := tr.FeedData(bogusTrailing)
		if len(frames) != 0 {
			t.Errorf("trailing FeedData after Done emitted %d frames, want 0", len(frames))
		}
		if substantive {
			t.Errorf("trailing FeedData after Done reported substantive=true, want false")
		}
		if got := tr.Usage(); got != usageBefore {
			t.Errorf("tr.Usage() mutated after Done: got %+v, want %+v", got, usageBefore)
		}
		if tr.SubstantiveSeen() != subBefore {
			t.Errorf("tr.SubstantiveSeen() mutated after Done: got %v, want %v", tr.SubstantiveSeen(), subBefore)
		}
		if flushFrames := tr.Flush(); len(flushFrames) != 0 {
			t.Errorf("Flush() after Done emitted %d frames, want 0", len(flushFrames))
		}
	})

	t.Run("after_inline_error_before_text", func(t *testing.T) {
		tr, err := NewStreamTranslator(ProtoOpenAIChat, ProtoAnthropicMessages, "claude-sonnet-4-6")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = tr.FeedData([]byte(`{"error":{"type":"overloaded_error","message":"upstream overloaded"}}`))
		if !tr.InlineError() {
			t.Fatalf("expected InlineError() == true after error payload")
		}

		usageBefore := tr.Usage()
		subBefore := tr.SubstantiveSeen()

		frames, substantive := tr.FeedData(bogusTrailing)
		if len(frames) != 0 {
			t.Errorf("trailing FeedData after EventError emitted %d frames, want 0", len(frames))
		}
		if substantive {
			t.Errorf("trailing FeedData after EventError reported substantive=true, want false")
		}
		if got := tr.Usage(); got != usageBefore {
			t.Errorf("tr.Usage() mutated after EventError: got %+v, want %+v", got, usageBefore)
		}
		if tr.SubstantiveSeen() != subBefore {
			t.Errorf("tr.SubstantiveSeen() mutated after EventError: got %v, want %v", tr.SubstantiveSeen(), subBefore)
		}
		if flushFrames := tr.Flush(); len(flushFrames) != 0 {
			t.Errorf("Flush() after EventError emitted %d frames, want 0", len(flushFrames))
		}
	})

	t.Run("after_text_then_inline_error", func(t *testing.T) {
		tr, err := NewStreamTranslator(ProtoOpenAIChat, ProtoOpenAIChat, "gpt-4o")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = tr.FeedData([]byte(`{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"partial"}}],"usage":{"prompt_tokens":12,"completion_tokens":3}}`))
		_, _ = tr.FeedData([]byte(`{"error":{"type":"overloaded_error","message":"midstream failure"}}`))
		if !tr.InlineError() {
			t.Fatalf("expected InlineError() == true after midstream error payload")
		}

		usageBefore := tr.Usage()
		subBefore := tr.SubstantiveSeen()

		frames, substantive := tr.FeedData(bogusTrailing)
		if len(frames) != 0 {
			t.Errorf("trailing FeedData after EventError emitted %d frames, want 0", len(frames))
		}
		if substantive {
			t.Errorf("trailing FeedData after EventError reported substantive=true, want false")
		}
		if got := tr.Usage(); got != usageBefore {
			t.Errorf("tr.Usage() mutated after EventError: got %+v, want %+v", got, usageBefore)
		}
		if tr.SubstantiveSeen() != subBefore {
			t.Errorf("tr.SubstantiveSeen() mutated after EventError: got %v, want %v", tr.SubstantiveSeen(), subBefore)
		}
		if flushFrames := tr.Flush(); len(flushFrames) != 0 {
			t.Errorf("Flush() after EventError emitted %d frames, want 0", len(flushFrames))
		}
	})
}

func TestUsageJSONTagsMatchWireContract(t *testing.T) {
	raw, err := json.Marshal(Usage{
		InputTokens:      12,
		OutputTokens:     34,
		CacheReadTokens:  56,
		CacheWriteTokens: 78,
		ReasoningTokens:  90,
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]int{
		"input_tokens":       12,
		"output_tokens":      34,
		"cache_read_tokens":  56,
		"cache_write_tokens": 78,
		"reasoning_tokens":   90,
	}
	for k, w := range want {
		if intFromAny(got[k]) != w {
			t.Fatalf("Usage JSON field %q = %v, want %d (raw=%s)", k, got[k], w, string(raw))
		}
	}

	// Zero optional fields must be omitted via omitempty.
	rawMin, err := json.Marshal(Usage{InputTokens: 1, OutputTokens: 2})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawMin), "cache_read_tokens") || strings.Contains(string(rawMin), "cache_write_tokens") || strings.Contains(string(rawMin), "reasoning_tokens") {
		t.Fatalf("zero optional fields not omitted: %s", string(rawMin))
	}
}

func TestIsInlineErrorJSONAndExtractErrorMessageJSON(t *testing.T) {
	posCases := []struct {
		payload string
		wantMsg string
	}{
		{`{"type":"error","error":{"type":"overloaded_error","message":"overloaded"}}`, "overloaded"},
		{`{"error":"rate limited"}`, "rate limited"},
		{`{"type":"response.failed","response":{"error":{"message":"resp failed"}}}`, "resp failed"},
		{`{"type":"overloaded_error","message":"busy right now"}`, "busy right now"},
		{`{"error":true}`, "upstream error"},
	}
	for _, tc := range posCases {
		if !IsInlineErrorJSON([]byte(tc.payload)) {
			t.Errorf("IsInlineErrorJSON(%s) = false, want true", tc.payload)
		}
		if got := ExtractErrorMessageJSON([]byte(tc.payload)); got != tc.wantMsg {
			t.Errorf("ExtractErrorMessageJSON(%s) = %q, want %q", tc.payload, got, tc.wantMsg)
		}
	}

	negCases := []string{
		``,
		`not json`,
		`[]`,
		`{"choices":[{"delta":{"content":"hello error world"}}]}`,
		`{"error":null}`,
		`{"error":false}`,
		`{"error":"   "}`,
		`{"type":"message_start"}`,
	}
	for _, payload := range negCases {
		if IsInlineErrorJSON([]byte(payload)) {
			t.Errorf("IsInlineErrorJSON(%s) = true, want false", payload)
		}
	}
}

func TestStreamTranslatorMultiProtocolUsageReconciliationAndFeed(t *testing.T) {
	t.Run("openai_chat_to_openai_responses_cached_usage", func(t *testing.T) {
		tr, err := NewStreamTranslator(ProtoOpenAIChat, ProtoOpenAIResponses, "gpt-5")
		if err != nil {
			t.Fatal(err)
		}
		var frames [][]byte
		r1 := tr.Feed([]byte(`{"id":"c1","model":"gpt-5","choices":[{"index":0,"delta":{"content":"hi"}}],"usage":{"prompt_tokens":100,"completion_tokens":5}}`))
		if !r1.Substantive || r1.InlineError {
			t.Fatalf("r1 = %+v, want Substantive=true InlineError=false", r1)
		}
		frames = append(frames, r1.Frames...)
		r2 := tr.Feed([]byte(`{"id":"c1","model":"gpt-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":80}}}`))
		frames = append(frames, r2.Frames...)
		r3 := tr.Feed([]byte(`[DONE]`))
		frames = append(frames, r3.Frames...)
		if tr.Usage().InputTokens != 20 || tr.Usage().CacheReadTokens != 80 || tr.Usage().OutputTokens != 10 {
			t.Fatalf("tr.Usage() = %+v, want Input=20 CacheRead=80 Output=10", tr.Usage())
		}
		docs := parseSSEDataJSON(frames)
		var respUsage map[string]any
		for _, doc := range docs {
			if strVal(doc["type"]) == "response.completed" {
				resp, _ := doc["response"].(map[string]any)
				respUsage, _ = resp["usage"].(map[string]any)
			}
		}
		if respUsage == nil || intFromAny(respUsage["input_tokens"]) != 100 || intFromAny(respUsage["output_tokens"]) != 10 {
			t.Fatalf("responses wire usage = %+v, want input_tokens=100 output_tokens=10", respUsage)
		}
		id, _ := respUsage["input_tokens_details"].(map[string]any)
		if intFromAny(id["cached_tokens"]) != 80 {
			t.Fatalf("responses cached_tokens = %v, want 80", id["cached_tokens"])
		}
	})

	t.Run("gemini_split_cached_and_thoughts_usage", func(t *testing.T) {
		tr, err := NewStreamTranslator(ProtoGemini, ProtoOpenAIChat, "gemini-2.5-pro")
		if err != nil {
			t.Fatal(err)
		}
		tr.Feed([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"thought":true,"text":"plan"}]}}],"usageMetadata":{"promptTokenCount":120,"thoughtsTokenCount":30}}`))
		tr.Feed([]byte(`{"candidates":[{"content":{"role":"model","parts":[{"text":"answer"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":120,"cachedContentTokenCount":90,"candidatesTokenCount":20}}`))
		u := tr.Usage()
		if u.InputTokens != 30 || u.CacheReadTokens != 90 || u.OutputTokens != 50 || u.ReasoningTokens != 30 {
			t.Fatalf("gemini reconciled usage = %+v, want Input=30 CacheRead=90 Output=50 Reasoning=30", u)
		}
	})

	t.Run("inline_error_never_emits_start_before_error", func(t *testing.T) {
		for _, to := range []Protocol{ProtoOpenAIChat, ProtoOpenAIResponses, ProtoAnthropicMessages, ProtoGemini} {
			tr, err := NewStreamTranslator(ProtoOpenAIChat, to, "m")
			if err != nil {
				t.Fatal(err)
			}
			res := tr.Feed([]byte(`{"error":{"type":"overloaded_error","message":"boom"}}`))
			if !res.InlineError || res.Substantive || len(res.Frames) != 1 {
				t.Fatalf("target=%s Feed(error) = %+v, want InlineError=true Substantive=false 1 frame", to, res)
			}
			if strings.Contains(string(res.Frames[0]), "message_start") || strings.Contains(string(res.Frames[0]), "response.created") {
				t.Fatalf("target=%s emitted start frame before error: %s", to, string(res.Frames[0]))
			}
			if flush := tr.Flush(); len(flush) != 0 {
				t.Fatalf("target=%s Flush after error emitted %d frames", to, len(flush))
			}
		}
	})

	t.Run("repeated_flush_is_idempotent", func(t *testing.T) {
		tr, err := NewStreamTranslator(ProtoOpenAIChat, ProtoOpenAIChat, "gpt-4o")
		if err != nil {
			t.Fatal(err)
		}
		tr.Feed([]byte(`{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"hi"}}]}`))
		first := tr.Flush()
		if len(first) == 0 {
			t.Fatalf("first Flush emitted 0 frames")
		}
		if second := tr.Flush(); len(second) != 0 {
			t.Fatalf("second Flush emitted %d frames, want 0", len(second))
		}
		if late := tr.Feed([]byte(`{"id":"c1","model":"gpt-4o","choices":[{"index":0,"delta":{"content":"late"}}]}`)); len(late.Frames) != 0 || late.Substantive {
			t.Fatalf("Feed after Flush emitted %+v, want empty", late)
		}
	})
}

func TestOpenAIResponsesStreamEncoderIgnoresOrphanToolDelta(t *testing.T) {
	enc := newOpenAIResponsesStreamEncoder("gpt-5")
	if frames := enc.Encode(StreamEvent{Type: EventToolDelta, Index: 0, ToolArgsDelta: `{"orphan":true}`}); len(frames) != 0 {
		t.Fatalf("orphan EventToolDelta emitted %d frames, want 0", len(frames))
	}
}
