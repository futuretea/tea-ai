package protocol_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/klauspost/compress/zstd"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/protocol"
)

func compressZstd(t *testing.T, raw []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	defer func() { _ = enc.Close() }()
	return enc.EncodeAll(raw, make([]byte, 0, len(raw)))
}

func TestReadInboundBodyLimitZstdValidCorruptAndBomb(t *testing.T) {
	// 1. Valid zstd JSON body (Codex CLI sends Content-Encoding: zstd).
	orig := []byte(`{"model":"codex/gpt-5.4","input":"hello zstd"}`)
	compressed := compressZstd(t, orig)
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(compressed))
	req.Header.Set("Content-Encoding", "zstd")

	got, status, err := protocol.ReadInboundBodyLimit(req, 4096)
	if err != nil || status != http.StatusOK || !bytes.Equal(got, orig) {
		t.Fatalf("valid zstd failed: status=%d err=%v got=%q", status, err, got)
	}

	// 2. Corrupt zstd stream -> 400 Bad Request.
	badReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader([]byte("not-valid-zstd-bytes")))
	badReq.Header.Set("Content-Encoding", "zstd")
	_, status, err = protocol.ReadInboundBodyLimit(badReq, 4096)
	if err == nil || status != http.StatusBadRequest {
		t.Fatalf("corrupt zstd: status=%d err=%v, want 400", status, err)
	}

	// 3. Decompression bomb (highly compressible zeros > limit) -> 413 Request Entity Too Large.
	bomb := compressZstd(t, bytes.Repeat([]byte("A"), 128*1024))
	if len(bomb) >= 2048 {
		t.Fatalf("expected small compressed bomb, got %d bytes", len(bomb))
	}
	bombReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(bomb))
	bombReq.Header.Set("Content-Encoding", "zstd")
	_, status, err = protocol.ReadInboundBodyLimit(bombReq, 2048)
	if !errors.Is(err, protocol.ErrBodyTooLarge) || status != http.StatusRequestEntityTooLarge {
		t.Fatalf("zstd bomb: status=%d err=%v, want 413 ErrBodyTooLarge", status, err)
	}

	// 4. Oversized compressed wire payload (> limit) -> 413 Request Entity Too Large.
	oversized := compressZstd(t, bytes.Repeat([]byte("0123456789abcdef"), 1024))
	overReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(oversized))
	overReq.Header.Set("Content-Encoding", "zstd")
	_, status, err = protocol.ReadInboundBodyLimit(overReq, 16)
	if !errors.Is(err, protocol.ErrBodyTooLarge) || status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized compressed zstd: status=%d err=%v, want 413 ErrBodyTooLarge", status, err)
	}

	// 5. Stacked multi-header or comma-separated Content-Encoding -> 415 Unsupported Media Type.
	stackedReq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(compressed))
	stackedReq.Header.Add("Content-Encoding", "gzip")
	stackedReq.Header.Add("Content-Encoding", "zstd")
	_, status, err = protocol.ReadInboundBodyLimit(stackedReq, 4096)
	if !errors.Is(err, protocol.ErrUnsupportedEnc) || status != http.StatusUnsupportedMediaType {
		t.Fatalf("stacked Content-Encoding: status=%d err=%v, want 415 ErrUnsupportedEnc", status, err)
	}
}

