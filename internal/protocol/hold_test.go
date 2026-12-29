package protocol

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestHoldWriterFailoverZeroBytesLeaked(t *testing.T) {
	// Case 1: HTTP 200 SSE inline error (overloaded_error) before any substantive delta.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n")
	}))
	defer errSrv.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(`{"model":"a/b"}`), TargetSpec{
		Protocol:      ProtoAnthropicMessages,
		UpstreamURL:   errSrv.URL,
		UpstreamModel: "b",
		RewriteBody:   true,
	}, errSrv.Client(), HoldOptions{Enabled: true, BootstrapTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if out.Committed || !out.InlineError || out.HeldResponse == nil {
		t.Fatalf("expected uncommitted inline error outcome, got %+v", out)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("HoldWriter leaked %d bytes to client on inline SSE error", rec.Body.Len())
	}

	// Case 2: Empty SSE stream (only keepalive comments) -> ErrEmptyStream and 0 bytes leaked.
	emptySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": keepalive\n\n")
	}))
	defer emptySrv.Close()

	rec2 := httptest.NewRecorder()
	out2, err2 := ForwardAttempt(context.Background(), rec2, req, []byte(`{"model":"a/b"}`), TargetSpec{
		Protocol:      ProtoOpenAIChat,
		UpstreamURL:   emptySrv.URL,
		UpstreamModel: "b",
		RewriteBody:   true,
	}, emptySrv.Client(), HoldOptions{Enabled: true, BootstrapTimeout: 2 * time.Second})
	if !errors.Is(err2, ErrEmptyStream) || out2.Committed || !out2.EmptyStream {
		t.Fatalf("expected ErrEmptyStream uncommitted, got out=%+v err=%v", out2, err2)
	}
	if rec2.Body.Len() != 0 {
		t.Fatalf("HoldWriter leaked %d bytes on empty SSE stream", rec2.Body.Len())
	}

	// Case 3: Bootstrap timeout after 200 SSE headers -> commits and flushes held
	// buffer WITHOUT canceling the healthy slow-thinking upstream connection.
	upstreamAborted := make(chan bool, 1)
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": waiting\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-time.After(140 * time.Millisecond):
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"after-thinking\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			upstreamAborted <- false
		case <-r.Context().Done():
			upstreamAborted <- true
		}
	}))
	defer slowSrv.Close()

	rec3 := httptest.NewRecorder()
	out3, err3 := ForwardAttempt(context.Background(), rec3, req, []byte(`{"model":"a/b"}`), TargetSpec{
		Protocol:      ProtoOpenAIChat,
		UpstreamURL:   slowSrv.URL,
		UpstreamModel: "b",
		RewriteBody:   true,
	}, slowSrv.Client(), HoldOptions{Enabled: true, BootstrapTimeout: 50 * time.Millisecond})
	if err3 != nil || !out3.Committed || out3.TimedOut {
		t.Fatalf("expected non-aborting flush commit, got out=%+v err=%v", out3, err3)
	}
	if <-upstreamAborted {
		t.Fatalf("bootstrap flush timer aborted healthy slow-thinking upstream")
	}
	if !strings.Contains(rec3.Body.String(), ": waiting") || !strings.Contains(rec3.Body.String(), `"after-thinking"`) {
		t.Fatalf("expected flushed keepalive + trailing thinking delta, got %q", rec3.Body.String())
	}
}

func TestHoldWriterCommitsAtBufferCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for range 55 {
			_, _ = io.WriteString(w, ": heartbeat\n")
		}
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n")
	}))
	defer srv.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(`{"model":"a/b"}`), TargetSpec{
		Protocol:      ProtoOpenAIChat,
		UpstreamURL:   srv.URL,
		UpstreamModel: "b",
		RewriteBody:   true,
	}, srv.Client(), HoldOptions{Enabled: true, MaxFrames: 48, MaxBytes: 1 << 20, BootstrapTimeout: 2 * time.Second})
	if err != nil || !out.Committed {
		t.Fatalf("expected committed outcome at frame cap, got out=%+v err=%v", out, err)
	}
	if !strings.Contains(rec.Body.String(), `"content":"done"`) {
		t.Fatalf("missing trailing content after cap commit: %s", rec.Body.String())
	}
}

