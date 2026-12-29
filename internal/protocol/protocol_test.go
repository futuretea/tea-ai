package protocol

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/futuretea/tea-ai/internal/foundation"
)

func TestRewriteTopLevelModelPreservesOrderNestedFieldsAndCacheControl(t *testing.T) {
	orig := `{"metadata":{"model":"nested-keep"},"messages":[{"role":"user","content":[{"type":"text","text":"hello \"model\":\"fake\"","cache_control":{"type":"ephemeral"}}]}],"model":"openrouter/anthropic/claude-sonnet-4","x_custom_tail":42}`
	rewritten, err := RewriteTopLevelModel([]byte(orig), "anthropic/claude-sonnet-4")
	if err != nil {
		t.Fatalf("RewriteTopLevelModel failed: %v", err)
	}
	want := strings.Replace(orig, `"openrouter/anthropic/claude-sonnet-4"`, `"anthropic/claude-sonnet-4"`, 1)
	if string(rewritten) != want {
		t.Fatalf("rewritten mismatch:\ngot:  %s\nwant: %s", string(rewritten), want)
	}
}

func FuzzRewriteTopLevelModel(f *testing.F) {
	f.Add(`{"model":"a/b","messages":[{"model":"inner"}]}`, "b")
	f.Add(`{"x":1,"model":"gpt-5","y":[1,2,3]}`, "gpt-5-mini")
	f.Add(`{"\u006dodel":"old","z":"keep"}`, "new\"quote")
	f.Fuzz(func(t *testing.T, rawJSON, replacement string) {
		if !utf8.ValidString(replacement) {
			return
		}
		var ref map[string]any
		if err := json.Unmarshal([]byte(rawJSON), &ref); err != nil {
			return
		}
		origModel, ok := ref["model"].(string)
		if !ok {
			return
		}
		_ = origModel

		got, err := RewriteTopLevelModel([]byte(rawJSON), replacement)
		if err != nil {
			t.Fatalf("RewriteTopLevelModel failed on valid JSON object: %v (input=%q)", err, rawJSON)
		}
		var gotMap map[string]any
		if err := json.Unmarshal(got, &gotMap); err != nil {
			t.Fatalf("RewriteTopLevelModel produced invalid JSON: %v\noutput=%q", err, string(got))
		}
		ref["model"] = replacement
		if !reflect.DeepEqual(gotMap, ref) {
			t.Fatalf("semantic drift:\ngot:  %#v\nwant: %#v", gotMap, ref)
		}
	})
}

func TestParseGeminiCallAndStripQueryAuth(t *testing.T) {
	model, action, ok := ParseGeminiCall("gemini%2Fgemini-2.5-pro:streamGenerateContent")
	if !ok || model != "gemini/gemini-2.5-pro" || action != "streamGenerateContent" {
		t.Fatalf("ParseGeminiCall = (%q, %q, %v)", model, action, ok)
	}
	cleanQuery := StripQueryAuth("key=daemon-secret&alt=sse&Key=dup")
	if strings.Contains(cleanQuery, "daemon-secret") || strings.Contains(cleanQuery, "dup") {
		t.Fatalf("StripQueryAuth leaked key: %q", cleanQuery)
	}
	if cleanQuery != "alt=sse" {
		t.Fatalf("StripQueryAuth = %q, want alt=sse", cleanQuery)
	}
}