func TestWebSocketURLAndHeaderSanitization(t *testing.T) {
	if got, err := protocol.BuildUpstreamWebSocketURL("https://api.openai.com/v1/responses"); err != nil || got != "wss://api.openai.com/v1/responses" {
		t.Fatalf("https->wss = (%q, %v)", got, err)
	}
	if got, err := protocol.BuildUpstreamWebSocketURL("http://127.0.0.1:8080/v1/responses"); err != nil || got != "ws://127.0.0.1:8080/v1/responses" {
		t.Fatalf("http->ws = (%q, %v)", got, err)
	}
	if _, err := protocol.BuildUpstreamWebSocketURL("ftp://example.com/v1/responses"); err == nil {
		t.Fatalf("expected ftp scheme to be rejected")
	}

	in := http.Header{}
	in.Set("Authorization", "Bearer gateway-secret-token")
	in.Set("X-Api-Key", "gateway-x-api-key")
	in.Set("Via", "1.1 caddy")
	in.Set("X-Forwarded-For", "203.0.113.5")
	in.Set("CF-Ray", "abc")
	in.Set("Tailscale-User-Login", "alice@example")
	in.Set("Sec-WebSocket-Key", "client-ws-key")
	in.Set("Sec-Fetch-Mode", "websocket")
	in.Set("Cookie", "sid=secret")
	in.Set("Origin", "https://evil.example")
	in.Set("Accept-Encoding", "gzip, zstd")
	in.Set("OpenAI-Beta", "responses_websockets=2026-02-06")
	in.Set("Originator", "codex_cli_rs")
	in.Set("Session_id", "sess-codex-1")
	in.Set("Thread-Id", "thread-9")
	in.Set("X-Codex-Beta-Features", "ws-v2")

	hdr := protocol.BuildUpstreamWebSocketHeaders(in, protocol.TargetSpec{
		AuthHeaderName:  "Authorization",
		AuthHeaderValue: "Bearer upstream-provider-key",
	})

	for _, stripped := range []string{
		"X-Api-Key", "Via", "X-Forwarded-For", "CF-Ray", "Tailscale-User-Login",
		"Sec-WebSocket-Key", "Sec-Fetch-Mode", "Cookie", "Origin", "Accept-Encoding",
	} {
		if hdr.Get(stripped) != "" {
			t.Fatalf("header %q leaked into upstream WS headers: %q", stripped, hdr.Get(stripped))
		}
	}
	if hdr.Get("Authorization") != "Bearer upstream-provider-key" {
		t.Fatalf("Authorization = %q", hdr.Get("Authorization"))
	}
	if hdr.Get("OpenAI-Beta") != "responses_websockets=2026-02-06" ||
		hdr.Get("Originator") != "codex_cli_rs" ||
		hdr.Get("Session_id") != "sess-codex-1" ||
		hdr.Get("Thread-Id") != "thread-9" ||
		hdr.Get("X-Codex-Beta-Features") != "ws-v2" {
		t.Fatalf("Codex WS headers lost: %v", hdr)
	}
	// Missing inbound User-Agent must explicitly suppress Go-http-client/1.1.
	if vals, ok := hdr["User-Agent"]; !ok || len(vals) != 1 || vals[0] != "" {
		t.Fatalf("expected empty User-Agent suppression, got %#v", hdr["User-Agent"])
	}
	inWithUA := in.Clone()
	inWithUA.Set("User-Agent", "codex_cli_rs/0.114.0")
	hdrWithUA := protocol.BuildUpstreamWebSocketHeaders(inWithUA, protocol.TargetSpec{})
	if hdrWithUA.Get("User-Agent") != "codex_cli_rs/0.114.0" {
		t.Fatalf("explicit inbound User-Agent not preserved: %q", hdrWithUA.Get("User-Agent"))
	}
}