func TestHoldWriterPostCommitInlineErrorAnd3xxAnd204(t *testing.T) {
	// P1-7: Inline error arriving AFTER first substantive delta (post-commit) must still set InlineErrorSeen.
	postErrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"error\":{\"type\":\"server_error\",\"message\":\"mid-stream failure\"}}\n\n")
	}))
	defer postErrSrv.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(`{"model":"a/b"}`), TargetSpec{
		Protocol:      ProtoOpenAIChat,
		UpstreamURL:   postErrSrv.URL,
		UpstreamModel: "b",
		RewriteBody:   true,
	}, postErrSrv.Client(), HoldOptions{Enabled: true, BootstrapTimeout: 2 * time.Second})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !out.Committed || !out.InlineError || !out.Result.InlineErrorSeen {
		t.Fatalf("post-commit inline error not observed: out=%+v", out)
	}

	// P1-8: Upstream 3xx redirect must be held as uncommitted non-2xx so gateway can fail over.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://evil.example/redirect")
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, "moved")
	}))
	defer redirSrv.Close()

	noRedirClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	rec2 := httptest.NewRecorder()
	out2, err2 := ForwardAttempt(context.Background(), rec2, req, []byte(`{"model":"a/b"}`), TargetSpec{
		Protocol:      ProtoOpenAIChat,
		UpstreamURL:   redirSrv.URL,
		UpstreamModel: "b",
		RewriteBody:   true,
	}, noRedirClient, HoldOptions{Enabled: true, BootstrapTimeout: 2 * time.Second})
	if err2 != nil {
		t.Fatalf("unexpected err on 302: %v", err2)
	}
	if out2.Committed || out2.HeldResponse == nil || out2.HeldResponse.StatusCode != http.StatusFound {
		t.Fatalf("302 must be uncommitted HeldResponse, got %+v", out2)
	}
	if rec2.Body.Len() != 0 {
		t.Fatalf("302 leaked %d bytes before failover decision", rec2.Body.Len())
	}

	// P1-8: HeldResponse.WriteTo for 204/304 must omit Content-Length and body.
	rec3 := httptest.NewRecorder()
	hr204 := &HeldResponse{StatusCode: http.StatusNoContent, Headers: http.Header{"X-Test": []string{"1"}}, Body: []byte("ignored")}
	if err := hr204.WriteTo(rec3); err != nil {
		t.Fatal(err)
	}
	if rec3.Code != http.StatusNoContent || rec3.Body.Len() != 0 || rec3.Header().Get("Content-Length") != "" {
		t.Fatalf("204 WriteTo invalid: code=%d body=%q cl=%q", rec3.Code, rec3.Body.String(), rec3.Header().Get("Content-Length"))
	}
}

