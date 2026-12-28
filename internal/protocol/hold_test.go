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