func TestPassthroughStripsInboundCredentialsAndHopByHopHeaders(t *testing.T) {
	var seenAuth, seenAPIKey, seenGoogKey, seenAcceptEnc string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenAPIKey = r.Header.Get("X-Api-Key")
		seenGoogKey = r.Header.Get("X-Goog-Api-Key")
		seenAcceptEnc = r.Header.Get("Accept-Encoding")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer upstream.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Authorization", "Bearer daemon-local-secret")
	req.Header.Set("X-Api-Key", "inbound-x-api-key")
	req.Header.Set("X-Goog-Api-Key", "inbound-goog-key")
	req.Header.Set("Accept-Encoding", "gzip, br")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	res, err := Forward(context.Background(), rec, req, []byte(`{"model":"local/qwen3","messages":[]}`), TargetSpec{
		Protocol:      ProtoOpenAIChat,
		UpstreamURL:   upstream.URL,
		UpstreamModel: "qwen3",
		RewriteBody:   true,
	}, upstream.Client())
	if err != nil {
		t.Fatalf("Forward failed: %v", err)
	}
	if seenAuth != "" || seenAPIKey != "" || seenGoogKey != "" {
		t.Fatalf("leaked inbound credentials to upstream: auth=%q x-api-key=%q x-goog=%q", seenAuth, seenAPIKey, seenGoogKey)
	}
	if seenAcceptEnc != "identity" {
		t.Fatalf("upstream Accept-Encoding = %q, want identity", seenAcceptEnc)
	}
	if res.StatusCode != http.StatusOK || res.Usage.InputTokens != 10 || res.Usage.OutputTokens != 5 {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestPassthroughAdversarialOneByteChunkedSSEAndPatches(t *testing.T) {
	ssePayload := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":100,"cache_read_input_tokens":80,"output_tokens":null}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		``,
		`data: {corrupted json line should still stream untouched`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","usage":{"output_tokens":25},"text":"你好世界"}`,
		``,
	}, "\n") + "\n"

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(ssePayload)))
		flusher, _ := w.(http.Flusher)
		raw := []byte(ssePayload)
		// Adversarially flush 1 byte at a time (splits multi-byte UTF-8 and JSON tokens).
		for i := 0; i < len(raw); i++ {
			_, _ = w.Write(raw[i : i+1])
			if flusher != nil {
				flusher.Flush()
			}
		}
	}))
	defer upstream.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	rec := httptest.NewRecorder()
	res, err := Forward(context.Background(), rec, req, []byte(`{"model":"anthropic/claude-sonnet-4-6"}`), TargetSpec{
		Protocol:        ProtoAnthropicMessages,
		UpstreamURL:     upstream.URL,
		UpstreamModel:   "claude-sonnet-4-6",
		AuthHeaderName:  "x-api-key",
		AuthHeaderValue: "upstream-secret",
		RewriteBody:     true,
	}, upstream.Client())
	if err != nil {
		t.Fatalf("Forward SSE failed: %v", err)
	}
	if rec.Header().Get("Content-Length") != "" {
		t.Fatalf("SSE response retained stale Content-Length: %q", rec.Header().Get("Content-Length"))
	}
	out := rec.Body.String()
	if !strings.Contains(out, `"signature":""`) {
		t.Fatalf("missing signature patch in SSE output:\n%s", out)
	}
	if !strings.Contains(out, `"output_tokens":0`) {
		t.Fatalf("missing null usage patch in SSE output:\n%s", out)
	}
	if !strings.Contains(out, `{corrupted json line should still stream untouched`) {
		t.Fatalf("corrupted line was dropped:\n%s", out)
	}
	if !strings.Contains(out, "你好世界") {
		t.Fatalf("multi-byte UTF-8 text corrupted:\n%s", out)
	}
	if !res.Streamed || res.Usage.InputTokens != 100 || res.Usage.CacheReadTokens != 80 || res.Usage.OutputTokens != 25 {
		t.Fatalf("unexpected SSE usage: %+v", res)
	}
}

