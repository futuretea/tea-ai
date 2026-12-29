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
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/futuretea/tea-ai/internal/config"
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
	if seenAcceptEnc != "gzip" {
		t.Fatalf("upstream Accept-Encoding = %q, want gzip (standard Go transport compression, not identity or client br)", seenAcceptEnc)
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
	_, err := forwardAttemptWithLimit(context.Background(), rec, req, []byte(`{"model":"a/b"}`), TargetSpec{
		Protocol:      ProtoOpenAIChat,
		UpstreamURL:   upstream.URL,
		UpstreamModel: "b",
		RewriteBody:   true,
	}, upstream.Client(), HoldOptions{Enabled: false}, 512)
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

func TestForwardSameProtocolAnthropicTTLRetryAndInlineError(t *testing.T) {
	t.Run("anthropic_ttl_downgrade_retry", func(t *testing.T) {
		var attempts atomic.Int32
		var mu sync.Mutex
		var seenTTLs []string

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			switch {
			case strings.Contains(string(raw), `"1h"`):
				seenTTLs = append(seenTTLs, "1h")
			case strings.Contains(string(raw), `"5m"`):
				seenTTLs = append(seenTTLs, "5m")
			}
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"cache_control ttl 1h is not supported"}}`)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"recovered"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`)
		}))
		defer srv.Close()

		body := `{"model":"anthropic/claude-sonnet-4-6","max_tokens":1024,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		rec := httptest.NewRecorder()
		res, err := Forward(context.Background(), rec, req, []byte(body), TargetSpec{
			Protocol:      ProtoAnthropicMessages,
			UpstreamURL:   srv.URL,
			UpstreamModel: "claude-sonnet-4-6",
			RewriteBody:   true,
		}, srv.Client())
		if err != nil {
			t.Fatalf("Forward failed: %v", err)
		}
		if res.StatusCode != http.StatusOK || rec.Code != http.StatusOK {
			t.Errorf("Forward status = (res=%d, rec=%d), want 200 (body=%s)", res.StatusCode, rec.Code, rec.Body.String())
		}
		mu.Lock()
		gotTTLs := strings.Join(seenTTLs, ",")
		mu.Unlock()
		if attempts.Load() != 2 || gotTTLs != "1h,5m" {
			t.Errorf("upstream attempts=%d seenTTLs=%q, want 2 \"1h,5m\"", attempts.Load(), gotTTLs)
		}
		if !strings.Contains(rec.Body.String(), "recovered") {
			t.Errorf("expected recovered body after TTL downgrade retry, got %s", rec.Body.String())
		}
	})

	t.Run("sse_inline_error_observed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"overloaded\"}}\n\n")
		}))
		defer srv.Close()

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		rec := httptest.NewRecorder()
		res, err := Forward(context.Background(), rec, req, []byte(`{"model":"a/b","stream":true}`), TargetSpec{
			Protocol:      ProtoOpenAIChat,
			UpstreamURL:   srv.URL,
			UpstreamModel: "b",
			RewriteBody:   true,
		}, srv.Client())
		if err != nil {
			t.Fatalf("Forward SSE failed: %v", err)
		}
		if res.StatusCode != http.StatusOK || !res.Streamed || !res.HeadersWritten {
			t.Fatalf("unexpected Forward SSE result: %+v", res)
		}
		if !res.InlineErrorSeen {
			t.Errorf("Forward res.InlineErrorSeen = false, want true for SSE inline error frame")
		}
		if !strings.Contains(rec.Body.String(), "overloaded") {
			t.Errorf("expected inline error frame in client body, got %q", rec.Body.String())
		}
	})
}

func TestParseModelRefAndInspectInboundRequest(t *testing.T) {
	ref := ParseModelRef("  anthropic/claude-sonnet-4-6(high) ")
	if ref.Base != "anthropic/claude-sonnet-4-6" || ref.RawSuffix != "(high)" || ref.Thinking == nil || ref.Thinking.Mode != ThinkingLevel || ref.Thinking.Level != "high" {
		t.Fatalf("ParseModelRef(high) = %+v", ref)
	}
	plain := ParseModelRef("openai/gpt-5(preview)")
	if plain.Base != "openai/gpt-5(preview)" || plain.RawSuffix != "" || plain.Thinking != nil {
		t.Fatalf("ParseModelRef(unrecognized paren) = %+v", plain)
	}

	// OpenAI Chat: stream + developer system fallback + tool continuation + X-Tea-Session-Id priority.
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	chatReq.Header.Set(SessionHeaderName, "tea-sess-1")
	chatReq.Header.Set("X-Session-Id", "ignored-lower-priority")
	chatBody := []byte(`{"stream":true,"prompt_cache_key":"body-sess","messages":[{"role":"developer","content":"dev sys"},{"role":"user","content":"first u"},{"role":"tool","content":"out"}]}`)
	chatSig := InspectInboundRequest(ProtoOpenAIChat, chatReq, chatBody, "/chat/completions")
	if !chatSig.Stream || !chatSig.WithinTurn || chatSig.ExplicitSessionID != "tea-sess-1" || chatSig.SessionSource != "hdr" {
		t.Fatalf("OpenAI Chat signals mismatch: %+v", chatSig)
	}
	if !reflect.DeepEqual(chatSig.PrefixTexts, []string{"dev sys", "first u"}) {
		t.Fatalf("OpenAI Chat prefix texts = %#v", chatSig.PrefixTexts)
	}

	// Anthropic Messages: metadata.user_id + tool_result block + block array system/user text.
	anthBody := []byte(`{"metadata":{"user_id":"anth-u-9"},"system":[{"type":"text","text":"sysA"}],"messages":[{"role":"user","content":[{"type":"text","text":"u1"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`)
	anthSig := InspectInboundRequest(ProtoAnthropicMessages, nil, anthBody, "/messages")
	if anthSig.Stream || !anthSig.WithinTurn || anthSig.ExplicitSessionID != "anth-u-9" || anthSig.SessionSource != "body" {
		t.Fatalf("Anthropic signals mismatch: %+v", anthSig)
	}
	if !reflect.DeepEqual(anthSig.PrefixTexts, []string{"sysA", "u1"}) {
		t.Fatalf("Anthropic prefix texts = %#v", anthSig.PrefixTexts)
	}

	// OpenAI Responses: instructions + function_call_output.
	respBody := []byte(`{"stream":true,"instructions":"inst","input":[{"role":"user","content":"ask"},{"type":"function_call_output","output":"42"}]}`)
	respSig := InspectInboundRequest(ProtoOpenAIResponses, nil, respBody, "/responses")
	if !respSig.Stream || !respSig.WithinTurn || !reflect.DeepEqual(respSig.PrefixTexts, []string{"inst", "ask"}) {
		t.Fatalf("Responses signals mismatch: %+v", respSig)
	}

	// Gemini: stream from suffix + functionResponse + systemInstruction/contents parts.
	gemBody := []byte(`{"systemInstruction":{"parts":[{"text":"gsys"}]},"contents":[{"parts":[{"text":"gu"}]},{"role":"user","parts":[{"functionResponse":{"name":"fn"}}]}]}`)
	gemSig := InspectInboundRequest(ProtoGemini, nil, gemBody, ":streamGenerateContent")
	if !gemSig.Stream || !gemSig.WithinTurn || !reflect.DeepEqual(gemSig.PrefixTexts, []string{"gsys", "gu"}) {
		t.Fatalf("Gemini signals mismatch: %+v", gemSig)
	}
}

func TestBuildUpstreamEndpointAndProtocolSelection(t *testing.T) {
	ep := config.EndpointsConfig{
		Chat:      "https://api.example.com/v1/",
		Anthropic: "https://anth.example.com",
		Gemini:    "https://gem.example.com/v1beta/",
	}

	// Cross-protocol OpenAI Chat -> Anthropic appends /v1/messages and uses x-api-key.
	anthOut, err := BuildUpstreamEndpoint(EndpointOptions{
		ClientProtocol:   ProtoOpenAIChat,
		UpstreamProtocol: ProtoAnthropicMessages,
		Endpoints:        ep,
		UpstreamModel:    "claude-sonnet-4-6",
		Suffix:           "/chat/completions",
		RawQuery:         "key=leak&foo=bar",
		APIKey:           "sk-anth",
		Stream:           true,
	})
	if err != nil {
		t.Fatalf("BuildUpstreamEndpoint anthropic failed: %v", err)
	}
	if anthOut.URL != "https://anth.example.com/v1/messages" || anthOut.AuthHeaderName != "x-api-key" || anthOut.AuthHeaderValue != "sk-anth" || anthOut.GeminiStream {
		t.Fatalf("unexpected anthropic endpoint: %+v", anthOut)
	}

	// Cross-protocol OpenAI Chat -> Gemini streaming sets :streamGenerateContent?alt=sse and escapes model segments.
	gemOut, err := BuildUpstreamEndpoint(EndpointOptions{
		ClientProtocol:   ProtoOpenAIChat,
		UpstreamProtocol: ProtoGemini,
		Endpoints:        ep,
		UpstreamModel:    "google/gemini-2.5-pro",
		Suffix:           "/chat/completions",
		APIKey:           "gkey",
		Stream:           true,
	})
	if err != nil {
		t.Fatalf("BuildUpstreamEndpoint gemini cross-proto failed: %v", err)
	}
	if gemOut.URL != "https://gem.example.com/v1beta/models/google/gemini-2.5-pro:streamGenerateContent?alt=sse" || gemOut.AuthHeaderName != "x-goog-api-key" || gemOut.AuthHeaderValue != "gkey" {
		t.Fatalf("unexpected gemini cross-proto endpoint: %+v", gemOut)
	}

	// Same-protocol Gemini strips ?key= while keeping ?alt=sse and sets GeminiStream.
	sameGem, err := BuildUpstreamEndpoint(EndpointOptions{
		ClientProtocol:   ProtoGemini,
		UpstreamProtocol: ProtoGemini,
		Endpoints:        ep,
		UpstreamModel:    "gemini-2.5-pro",
		Suffix:           ":streamGenerateContent",
		RawQuery:         "key=secret&alt=sse",
		APIKey:           "gkey",
		Stream:           true,
	})
	if err != nil || sameGem.URL != "https://gem.example.com/v1beta/models/gemini-2.5-pro:streamGenerateContent?alt=sse" || !sameGem.GeminiStream {
		t.Fatalf("unexpected same-protocol gemini endpoint: out=%+v err=%v", sameGem, err)
	}

	// Invalid Gemini model identifier fails closed with ErrInvalidRequest.
	if _, err := BuildUpstreamEndpoint(EndpointOptions{
		ClientProtocol:   ProtoOpenAIChat,
		UpstreamProtocol: ProtoGemini,
		Endpoints:        ep,
		UpstreamModel:    "../escape",
	}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("expected ErrInvalidRequest for traversal model, got %v", err)
	}
	if err := ValidateUpstreamModel(ProtoGemini, "../escape"); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("ValidateUpstreamModel expected ErrInvalidRequest, got %v", err)
	}
	if up, err := SelectUpstreamProtocol(ProtoOpenAIResponses, ep, true); err != nil || up != ProtoAnthropicMessages {
		t.Fatalf("SelectUpstreamProtocol fallback = (%q, %v), want anthropic-messages", up, err)
	}
}

func TestAntiBanHeaderHygieneGzipDecompressionAndSessionExtraction(t *testing.T) {
	var seenHeaders http.Header
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenHeaders = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		_, _ = io.WriteString(gz, `{"id":"msg_gz","type":"message","usage":{"input_tokens":42,"output_tokens":7}}`)
		_ = gz.Close()
	}))
	defer upstream.Close()

	// 1. Extended proxy/tunnel/browser headers (Via, Cdn-Loop, Tailscale-*, X-Client-IP,
	//    X-Original-Forwarded-For, X-Hc-*, Sec-*) are stripped; wildcard Accept: */* on
	//    Anthropic becomes concrete; oauth-* beta stripped on non-passthrough; gzip response
	//    is transparently decompressed so UsageSniffer reads token counts.
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Via", "1.1 caddy")
	req.Header.Set("Cdn-Loop", "cloudflare")
	req.Header.Set("Tailscale-User-Login", "alice@example.com")
	req.Header.Set("Tailscale-Funnel-Request", "1")
	req.Header.Set("X-Client-IP", "203.0.113.5")
	req.Header.Set("X-Original-Forwarded-For", "203.0.113.5")
	req.Header.Set("X-Hc-Trace", "hc-1")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Sec-CH-UA", `"Chromium"`)
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	req.Header.Set("Anthropic-Beta", "claude-code-20250219, interleaved-thinking-2025-05-14, oauth-2025-04-20")

	rec := httptest.NewRecorder()
	res, err := Forward(context.Background(), rec, req, []byte(`{"model":"anth/claude-sonnet-4-6","messages":[]}`), TargetSpec{
		Protocol:      ProtoAnthropicMessages,
		UpstreamURL:   upstream.URL,
		UpstreamModel: "claude-sonnet-4-6",
		RewriteBody:   true,
	}, upstream.Client())
	if err != nil {
		t.Fatalf("Forward gzipped Anthropic failed: %v", err)
	}
	for _, stripped := range []string{
		"Via", "Cdn-Loop", "Tailscale-User-Login", "Tailscale-Funnel-Request",
		"X-Client-IP", "X-Original-Forwarded-For", "X-Hc-Trace", "Sec-Fetch-Site", "Sec-CH-UA",
	} {
		if got := seenHeaders.Get(stripped); got != "" {
			t.Fatalf("proxy/browser header %s leaked upstream: %q", stripped, got)
		}
	}
	if got := seenHeaders.Get("Accept-Encoding"); got != "gzip" {
		t.Fatalf("Accept-Encoding = %q, want gzip", got)
	}
	if got := seenHeaders.Get("Accept"); got != "application/json, text/event-stream" {
		t.Fatalf("wildcard Accept on Anthropic = %q, want concrete media types", got)
	}
	if got := seenHeaders.Get("Anthropic-Beta"); got != "claude-code-20250219,interleaved-thinking-2025-05-14" {
		t.Fatalf("Anthropic-Beta oauth strip = %q", got)
	}
	if res.Usage.InputTokens != 42 || res.Usage.OutputTokens != 7 {
		t.Fatalf("gzipped response usage sniffing failed: %+v", res.Usage)
	}

	// 2. Concrete Accept: application/json and oauth-* betas stay verbatim on passthrough_only.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req2.Header.Set("Accept", "application/json")
	req2.Header.Set("Anthropic-Beta", "claude-code-20250219,oauth-2025-04-20")
	rec2 := httptest.NewRecorder()
	if _, err := Forward(context.Background(), rec2, req2, []byte(`{"model":"cpa/claude-sonnet-4-6","messages":[]}`), TargetSpec{
		Protocol:        ProtoAnthropicMessages,
		UpstreamURL:     upstream.URL,
		UpstreamModel:   "claude-sonnet-4-6",
		RewriteBody:     true,
		PassthroughOnly: true,
	}, upstream.Client()); err != nil {
		t.Fatalf("passthrough Forward failed: %v", err)
	}
	if got := seenHeaders.Get("Accept"); got != "application/json" {
		t.Fatalf("concrete Accept mutated: %q", got)
	}
	if got := seenHeaders.Get("Anthropic-Beta"); got != "claude-code-20250219,oauth-2025-04-20" {
		t.Fatalf("passthrough_only mutated Anthropic-Beta: %q", got)
	}

	// 3. Inbound Content-Encoding: x-gzip decodes cleanly.
	var xgz bytes.Buffer
	zw := gzip.NewWriter(&xgz)
	_, _ = zw.Write([]byte(`{"model":"oa/gpt-5"}`))
	_ = zw.Close()
	xReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(xgz.Bytes()))
	xReq.Header.Set("Content-Encoding", "x-gzip")
	if decoded, code, err := ReadInboundBodyLimit(xReq, 1024); err != nil || code != http.StatusOK || string(decoded) != `{"model":"oa/gpt-5"}` {
		t.Fatalf("x-gzip decode = (%q, %d, %v)", string(decoded), code, err)
	}

	// 4. Expanded session headers (Session_id, Thread-Id, X-Opencode-Session-Id, CommandCode-Session-Id)
	//    and Claude Code 2.x JSON metadata.user_id.session_id extraction.
	for _, tc := range []struct {
		hdr string
		val string
	}{
		{"Session_id", "codex-underscore-1"},
		{"Thread-Id", "codex-thread-2"},
		{"X-Opencode-Session-Id", "ses_opencode_3"},
		{"CommandCode-Session-Id", "cmd-sess-4"},
	} {
		r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		r.Header.Set(tc.hdr, tc.val)
		sig := InspectInboundRequest(ProtoOpenAIResponses, r, []byte(`{"input":"hi"}`), "/responses")
		if sig.ExplicitSessionID != tc.val || sig.SessionSource != "hdr" {
			t.Fatalf("InspectInboundRequest(%s) = %+v, want %q", tc.hdr, sig, tc.val)
		}
	}
	cc2Body := []byte(`{"metadata":{"user_id":"{\"device_id\":\"abcd\",\"account_uuid\":\"1111\",\"session_id\":\"cc-uuid-99\"}"},"messages":[{"role":"user","content":"hi"}]}`)
	cc2Sig := InspectInboundRequest(ProtoAnthropicMessages, nil, cc2Body, "/messages")
	if cc2Sig.ExplicitSessionID != "cc-uuid-99" || cc2Sig.SessionSource != "body" {
		t.Fatalf("Claude Code 2.x JSON metadata.user_id session = %+v, want cc-uuid-99", cc2Sig)
	}

	// 5. Extended proxy/hosting boundary headers and X-Tea-* prefix are stripped before upstream.
	dirty := http.Header{
		"X-Envoy-Upstream-Service-Time": {"12"},
		"X-Proxy-Id":                    {"edge-1"},
		"X-Vercel-Id":                   {"sfo1::abc"},
		"X-Fly-Region":                  {"nrt"},
		"X-Railway-Request-Id":          {"rw-1"},
		"X-Render-Origin-Server":        {"render"},
		"X-Nginx-Proxy":                 {"true"},
		"X-Cluster-Client-Ip":           {"198.51.100.1"},
		"Fastly-Client-Ip":              {"198.51.100.2"},
		"Fly-Client-Ip":                 {"198.51.100.3"},
		"X-Azure-Clientip":              {"198.51.100.4"},
		"X-Arr-Log-Id":                  {"arr-1"},
		"X-Tea-Debug":                   {"internal"},
		"User-Agent":                    {"claude-cli/2.1.0"},
		"Anthropic-Beta":                {"prompt-caching-2024-07-31"},
	}
	sanitized := http.Header{}
	CopySanitizedRequestHeaders(sanitized, dirty)
	for _, stripped := range []string{
		"X-Envoy-Upstream-Service-Time", "X-Proxy-Id", "X-Vercel-Id", "X-Fly-Region",
		"X-Railway-Request-Id", "X-Render-Origin-Server", "X-Nginx-Proxy",
		"X-Cluster-Client-Ip", "Fastly-Client-Ip", "Fly-Client-Ip",
		"X-Azure-Clientip", "X-Arr-Log-Id", "X-Tea-Debug",
	} {
		if sanitized.Get(stripped) != "" {
			t.Fatalf("boundary header %s leaked through CopySanitizedRequestHeaders: %q", stripped, sanitized.Get(stripped))
		}
	}
	if sanitized.Get("User-Agent") != "claude-cli/2.1.0" || sanitized.Get("Anthropic-Beta") != "prompt-caching-2024-07-31" {
		t.Fatalf("legitimate client headers lost: %+v", sanitized)
	}
}
