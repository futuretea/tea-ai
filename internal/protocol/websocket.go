package protocol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/coder/websocket"

	"github.com/futuretea/tea-ai/internal/foundation"
)

const maxWSHandshakeErrorBytes = 64 * 1024

// IsWebSocketUpgrade reports whether r is a valid RFC 6455 HTTP Upgrade request.
func IsWebSocketUpgrade(r *http.Request) bool {
	if r == nil {
		return false
	}
	return headerHasToken(r.Header, "Connection", "upgrade") &&
		headerHasToken(r.Header, "Upgrade", "websocket")
}

func headerHasToken(h http.Header, name, want string) bool {
	for _, raw := range h.Values(name) {
		for part := range strings.SplitSeq(raw, ",") {
			if strings.EqualFold(strings.TrimSpace(part), want) {
				return true
			}
		}
	}
	return false
}

// AcceptResponsesWebSocket upgrades an authenticated inbound /v1/responses
// request to a WebSocket connection with bounded message size.
func AcceptResponsesWebSocket(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		CompressionMode:    websocket.CompressionNoContextTakeover,
		InsecureSkipVerify: true, // Auth uses explicit API keys/Bearer tokens, never cookies.
	})
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(MaxInboundBodyBytes)
	return conn, nil
}

// BuildUpstreamWebSocketURL converts an http(s) upstream endpoint URL to ws(s).
func BuildUpstreamWebSocketURL(httpUpstreamURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(httpUpstreamURL))
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid upstream WebSocket URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "ws":
		u.Scheme = "ws"
	case "https", "wss":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("unsupported upstream WebSocket scheme %q", u.Scheme)
	}
	return u.String(), nil
}

// BuildUpstreamWebSocketHeaders constructs sanitized outbound WebSocket
// handshake headers: strips inbound credentials, proxy/browser boundary headers,
// and hop-by-hop/Sec-* headers while preserving Codex/OpenAI session & beta
// headers and injecting the resolved provider authentication header.
func BuildUpstreamWebSocketHeaders(inbound http.Header, spec TargetSpec) http.Header {
	hdr := http.Header{}
	CopySanitizedRequestHeaders(hdr, inbound)
	for k, v := range spec.ExtraHeaders {
		hdr.Set(k, v)
	}
	if _, hasUA := hdr["User-Agent"]; !hasUA {
		hdr["User-Agent"] = []string{""}
	}
	stripWSHandshakeUnsafeHeaders(hdr)
	if spec.AuthHeaderName != "" && spec.AuthHeaderValue != "" {
		hdr.Set(spec.AuthHeaderName, spec.AuthHeaderValue)
	}
	return hdr
}

func stripWSHandshakeUnsafeHeaders(h http.Header) {
	for k := range h {
		lower := strings.ToLower(k)
		if lower == "accept-encoding" || lower == "content-length" || lower == "content-type" ||
			lower == "connection" || lower == "upgrade" || strings.HasPrefix(lower, "sec-websocket-") {
			h.Del(k)
		}
	}
}

// WSHandshakeResponse captures non-101 upstream WebSocket handshake metadata
// after closing the underlying HTTP response body cleanly.
type WSHandshakeResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

// DialUpstreamWebSocket dials a native /v1/responses upstream WebSocket using
// the caller's per-key isolated OutboundClientPool HTTP client. When the
// handshake fails with a non-101 HTTP response, returns its status, headers, and
// bounded error body for gateway failure classification and failover.
func DialUpstreamWebSocket(
	ctx context.Context,
	inbound http.Header,
	spec TargetSpec,
	client *http.Client,
) (*websocket.Conn, *WSHandshakeResponse, error) {
	wsURL, err := BuildUpstreamWebSocketURL(spec.UpstreamURL)
	if err != nil {
		return nil, nil, err
	}
	if client == nil {
		client = foundation.DefaultOutboundHTTPClient(0)
	}
	hdr := BuildUpstreamWebSocketHeaders(inbound, spec)
	conn, resp, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPClient:      client,
		HTTPHeader:      hdr,
		CompressionMode: websocket.CompressionNoContextTakeover,
	})
	var hs *WSHandshakeResponse
	if resp != nil {
		var errBody []byte
		if resp.Body != nil {
			if err != nil {
				errBody, _ = io.ReadAll(io.LimitReader(resp.Body, maxWSHandshakeErrorBytes))
			}
			_ = resp.Body.Close()
		}
		hs = &WSHandshakeResponse{StatusCode: resp.StatusCode, Header: resp.Header.Clone(), Body: errBody}
	}
	if err != nil {
		return nil, hs, err
	}
	conn.SetReadLimit(MaxInboundBodyBytes)
	return conn, hs, nil
}

// ExtractWebSocketEventType extracts the top-level JSON "type" field if present.
func ExtractWebSocketEventType(frame []byte) string {
	trimmed := bytes.TrimSpace(frame)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return ""
	}
	var env struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(trimmed, &env) != nil {
		return ""
	}
	return strings.TrimSpace(env.Type)
}

// PrepareResponsesWSOutboundFrame applies native model rewriting, optional
// thinking overrides, and payload rules to client text frames carrying a model
// or response.create event.
func PrepareResponsesWSOutboundFrame(frame []byte, spec TargetSpec) ([]byte, error) {
	return prepareNativeOutboundBody(frame, spec)
}

