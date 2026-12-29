package protocol

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/protocol/ir"
)

func TestPayloadFinalizerDefaultOverrideFilter(t *testing.T) {
	in := []byte(`{"model":"gpt-5","temperature":0.2,"extra":{"drop_me":1,"keep":2}}`)
	out, err := ApplyPayloadRules(in, PayloadRules{
		Default: map[string]any{
			"temperature":  0.9, // already exists -> must NOT overwrite
			"top_p":        0.95,
			"nested.added": "ok",
		},
		Override: map[string]any{
			"extra.keep": 99,
		},
		Filter: []string{"extra.drop_me"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["temperature"] != 0.2 {
		t.Fatalf("default overwrote existing temperature: %v", got["temperature"])
	}
	if got["top_p"] != 0.95 {
		t.Fatalf("default did not set missing top_p: %v", got["top_p"])
	}
	extra := got["extra"].(map[string]any)
	if _, exists := extra["drop_me"]; exists || extra["keep"] != float64(99) {
		t.Fatalf("override/filter failed: %+v", extra)
	}
	nested := got["nested"].(map[string]any)
	if nested["added"] != "ok" {
		t.Fatalf("nested default missing: %+v", nested)
	}
}

func TestAnthropic1hTo5mAutomaticRetryOn400(t *testing.T) {
	var attempts atomic.Int32
	var seenTTLs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), `"1h"`) {
			seenTTLs = append(seenTTLs, "1h")
		} else if strings.Contains(string(raw), `"5m"`) {
			seenTTLs = append(seenTTLs, "5m")
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"cache_control ttl 1h is not supported"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"recovered"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":5}}`)
	}))
	defer srv.Close()

	body := `{"model":"anthropic/claude-sonnet-4-6","max_tokens":1024,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	rec := httptest.NewRecorder()
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(body), TargetSpec{
		Protocol:      ProtoAnthropicMessages,
		UpstreamURL:   srv.URL,
		UpstreamModel: "claude-sonnet-4-6",
		RewriteBody:   true,
	}, srv.Client(), HoldOptions{Enabled: true, BootstrapTimeout: 2 * time.Second})
	if err != nil || !out.Committed || rec.Code != http.StatusOK {
		t.Fatalf("1h->5m retry failed: out=%+v err=%v code=%d body=%s", out, err, rec.Code, rec.Body.String())
	}
	if attempts.Load() != 2 || strings.Join(seenTTLs, ",") != "1h,5m" {
		t.Fatalf("attempts=%d seenTTLs=%v, want 2 [1h 5m]", attempts.Load(), seenTTLs)
	}
}

func TestCrossProtocolStreamingWithOneByteChunkAndKeepalive(t *testing.T) {
	// Upstream speaks Anthropic SSE (with : keepalive\n comments), flushed 1 byte at a time.
	anthSSE := strings.Join([]string{
		": keepalive",
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_9","model":"claude-sonnet-4-6","usage":{"input_tokens":42,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"translated OK"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n") + "\n"

	var receivedBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		receivedBody = string(raw)
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for i := range len(anthSSE) {
			_, _ = w.Write([]byte(anthSSE[i : i+1]))
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer upstream.Close()

	// Client sends OpenAI Chat request with thinking override.
	reqBody := `{"model":"anthropic/claude-sonnet-4-6","stream":true,"messages":[{"role":"user","content":"say hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(reqBody), TargetSpec{
		Protocol:         ProtoOpenAIChat,
		UpstreamProtocol: ProtoAnthropicMessages,
		UpstreamURL:      upstream.URL,
		UpstreamModel:    "claude-sonnet-4-6",
		ThinkingOverride: &ir.ThinkingSpec{Mode: ir.ThinkingLevel, Level: "high"},
	}, upstream.Client(), HoldOptions{Enabled: true, BootstrapTimeout: 2 * time.Second})
	if err != nil || !out.Committed || rec.Code != http.StatusOK {
		t.Fatalf("cross-protocol SSE failed: out=%+v err=%v code=%d", out, err, rec.Code)
	}
	if !strings.Contains(receivedBody, `"budget_tokens":16384`) {
		t.Fatalf("upstream anthropic body missing thinking budget: %s", receivedBody)
	}
	if !strings.Contains(rec.Body.String(), `"translated OK"`) || !strings.Contains(rec.Body.String(), "data: [DONE]") {
		t.Fatalf("client OpenAI SSE output missing translated delta or [DONE]:\n%s", rec.Body.String())
	}
	if out.Result.Usage.InputTokens != 42 || out.Result.Usage.OutputTokens != 7 {
		t.Fatalf("unexpected translated SSE usage: %+v", out.Result.Usage)
	}
}