func TestAttemptCommitterFlushTimerCommitRace(t *testing.T) {
	// Non-aborting flush timer and substantive frame commit must race cleanly
	// under -race: headers are committed exactly once, buffered bytes are flushed
	// exactly once, and finish() prevents any post-return write to ResponseWriter.
	for i := range 150 {
		var timerDelay, commitDelay time.Duration
		switch {
		case i < 40:
			timerDelay = 1500 * time.Microsecond
			commitDelay = 0
		case i < 80:
			timerDelay = 150 * time.Microsecond
			commitDelay = 1500 * time.Microsecond
		default:
			timerDelay = time.Duration(((i-80)%5)+1) * 100 * time.Microsecond
			commitDelay = timerDelay / 2
		}

		rec := httptest.NewRecorder()
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		}
		committer := newAttemptCommitter(rec, resp)
		if err := committer.emitFrame([]byte(": keepalive\n\n"), false, 48, 1<<20); err != nil {
			t.Fatalf("iter %d: buffer keepalive: %v", i, err)
		}
		committer.armFlushTimer(TargetSpec{Protocol: ProtoOpenAIChat}, HoldOptions{
			Enabled:          true,
			BootstrapTimeout: timerDelay,
		})

		if commitDelay > 0 {
			time.Sleep(commitDelay)
		}
		if err := committer.emitFrame([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"), true, 48, 1<<20); err != nil {
			t.Fatalf("iter %d: emit substantive frame: %v", i, err)
		}
		committer.finish()

		// Wait past timerDelay to verify a late timer callback never races or double-writes.
		time.Sleep(timerDelay + time.Millisecond)

		if !committer.isCommitted() {
			t.Fatalf("iter %d: expected committed=true", i)
		}
		body := rec.Body.String()
		if strings.Count(body, ": keepalive") != 1 || strings.Count(body, `"content":"hi"`) != 1 {
			t.Fatalf("iter %d: duplicate or missing frames: %q", i, body)
		}
		if rec.Header().Get("X-Accel-Buffering") != "no" {
			t.Fatalf("iter %d: missing X-Accel-Buffering header", i)
		}
	}
}

func TestPassthroughOnlyDisablesDefaultBootstrapTimeoutWithoutFlag(t *testing.T) {
	// 1. Direct wait check: PassthroughOnly + BootstrapTimeout==0 must NOT arm a timer
	//    even when caller leaves DisableBootstrapTimeout=false.
	if w := resolveSSEFlushWait(TargetSpec{Protocol: ProtoOpenAIChat, PassthroughOnly: true}, HoldOptions{
		Enabled: true, BootstrapTimeout: 0, DisableBootstrapTimeout: false,
	}); w != 0 {
		t.Fatalf("expected 0 flush wait for PassthroughOnly with BootstrapTimeout=0, got %v", w)
	}

	// 2. Non-passthrough with BootstrapTimeout==0 still arms the default flush timer.
	if w := resolveSSEFlushWait(TargetSpec{Protocol: ProtoOpenAIChat, PassthroughOnly: false}, HoldOptions{
		Enabled: true, BootstrapTimeout: 0,
	}); w != DefaultBootstrapWait {
		t.Fatalf("expected default flush wait %v, got %v", DefaultBootstrapWait, w)
	}

	// 3. PassthroughOnly with explicit positive BootstrapTimeout flushes buffered frames
	//    at that timeout while keeping the slow upstream stream alive to completion.
	flushedCh := make(chan struct{}, 1)
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": waiting\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-flushedCh
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n")
	}))
	defer slowSrv.Close()

	rec := &notifyFlushRecorder{ResponseRecorder: httptest.NewRecorder(), onFlush: func() {
		select {
		case flushedCh <- struct{}{}:
		default:
		}
	}}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(`{"model":"a/b","stream":true}`), TargetSpec{
		Protocol:        ProtoOpenAIChat,
		UpstreamURL:     slowSrv.URL,
		UpstreamModel:   "b",
		RewriteBody:     true,
		PassthroughOnly: true,
	}, slowSrv.Client(), HoldOptions{
		Enabled:          true,
		BootstrapTimeout: 50 * time.Millisecond,
	})
	if err != nil || !out.Committed || out.TimedOut {
		t.Fatalf("explicit positive BootstrapTimeout on PassthroughOnly must flush without abort: out=%+v err=%v", out, err)
	}
	if !strings.Contains(rec.Body.String(), `"content":"ok"`) {
		t.Fatalf("missing trailing frame after flush: %q", rec.Body.String())
	}
}

type notifyFlushRecorder struct {
	*httptest.ResponseRecorder
	onFlush func()
}

func (r *notifyFlushRecorder) Flush() {
	r.ResponseRecorder.Flush()
	if r.onFlush != nil {
		r.onFlush()
	}
}
