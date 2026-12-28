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