func TestApplyPayloadRulesConcurrentDeepCloneSafe(t *testing.T) {
	sharedRules := PayloadRules{
		Default:  map[string]any{"extra": map[string]any{"keep": 1, "drop": 2}},
		Override: map[string]any{"extra.added": 3},
		Filter:   []string{"extra.drop"},
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := ApplyPayloadRules([]byte(`{"model":"m"}`), sharedRules)
			if err != nil {
				t.Errorf("ApplyPayloadRules err: %v", err)
				return
			}
			if !strings.Contains(string(out), `"keep":1`) || !strings.Contains(string(out), `"added":3`) || strings.Contains(string(out), `"drop"`) {
				t.Errorf("unexpected payload output: %s", string(out))
			}
		}()
	}
	wg.Wait()
	// Shared config map must remain untouched.
	origExtra := sharedRules.Default["extra"].(map[string]any)
	if origExtra["drop"] != 2 || origExtra["added"] != nil {
		t.Fatalf("shared PayloadRules mutated in place: %+v", origExtra)
	}
}

func TestCrossProtocolGeminiClientToolStreamCommitsBeforeBootstrapTimeout(t *testing.T) {
	// Upstream OpenAI Chat streams a tool call slowly (>80ms total, first tool chunk fast).
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"get_weather\",\"arguments\":\"\"}}]}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		time.Sleep(110 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"city\\\":\\\"Tokyo\\\"}\"}}]}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	defer upstream.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/oa/gpt-5:streamGenerateContent?alt=sse", nil)
	rec := httptest.NewRecorder()
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(`{"contents":[{"role":"user","parts":[{"text":"weather"}]}]}`), TargetSpec{
		Protocol:         ProtoGemini,
		UpstreamProtocol: ProtoOpenAIChat,
		UpstreamURL:      upstream.URL,
		UpstreamModel:    "gpt-5",
		GeminiStream:     true,
	}, upstream.Client(), HoldOptions{Enabled: true, BootstrapTimeout: 80 * time.Millisecond})
	if err != nil || !out.Committed || out.TimedOut {
		t.Fatalf("Gemini tool-only stream prematurely timed out: out=%+v err=%v", out, err)
	}
	if !strings.Contains(rec.Body.String(), `"functionCall"`) || !strings.Contains(rec.Body.String(), `"Tokyo"`) {
		t.Fatalf("missing translated Gemini functionCall: %s", rec.Body.String())
	}
}