func TestPassthroughHandlesGzipAndLimits(t *testing.T) {
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	_, _ = zw.Write([]byte(`{"model":"openai/gpt-5"}`))
	_ = zw.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(gzBuf.Bytes()))
	req.Header.Set("Content-Encoding", "gzip")
	body, status, err := ReadInboundBodyLimit(req, 1024)
	if err != nil || status != http.StatusOK || string(body) != `{"model":"openai/gpt-5"}` {
		t.Fatalf("gzip ReadInboundBodyLimit = (%q, %d, %v)", string(body), status, err)
	}

	brReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("abc"))
	brReq.Header.Set("Content-Encoding", "br")
	if _, status, err := ReadInboundBodyLimit(brReq, 1024); err == nil || status != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 for br encoding, got status=%d err=%v", status, err)
	}

	bigReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(strings.Repeat("a", 64)))
	if _, status, err := ReadInboundBodyLimit(bigReq, 16); !errors.Is(err, ErrBodyTooLarge) || status != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized body, got status=%d err=%v", status, err)
	}
}

func TestSSELineCapRejectsOversize(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+strings.Repeat("x", 2048)+"\n\n")
	}))
	defer upstream.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	_, err := forwardWithSSELimit(context.Background(), rec, req, []byte(`{"model":"a/b"}`), TargetSpec{
		Protocol:      ProtoOpenAIChat,
		UpstreamURL:   upstream.URL,
		UpstreamModel: "b",
		RewriteBody:   true,
	}, upstream.Client(), 512)
	if !errors.Is(err, ErrSSELineTooLarge) {
		t.Fatalf("expected ErrSSELineTooLarge, got %v", err)
	}
}

func TestClientCancelAbortsUpstreamWithoutGoroutineLeak(t *testing.T) {
	baseline := runtime.NumGoroutine()
	upstreamAborted := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[]}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
		close(upstreamAborted)
	}))
	defer upstream.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	done := make(chan error, 1)
	go func() {
		_, err := Forward(ctx, rec, req, []byte(`{"model":"a/b"}`), TargetSpec{
			Protocol:      ProtoOpenAIChat,
			UpstreamURL:   upstream.URL,
			UpstreamModel: "b",
			RewriteBody:   true,
		}, upstream.Client())
		done <- err
	}()
	time.Sleep(40 * time.Millisecond)
	cancel()

	select {
	case <-upstreamAborted:
	case <-time.After(2 * time.Second):
		t.Fatalf("upstream request was not canceled when client disconnected")
	}
	<-done
	upstream.CloseClientConnections()
	upstream.Close()
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestPatchRelayJSONPreservesNullableNonCounterFields(t *testing.T) {
	in := `{"usage":{"prompt_tokens":12,"output_tokens":null,"prompt_tokens_details":null,"completion_tokens_details":null,"service_tier":null}}`
	out, changed := PatchRelayJSON(ProtoOpenAIChat, []byte(in))
	if !changed {
		t.Fatalf("expected output_tokens null to be patched")
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("invalid JSON after patch: %v (%s)", err, string(out))
	}
	u := got["usage"].(map[string]any)
	if u["output_tokens"] != float64(0) {
		t.Fatalf("output_tokens = %v, want 0", u["output_tokens"])
	}
	for _, keepNull := range []string{"prompt_tokens_details", "completion_tokens_details", "service_tier"} {
		if u[keepNull] != nil {
			t.Fatalf("nullable field %s was corrupted to %#v", keepNull, u[keepNull])
		}
	}

	// Trailing tokens after first JSON object must leave payload untouched.
	trailing := `{"usage":{"output_tokens":null}} {"extra":1}`
	out2, changed2 := PatchRelayJSON(ProtoOpenAIChat, []byte(trailing))
	if changed2 || string(out2) != trailing {
		t.Fatalf("PatchRelayJSON mutated trailing-token payload: changed=%v out=%q", changed2, string(out2))
	}
}

func TestParseGeminiCallRejectsTraversalAndInjection(t *testing.T) {
	bad := []string{
		"gemini%2F..%2F..%2Fadmin:generateContent",
		"gemini%2Fmodel%3Ffoo%3Dbar:generateContent",
		"gemini/model:act/../../admin",
		"gemini/model:bad?x=1",
		"gemini/model:123bad",
	}
	for _, raw := range bad {
		if _, _, ok := ParseGeminiCall(raw); ok {
			t.Fatalf("ParseGeminiCall(%q) accepted unsafe path/action", raw)
		}
	}
}

