package protocol

import (
	"bytes"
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

	// Case 3: Bootstrap timeout before first substantive output -> ErrBootstrapTimeout, 0 bytes leaked.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": waiting\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer slowSrv.Close()

	rec3 := httptest.NewRecorder()
	out3, err3 := ForwardAttempt(context.Background(), rec3, req, []byte(`{"model":"a/b"}`), TargetSpec{
		Protocol:      ProtoOpenAIChat,
		UpstreamURL:   slowSrv.URL,
		UpstreamModel: "b",
		RewriteBody:   true,
	}, slowSrv.Client(), HoldOptions{Enabled: true, BootstrapTimeout: 80 * time.Millisecond})
	if !errors.Is(err3, ErrBootstrapTimeout) || out3.Committed || !out3.TimedOut {
		t.Fatalf("expected ErrBootstrapTimeout uncommitted, got out=%+v err=%v", out3, err3)
	}
	if rec3.Body.Len() != 0 {
		t.Fatalf("HoldWriter leaked %d bytes on bootstrap timeout", rec3.Body.Len())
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

func TestAttemptCommitterTimeoutCommitRace(t *testing.T) {
	// I4: bootstrap timeout expiration and commit must be strictly mutually exclusive
	// across repeated concurrent races:
	// - If commit wins: headers/bytes are written and attemptCtx is NEVER canceled by bootTimer.
	// - If timeout wins: ErrBootstrapTimeout is returned, 0 bytes are written, and attemptCtx is canceled.
	var commitWins, timeoutWins int
	for i := range 150 {
		var timerDelay, commitDelay time.Duration
		switch {
		case i < 40:
			// Commit-first pressure: timer fires very soon after commit.
			timerDelay = 1500 * time.Microsecond
			commitDelay = 0
		case i < 80:
			// Timeout-first pressure: timer expires before commit.
			timerDelay = 150 * time.Microsecond
			commitDelay = 1500 * time.Microsecond
		default:
			// Tight concurrent race right on the boundary.
			timerDelay = time.Duration(((i-80)%5)+1) * 100 * time.Microsecond
			commitDelay = timerDelay / 2
		}
		attemptCtx, cancel, state, bootTimer := startBootstrapGuard(context.Background(), TargetSpec{
			Protocol: ProtoOpenAIChat,
		}, HoldOptions{
			Enabled:          true,
			BootstrapTimeout: timerDelay,
		})

		rec := httptest.NewRecorder()
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		}
		committer := newAttemptCommitter(rec, resp, state, bootTimer)

		if commitDelay > 0 {
			time.Sleep(commitDelay)
		}
		var buf bytes.Buffer
		buf.WriteString("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		err := committer.commitSSE(&buf)

		// Wait past timerDelay to verify a late timer callback never cancels a committed stream.
		time.Sleep(timerDelay + time.Millisecond)

		if err == nil {
			commitWins++
			if !committer.committed {
				t.Fatalf("iter %d: commitSSE returned nil but committed=false", i)
			}
			if attemptCtx.Err() != nil {
				t.Fatalf("iter %d: bootTimer canceled attemptCtx after commit won: %v", i, attemptCtx.Err())
			}
			if rec.Header().Get("X-Accel-Buffering") != "no" || rec.Body.Len() == 0 {
				t.Fatalf("iter %d: commit won without writing SSE headers/body: hdr=%v body=%q", i, rec.Header(), rec.Body.String())
			}
			// Repeated commit must be idempotent.
			if err2 := committer.commitSSE(nil); err2 != nil {
				t.Fatalf("iter %d: repeated commitSSE returned %v, want nil", i, err2)
			}
		} else {
			if !errors.Is(err, ErrBootstrapTimeout) {
				t.Fatalf("iter %d: unexpected commit error: %v", i, err)
			}
			timeoutWins++
			if committer.committed {
				t.Fatalf("iter %d: timeout won but committed=true", i)
			}
			if rec.Body.Len() != 0 || rec.Flushed || rec.Header().Get("X-Accel-Buffering") != "" {
				t.Fatalf("iter %d: timeout leaked bytes or headers: len=%d flushed=%v hdr=%v", i, rec.Body.Len(), rec.Flushed, rec.Header())
			}
			if attemptCtx.Err() == nil {
				t.Fatalf("iter %d: timeout won but attemptCtx was not canceled", i)
			}
		}

		if bootTimer != nil {
			bootTimer.Stop()
		}
		cancel()
	}
	if commitWins == 0 || timeoutWins == 0 {
		t.Fatalf("expected both race outcomes to occur, got commitWins=%d timeoutWins=%d", commitWins, timeoutWins)
	}
}

func TestPassthroughOnlyDisablesDefaultBootstrapTimeoutWithoutFlag(t *testing.T) {
	// 1. Direct guard check: PassthroughOnly + BootstrapTimeout==0 must NOT arm a timer
	//    even when caller leaves DisableBootstrapTimeout=false.
	_, cancel1, _, timer1 := startBootstrapGuard(context.Background(), TargetSpec{
		Protocol:        ProtoOpenAIChat,
		PassthroughOnly: true,
	}, HoldOptions{
		Enabled:                 true,
		BootstrapTimeout:        0,
		DisableBootstrapTimeout: false,
	})
	defer cancel1()
	if timer1 != nil {
		timer1.Stop()
		t.Fatalf("startBootstrapGuard armed default bootstrap timer for PassthroughOnly with BootstrapTimeout=0")
	}

	// 2. Non-passthrough with BootstrapTimeout==0 still arms the default timer.
	_, cancel2, _, timer2 := startBootstrapGuard(context.Background(), TargetSpec{
		Protocol:        ProtoOpenAIChat,
		PassthroughOnly: false,
	}, HoldOptions{
		Enabled:          true,
		BootstrapTimeout: 0,
	})
	defer cancel2()
	if timer2 == nil {
		t.Fatalf("startBootstrapGuard did not arm default bootstrap timer for non-passthrough spec")
	}
	timer2.Stop()

	// 3. PassthroughOnly with explicit positive BootstrapTimeout still honors that explicit timeout.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": waiting\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
	}))
	defer slowSrv.Close()

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	out, err := ForwardAttempt(context.Background(), rec, req, []byte(`{"model":"a/b","stream":true}`), TargetSpec{
		Protocol:        ProtoOpenAIChat,
		UpstreamURL:     slowSrv.URL,
		UpstreamModel:   "b",
		RewriteBody:     true,
		PassthroughOnly: true,
	}, slowSrv.Client(), HoldOptions{
		Enabled:          true,
		BootstrapTimeout: 60 * time.Millisecond,
	})
	if !errors.Is(err, ErrBootstrapTimeout) || out.Committed || !out.TimedOut {
		t.Fatalf("explicit positive BootstrapTimeout on PassthroughOnly did not fire: out=%+v err=%v", out, err)
	}
}