func TestCrossProtocolPostCommitInlineErrorSuppressesSuccessTrailer(t *testing.T) {
	// Upstream OpenAI Chat emits text then an inline HTTP 200 error mid-stream.
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"error\":{\"type\":\"overloaded_error\",\"message\":\"midstream fail\"}}\n\n")
	}))
	defer upstream.Close()

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	rec := httptest.NewRecorder()
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(`{"model":"oa/gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`), TargetSpec{
		Protocol:         ProtoAnthropicMessages,
		UpstreamProtocol: ProtoOpenAIChat,
		UpstreamURL:      upstream.URL,
		UpstreamModel:    "gpt-5",
	}, upstream.Client(), HoldOptions{Enabled: false})
	if err != nil || !out.InlineError || !out.Result.InlineErrorSeen {
		t.Fatalf("expected InlineErrorSeen=true, got out=%+v err=%v", out, err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"event: error"`) && !strings.Contains(body, "event: error") {
		t.Fatalf("missing translated Anthropic error event:\n%s", body)
	}
	if strings.Contains(body, "message_stop") || strings.Contains(body, `"end_turn"`) {
		t.Fatalf("spurious success trailer emitted after EventError:\n%s", body)
	}
}

func TestForwardAttemptTranslatesCrossProtocolBuffered2xxInlineError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"upstream overloaded"}}`)
	}))
	defer upstream.Close()

	reqBody := `{"model":"anthropic/claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(reqBody), TargetSpec{
		Protocol:         ProtoOpenAIChat,
		UpstreamProtocol: ProtoAnthropicMessages,
		UpstreamURL:      upstream.URL,
		UpstreamModel:    "claude-sonnet-4-6",
	}, upstream.Client(), HoldOptions{Enabled: false})
	if err != nil {
		t.Fatalf("ForwardAttempt err = %v", err)
	}
	if !out.Committed || !out.InlineError || !out.Result.InlineErrorSeen {
		t.Fatalf("expected committed inline error outcome, got %+v", out)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("client response is not valid JSON: %v (body=%s)", err, rec.Body.String())
	}
	if topType, ok := doc["type"].(string); ok && topType == "error" {
		t.Errorf("raw Anthropic error envelope leaked untouched to OpenAI Chat client: %s", rec.Body.String())
	}
	errObj, ok := doc["error"].(map[string]any)
	if !ok {
		t.Fatalf("translated OpenAI error missing error object: %s", rec.Body.String())
	}
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "upstream overloaded") {
		t.Errorf("translated OpenAI error message = %q, want substring %q", msg, "upstream overloaded")
	}
}

func TestForwardAttemptCrossProtocolBuffered2xxInlineErrorAllProtocolsAndHeld(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"error":{"type":"overloaded_error","message":"backend busy"}}`)
	}))
	defer upstream.Close()

	cases := []struct {
		name      string
		client    Protocol
		upstreamP Protocol
		reqBody   string
		check     func(t *testing.T, doc map[string]any)
	}{
		{
			name:      "to_anthropic",
			client:    ProtoAnthropicMessages,
			upstreamP: ProtoOpenAIChat,
			reqBody:   `{"model":"oa/gpt-5","messages":[{"role":"user","content":"hi"}]}`,
			check: func(t *testing.T, doc map[string]any) {
				if doc["type"] != "error" {
					t.Fatalf("anthropic error missing type=error: %+v", doc)
				}
				errObj, _ := doc["error"].(map[string]any)
				if errObj["type"] != "api_error" || errObj["message"] != "backend busy" {
					t.Fatalf("unexpected anthropic error object: %+v", errObj)
				}
			},
		},
		{
			name:      "to_gemini",
			client:    ProtoGemini,
			upstreamP: ProtoOpenAIChat,
			reqBody:   `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`,
			check: func(t *testing.T, doc map[string]any) {
				errObj, _ := doc["error"].(map[string]any)
				if errObj["status"] != "INTERNAL" || errObj["message"] != "backend busy" {
					t.Fatalf("unexpected gemini error object: %+v", errObj)
				}
			},
		},
		{
			name:      "to_openai_responses",
			client:    ProtoOpenAIResponses,
			upstreamP: ProtoAnthropicMessages,
			reqBody:   `{"model":"anth/claude-sonnet-4-6","input":"hi"}`,
			check: func(t *testing.T, doc map[string]any) {
				errObj, _ := doc["error"].(map[string]any)
				if errObj["type"] != "upstream_error" || errObj["message"] != "backend busy" {
					t.Fatalf("unexpected responses error object: %+v", errObj)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name+"_held", func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/test", nil)
			out, err := ForwardAttempt(context.Background(), rec, req, []byte(tc.reqBody), TargetSpec{
				Protocol:         tc.client,
				UpstreamProtocol: tc.upstreamP,
				UpstreamURL:      upstream.URL,
				UpstreamModel:    "m",
			}, upstream.Client(), HoldOptions{Enabled: true, BootstrapTimeout: 2 * time.Second})
			if err != nil {
				t.Fatalf("ForwardAttempt err = %v", err)
			}
			if out.Committed || !out.InlineError || !out.Result.InlineErrorSeen || out.HeldResponse == nil {
				t.Fatalf("expected held inline error, got %+v", out)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("held mode leaked %d bytes", rec.Body.Len())
			}
			// Raw upstream error preserved in ErrorBody for gateway classification.
			if !strings.Contains(string(out.HeldResponse.ErrorBody), "overloaded_error") {
				t.Fatalf("HeldResponse.ErrorBody lost raw upstream payload: %s", string(out.HeldResponse.ErrorBody))
			}
			// HeldResponse.Body is translated to client protocol JSON.
			var doc map[string]any
			if err := json.Unmarshal(out.HeldResponse.Body, &doc); err != nil {
				t.Fatalf("invalid translated held body: %v (%s)", err, string(out.HeldResponse.Body))
			}
			tc.check(t, doc)
		})
	}
}