// WriteWebSocketError emits a Responses-compatible WebSocket error event frame.
func WriteWebSocketError(ctx context.Context, conn *websocket.Conn, errType, message string) error {
	if conn == nil {
		return nil
	}
	if strings.TrimSpace(errType) == "" {
		errType = "upstream_error"
	}
	raw, err := json.Marshal(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
	if err != nil {
		return err
	}
	return conn.Write(ctx, websocket.MessageText, raw)
}

// WebSocketRelayHooks lets the gateway inspect/rewrite client frames and
// passively sniff/settle upstream Responses events during bidirectional relay.
type WebSocketRelayHooks struct {
	// OnClientText processes an outbound client text frame under relayCtx.
	// When rejectMsg is non-empty, the relay sends a WS error frame to the
	// client and skips forwarding that frame to upstream.
	OnClientText func(ctx context.Context, frame []byte, isFirst bool) (out []byte, rejectType, rejectMsg string, err error)
	// OnUpstreamText processes an inbound upstream text frame before forwarding
	// it to the client.
	OnUpstreamText func(frame []byte) []byte
}

// RelayResponsesWebSocket pumps frames bidirectionally between clientConn and
// upConn until either peer closes, an I/O error occurs, or ctx is canceled.
// Both goroutines are canceled and joined without blocking on peer close
// handshakes so upstream leases release immediately and zero goroutines leak.
func RelayResponsesWebSocket(
	ctx context.Context,
	clientConn, upConn *websocket.Conn,
	firstFrame []byte,
	hooks WebSocketRelayHooks,
) error {
	relayCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var clientWriteMu sync.Mutex
	writeClient := func(mt websocket.MessageType, data []byte) error {
		clientWriteMu.Lock()
		defer clientWriteMu.Unlock()
		return clientConn.Write(relayCtx, mt, data)
	}

	errCh := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		err := pumpWSClientToUpstream(relayCtx, clientConn, upConn, firstFrame, hooks.OnClientText, writeClient)
		cancel()
		_ = upConn.CloseNow()
		errCh <- err
	}()
	go func() {
		defer wg.Done()
		err := pumpWSUpstreamToClient(relayCtx, upConn, hooks.OnUpstreamText, writeClient)
		cancel()
		_ = clientConn.CloseNow()
		errCh <- err
	}()

	wg.Wait()
	_ = upConn.CloseNow()
	_ = clientConn.CloseNow()
	close(errCh)
	return pickRelayError(errCh, ctx.Err())
}

func pumpWSClientToUpstream(
	ctx context.Context,
	clientConn, upConn *websocket.Conn,
	firstFrame []byte,
	onClient func(context.Context, []byte, bool) ([]byte, string, string, error),
	writeClient func(websocket.MessageType, []byte) error,
) error {
	if len(firstFrame) > 0 {
		if err := forwardClientWSFrame(ctx, upConn, websocket.MessageText, firstFrame, true, onClient, writeClient); err != nil {
			return err
		}
	}
	for {
		mt, data, err := clientConn.Read(ctx)
		if err != nil {
			return err
		}
		if err := forwardClientWSFrame(ctx, upConn, mt, data, false, onClient, writeClient); err != nil {
			return err
		}
	}
}

func forwardClientWSFrame(
	ctx context.Context,
	upConn *websocket.Conn,
	mt websocket.MessageType,
	data []byte,
	isFirst bool,
	onClient func(context.Context, []byte, bool) ([]byte, string, string, error),
	writeClient func(websocket.MessageType, []byte) error,
) error {
	if mt != websocket.MessageText {
		raw, _ := json.Marshal(map[string]any{
			"type":  "error",
			"error": map[string]any{"type": "invalid_request", "message": "only UTF-8 JSON text frames are supported on /v1/responses WebSocket"},
		})
		return writeClient(websocket.MessageText, raw)
	}
	out := data
	if onClient != nil {
		var rejectType, rejectMsg string
		var err error
		out, rejectType, rejectMsg, err = onClient(ctx, data, isFirst)
		if err != nil {
			return err
		}
		if rejectMsg != "" {
			raw, _ := json.Marshal(map[string]any{
				"type":  "error",
				"error": map[string]any{"type": rejectType, "message": rejectMsg},
			})
			return writeClient(websocket.MessageText, raw)
		}
	}
	return upConn.Write(ctx, mt, out)
}

func pumpWSUpstreamToClient(
	ctx context.Context,
	upConn *websocket.Conn,
	onUpstream func([]byte) []byte,
	writeClient func(websocket.MessageType, []byte) error,
) error {
	for {
		mt, data, err := upConn.Read(ctx)
		if err != nil {
			return err
		}
		out := data
		if mt == websocket.MessageText {
			patched, _ := PatchRelayJSON(ProtoOpenAIResponses, data)
			out = patched
			if onUpstream != nil {
				out = onUpstream(out)
			}
		}
		if err := writeClient(mt, out); err != nil {
			return err
		}
	}
}

func pickRelayError(errCh <-chan error, parentErr error) error {
	if parentErr != nil {
		return parentErr
	}
	for err := range errCh {
		if err == nil || errors.Is(err, context.Canceled) {
			continue
		}
		if status := websocket.CloseStatus(err); status == websocket.StatusNormalClosure || status == websocket.StatusGoingAway {
			return nil
		}
		return err
	}
	return nil
}