func TestUsageSnifferResponsesAndGemini(t *testing.T) {
	respSniff := NewUsageSniffer(ProtoOpenAIResponses)
	respSniff.ObserveJSON([]byte(`{"type":"response.completed","response":{"usage":{"input_tokens":100,"output_tokens":40,"input_tokens_details":{"cached_tokens":60},"output_tokens_details":{"reasoning_tokens":15}}}}`))
	ru := respSniff.Usage()
	if ru.InputTokens != 40 || ru.CacheReadTokens != 60 || ru.OutputTokens != 40 || ru.ReasoningTokens != 15 {
		t.Fatalf("responses usage = %+v", ru)
	}

	gemSniff := NewUsageSniffer(ProtoGemini)
	gemSniff.ObserveJSON([]byte(`{"usageMetadata":{"promptTokenCount":200,"candidatesTokenCount":50,"cachedContentTokenCount":120,"thoughtsTokenCount":20}}`))
	gu := gemSniff.Usage()
	// OutputTokens is inclusive of thoughtsTokenCount (50 + 20 = 70) to match OpenAI/Anthropic billing.
	if gu.InputTokens != 80 || gu.CacheReadTokens != 120 || gu.OutputTokens != 70 || gu.ReasoningTokens != 20 {
		t.Fatalf("gemini usage = %+v", gu)
	}
}

func TestProxyBoundaryHeaderHygieneUserAgentTransparencyAndSSEBuffering(t *testing.T) {
	var sawHeaders http.Header
	var hadUA bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawHeaders = r.Header.Clone()
		_, hadUA = r.Header["User-Agent"]
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer up.Close()

	// 1. Reverse-proxy/browser headers are stripped; legitimate session headers pass through;
	//    missing inbound User-Agent MUST NOT become Go-http-client/1.1; SSE gets X-Accel-Buffering: no.
	inReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	inReq.Header.Set("X-Forwarded-For", "203.0.113.9")
	inReq.Header.Set("X-Forwarded-Host", "gw.example.com")
	inReq.Header.Set("X-Forwarded-Proto", "https")
	inReq.Header.Set("X-Real-IP", "203.0.113.9")
	inReq.Header.Set("Forwarded", "for=203.0.113.9")
	inReq.Header.Set("CF-Connecting-IP", "203.0.113.9")
	inReq.Header.Set("CF-Ray", "abc123")
	inReq.Header.Set("CF-Access-Jwt-Assertion", "eyJ-zero-trust-jwt")
	inReq.Header.Set("CF-Access-Client-Secret", "cf-secret-xyz")
	inReq.Header.Set("CF-IPCity", "Tokyo")
	inReq.Header.Set("True-Client-IP", "203.0.113.9")
	inReq.Header.Set("Cookie", "session=secret")
	inReq.Header.Set("Origin", "https://evil.example.com")
	inReq.Header.Set("Referer", "https://evil.example.com/chat")
	inReq.Header.Set("Session_id", "sess-keep-1")
	inReq.Header.Set("Conversation-Id", "conv-keep-2")
	inReq.Header.Set("Anthropic-Beta", "interleaved-thinking-2025-05-14")

	rec := httptest.NewRecorder()
	spec := TargetSpec{
		Protocol:        ProtoOpenAIChat,
		UpstreamURL:     up.URL + "/v1/chat/completions",
		UpstreamModel:   "gpt-5",
		AuthHeaderName:  "Authorization",
		AuthHeaderValue: "Bearer up-key",
		RewriteBody:     true,
	}
	if _, err := Forward(context.Background(), rec, inReq, []byte(`{"model":"p/gpt-5","stream":true}`), spec, up.Client()); err != nil {
		t.Fatalf("Forward failed: %v", err)
	}
	for _, stripped := range []string{
		"X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto", "X-Real-IP",
		"Forwarded", "CF-Connecting-IP", "CF-Ray", "CF-Access-Jwt-Assertion",
		"CF-Access-Client-Secret", "CF-IPCity", "True-Client-IP", "Cookie", "Origin", "Referer",
	} {
		if got := sawHeaders.Get(stripped); got != "" {
			t.Fatalf("proxy/browser header %s leaked upstream: %q", stripped, got)
		}
	}
	if hadUA {
		t.Fatalf("Go fabricated User-Agent upstream when inbound omitted it: %v", sawHeaders["User-Agent"])
	}
	if sawHeaders.Get("Session_id") != "sess-keep-1" || sawHeaders.Get("Conversation-Id") != "conv-keep-2" || sawHeaders.Get("Anthropic-Beta") != "interleaved-thinking-2025-05-14" {
		t.Fatalf("legitimate session/beta headers lost: %+v", sawHeaders)
	}
	if rec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("SSE X-Accel-Buffering = %q, want no", rec.Header().Get("X-Accel-Buffering"))
	}

	// 2. Explicit inbound User-Agent is forwarded verbatim.
	inReq2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	inReq2.Header.Set("User-Agent", "pi-ai/2.0")
	rec2 := httptest.NewRecorder()
	if _, err := Forward(context.Background(), rec2, inReq2, []byte(`{"model":"p/gpt-5","stream":true}`), spec, up.Client()); err != nil {
		t.Fatalf("Forward with UA failed: %v", err)
	}
	if got := sawHeaders.Get("User-Agent"); got != "pi-ai/2.0" {
		t.Fatalf("inbound User-Agent = %q, want pi-ai/2.0", got)
	}
}