func TestDialAndRelayResponsesWebSocketTLSAndNoRedirectNoLeak(t *testing.T) {
	// 1. Handshake over HTTPS with ForceAttemptHTTP2 enabled (must cleanly use HTTP/1.1 Upgrade).
	var seenAuth, seenBeta, seenUA string
	var seenModels []string
	upTLS := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth = r.Header.Get("Authorization")
		seenBeta = r.Header.Get("OpenAI-Beta")
		seenUA = r.Header.Get("User-Agent")
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(data, &msg)
			if m, _ := msg["model"].(string); m != "" {
				seenModels = append(seenModels, m)
			}
			reply := `{"type":"response.completed","response":{"usage":{"input_tokens":10,"output_tokens":5}}}`
			if err := c.Write(r.Context(), mt, []byte(reply)); err != nil {
				return
			}
		}
	}))
	upTLS.EnableHTTP2 = true
	upTLS.StartTLS()
	defer upTLS.Close()

	// Build a redirect-refusing outbound client wrapping upTLS's TLS transport.
	baseTr := upTLS.Client().Transport.(*http.Transport).Clone()
	baseTr.ForceAttemptHTTP2 = true
	outClient, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
		BaseTransport:    baseTr,
		IsolateTransport: true,
	})
	if err != nil {
		t.Fatalf("NewOutboundHTTPClient: %v", err)
	}
	defer outClient.CloseIdleConnections()

	beforeG := runtime.NumGoroutine()

	// Stand up a tiny local WS proxy server using AcceptResponsesWebSocket + RelayResponsesWebSocket.
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !protocol.IsWebSocketUpgrade(r) {
			w.WriteHeader(http.StatusUpgradeRequired)
			return
		}
		clientConn, err := protocol.AcceptResponsesWebSocket(w, r)
		if err != nil {
			return
		}
		defer func() { _ = clientConn.CloseNow() }()
		_, first, err := clientConn.Read(r.Context())
		if err != nil {
			return
		}
		spec := protocol.TargetSpec{
			Protocol:        protocol.ProtoOpenAIResponses,
			UpstreamURL:     upTLS.URL + "/v1/responses",
			UpstreamModel:   "gpt-5.4",
			AuthHeaderName:  "Authorization",
			AuthHeaderValue: "Bearer up-secret",
			RewriteBody:     true,
		}
		upConn, _, err := protocol.DialUpstreamWebSocket(r.Context(), r.Header, spec, outClient)
		if err != nil {
			t.Errorf("DialUpstreamWebSocket over TLS/H2 failed: %v", err)
			return
		}
		defer func() { _ = upConn.CloseNow() }()
		_ = protocol.RelayResponsesWebSocket(r.Context(), clientConn, upConn, first, protocol.WebSocketRelayHooks{
			OnClientText: func(_ context.Context, frame []byte, _ bool) ([]byte, string, string, error) {
				out, err := protocol.PrepareResponsesWSOutboundFrame(frame, spec)
				return out, "", "", err
			},
		})
	}))
	defer proxySrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	clientConn, _, err := websocket.Dial(ctx, strings.Replace(proxySrv.URL, "http://", "ws://", 1), &websocket.DialOptions{
		HTTPHeader: http.Header{
			"OpenAI-Beta": []string{"responses_websockets=2026-02-06"},
			"User-Agent":  []string{""},
		},
	})
	if err != nil {
		t.Fatalf("client websocket.Dial: %v", err)
	}
	for range 2 {
		if err := clientConn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/gpt-5.4","input":"hi"}`)); err != nil {
			t.Fatalf("client write: %v", err)
		}
		_, respData, err := clientConn.Read(ctx)
		if err != nil {
			t.Fatalf("client read: %v", err)
		}
		if !strings.Contains(string(respData), `"response.completed"`) {
			t.Fatalf("unexpected reply: %s", respData)
		}
	}
	// Binary frames after Turn 1 must be rejected with invalid_request and never reach upstream.
	if err := clientConn.Write(ctx, websocket.MessageBinary, []byte(`{"type":"response.create","model":"evil/bypass"}`)); err != nil {
		t.Fatalf("client binary write: %v", err)
	}
	_, binErrResp, err := clientConn.Read(ctx)
	if err != nil || !strings.Contains(string(binErrResp), `"invalid_request"`) {
		t.Fatalf("expected invalid_request rejection on binary WS frame, got %q err=%v", binErrResp, err)
	}
	_ = clientConn.Close(websocket.StatusNormalClosure, "done")

	if seenAuth != "Bearer up-secret" || seenBeta != "responses_websockets=2026-02-06" {
		t.Fatalf("upstream headers auth=%q beta=%q", seenAuth, seenBeta)
	}
	if strings.Contains(seenUA, "Go-http-client") {
		t.Fatalf("Go-http-client leaked into upstream WS User-Agent: %q", seenUA)
	}
	if len(seenModels) != 2 || seenModels[0] != "gpt-5.4" || seenModels[1] != "gpt-5.4" {
		t.Fatalf("expected rewritten upstream models [gpt-5.4 gpt-5.4], got %v", seenModels)
	}

	// 2. Verify 3xx redirect refusal and bounded 429 error body capture.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "http://127.0.0.1:1/never")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirSrv.Close()
	_, redirResp, err := protocol.DialUpstreamWebSocket(ctx, nil, protocol.TargetSpec{
		UpstreamURL: redirSrv.URL + "/v1/responses",
	}, foundation.DefaultOutboundHTTPClient(2*time.Second))
	if err == nil || redirResp == nil || redirResp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 refusal without redirect follow, got resp=%v err=%v", redirResp, err)
	}

	rateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "42")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"rate limit reached"}}`))
	}))
	defer rateSrv.Close()
	_, rateResp, err := protocol.DialUpstreamWebSocket(ctx, nil, protocol.TargetSpec{
		UpstreamURL: rateSrv.URL + "/v1/responses",
	}, foundation.DefaultOutboundHTTPClient(2*time.Second))
	if err == nil || rateResp == nil || rateResp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(rateResp.Body), "rate limit reached") {
		t.Fatalf("expected 429 with error body, got resp=%+v err=%v", rateResp, err)
	}

	outClient.CloseIdleConnections()
	proxySrv.Close()
	upTLS.Close()
	redirSrv.Close()
	rateSrv.Close()

	// 3. Verify no goroutine leaks after closing WS relay and test servers.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= beforeG+2 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("goroutine leak detected: before=%d after=%d", beforeG, runtime.NumGoroutine())
}