func TestPassthroughOnlySkipsAnthropicTTLReplayAndRespectsDisabledBootstrapTimeout(t *testing.T) {
	hits := 0
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/slow" {
			time.Sleep(60 * time.Millisecond)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"slow-ok\"}}]}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"cache_control ttl 1h not supported"}}`)
	}))
	defer anthSrv.Close()

	// 1. PassthroughOnly must NOT silently replay Anthropic 1h->5m on HTTP 400.
	body := []byte(`{"model":"cpa/claude-sonnet-4-6","system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"hi"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	rec := httptest.NewRecorder()
	out, err := ForwardAttempt(context.Background(), rec, req, body, TargetSpec{
		Protocol:        ProtoAnthropicMessages,
		UpstreamURL:     anthSrv.URL + "/v1/messages",
		UpstreamModel:   "claude-sonnet-4-6",
		RewriteBody:     true,
		PassthroughOnly: true,
	}, anthSrv.Client(), HoldOptions{Enabled: true})
	if err != nil {
		t.Fatalf("ForwardAttempt err = %v", err)
	}
	if hits != 1 {
		t.Fatalf("PassthroughOnly replayed Anthropic 1h->5m request: hits=%d, want 1", hits)
	}
	if out.HeldResponse == nil || out.HeldResponse.StatusCode != http.StatusBadRequest {
		t.Fatalf("unexpected held response: %+v", out.HeldResponse)
	}

	// 2. DisableBootstrapTimeout prevents premature cancellation even when BootstrapTimeout is tiny.
	rec2 := httptest.NewRecorder()
	out2, err := ForwardAttempt(context.Background(), rec2, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil),
		[]byte(`{"model":"cpa/gpt-5","stream":true}`), TargetSpec{
			Protocol:      ProtoOpenAIChat,
			UpstreamURL:   anthSrv.URL + "/slow",
			UpstreamModel: "gpt-5",
			RewriteBody:   true,
		}, anthSrv.Client(), HoldOptions{
			Enabled:                 true,
			BootstrapTimeout:        10 * time.Millisecond,
			DisableBootstrapTimeout: true,
		})
	if err != nil || !out2.Committed || out2.TimedOut {
		t.Fatalf("DisableBootstrapTimeout still aborted slow stream: out=%+v err=%v", out2, err)
	}
	if rec2.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("held SSE X-Accel-Buffering = %q, want no", rec2.Header().Get("X-Accel-Buffering"))
	}
}

func TestWriteSSEHeaders(t *testing.T) {
	// 1. Missing Content-Type -> sets text/event-stream and X-Accel-Buffering: no.
	r1 := httptest.NewRecorder()
	WriteSSEHeaders(r1, http.StatusOK)
	if r1.Code != http.StatusOK || r1.Header().Get("Content-Type") != "text/event-stream" || r1.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("default WriteSSEHeaders: code=%d ct=%q xab=%q", r1.Code, r1.Header().Get("Content-Type"), r1.Header().Get("X-Accel-Buffering"))
	}

	// 2. Preserves text/event-stream; charset=utf-8 while forcing X-Accel-Buffering: no over upstream yes.
	r2 := httptest.NewRecorder()
	r2.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	r2.Header().Set("X-Accel-Buffering", "yes")
	WriteSSEHeaders(r2, http.StatusAccepted)
	if r2.Code != http.StatusAccepted || r2.Header().Get("Content-Type") != "text/event-stream; charset=utf-8" || r2.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("preserve charset WriteSSEHeaders: code=%d ct=%q xab=%q", r2.Code, r2.Header().Get("Content-Type"), r2.Header().Get("X-Accel-Buffering"))
	}

	// 3. Non-SSE Content-Type (e.g., translated stream) is overwritten to text/event-stream.
	r3 := httptest.NewRecorder()
	r3.Header().Set("Content-Type", "application/json")
	WriteSSEHeaders(r3, http.StatusOK)
	if r3.Header().Get("Content-Type") != "text/event-stream" || r3.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("overwrite non-SSE WriteSSEHeaders: ct=%q xab=%q", r3.Header().Get("Content-Type"), r3.Header().Get("X-Accel-Buffering"))
	}
}

func TestBatch2HeaderStripNestedNullUsageAndGeminiDotPath(t *testing.T) {
	// P2-17: X-Tea-Session-Id must be stripped before forwarding to upstream.
	src := http.Header{
		"X-Tea-Session-Id": []string{"sess-internal-123"},
		"X-Custom-Ok":      []string{"keep"},
	}
	dst := http.Header{}
	CopySanitizedRequestHeaders(dst, src)
	if dst.Get("X-Tea-Session-Id") != "" {
		t.Fatalf("X-Tea-Session-Id leaked upstream: %q", dst.Get("X-Tea-Session-Id"))
	}
	if dst.Get("X-Custom-Ok") != "keep" {
		t.Fatalf("X-Custom-Ok dropped unexpectedly")
	}

	// P2-19: PatchRelayJSON zeroes null counters inside *_tokens_details while preserving null object fields.
	raw := []byte(`{"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":null},"completion_tokens_details":{"reasoning_tokens":null},"service_tier":null}}`)
	patched, changed := PatchRelayJSON(ProtoOpenAIChat, raw)
	if !changed {
		t.Fatalf("expected PatchRelayJSON to patch nested *_tokens_details nulls")
	}
	if !strings.Contains(string(patched), `"cached_tokens":0`) || !strings.Contains(string(patched), `"reasoning_tokens":0`) || !strings.Contains(string(patched), `"service_tier":null`) {
		t.Fatalf("unexpected patched JSON: %s", string(patched))
	}

	// P1-9: ParseGeminiCall rejects "." path segments.
	if _, _, ok := ParseGeminiCall("gemini/./bad:generateContent"); ok {
		t.Fatalf("ParseGeminiCall accepted dot segment")
	}
}

