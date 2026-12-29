package protocol

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/protocol/ir"
)

var (
	ErrBodyTooLarge    = errors.New("request body exceeds maximum allowed size")
	ErrUnsupportedEnc  = errors.New("unsupported Content-Encoding")
	ErrSSELineTooLarge = errors.New("SSE line exceeds maximum allowed size")
)

var hopByHopHeaders = map[string]struct{}{
	"connection":          {},
	"keep-alive":          {},
	"proxy-authenticate":  {},
	"proxy-authorization": {},
	"te":                  {},
	"trailer":             {},
	"transfer-encoding":   {},
	"upgrade":             {},
}

var inboundCredentialHeaders = map[string]struct{}{
	"authorization":  {},
	"x-api-key":      {},
	"x-goog-api-key": {},
}

var proxyBoundaryStripHeaders = map[string]struct{}{
	"forwarded":                        {},
	"x-real-ip":                        {},
	"true-client-ip":                   {},
	strings.ToLower(SessionHeaderName): {},
	"cookie":                           {},
	"origin":                           {},
	"referer":                          {},
}

// ReadInboundBody enforces MaxInboundBodyBytes and transparently decompresses
// bounded gzip request bodies while rejecting unsupported encodings with 415.
func ReadInboundBody(r *http.Request) ([]byte, int, error) {
	return ReadInboundBodyLimit(r, MaxInboundBodyBytes)
}

func ReadInboundBodyLimit(r *http.Request, limit int64) ([]byte, int, error) {
	if r.Body == nil {
		return nil, http.StatusOK, nil
	}
	enc := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Encoding")))
	var reader io.Reader = r.Body
	switch enc {
	case "", "identity":
	case "gzip":
		gz, err := gzip.NewReader(io.LimitReader(r.Body, limit+1))
		if err != nil {
			return nil, http.StatusBadRequest, fmt.Errorf("invalid gzip request body: %w", err)
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	default:
		return nil, http.StatusUnsupportedMediaType, fmt.Errorf("%w: %s", ErrUnsupportedEnc, enc)
	}
	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, http.StatusBadRequest, fmt.Errorf("read request body: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, http.StatusRequestEntityTooLarge, ErrBodyTooLarge
	}
	return data, http.StatusOK, nil
}

// CopySanitizedRequestHeaders copies non-hop-by-hop, non-credential headers to
// dst and forces Accept-Encoding: identity so streaming sniffers see plain text.
func CopySanitizedRequestHeaders(dst, src http.Header) {
	connTokens := connectionHeaderTokens(src)
	for k, vals := range src {
		lower := strings.ToLower(k)
		if shouldStripRequestHeader(lower, connTokens) {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
	dst.Set("Accept-Encoding", "identity")
}

func shouldStripRequestHeader(lower string, connTokens map[string]struct{}) bool {
	if _, ok := hopByHopHeaders[lower]; ok {
		return true
	}
	if _, ok := inboundCredentialHeaders[lower]; ok {
		return true
	}
	if _, ok := connTokens[lower]; ok {
		return true
	}
	if _, ok := proxyBoundaryStripHeaders[lower]; ok || strings.HasPrefix(lower, "x-forwarded-") || strings.HasPrefix(lower, "cf-") {
		return true
	}
	switch lower {
	case "host", "content-length", "content-encoding", "accept-encoding":
		return true
	default:
		return false
	}
}

func copySanitizedResponseHeaders(dst, src http.Header, dropContentLength bool) {
	connTokens := connectionHeaderTokens(src)
	for k, vals := range src {
		lower := strings.ToLower(k)
		if _, ok := hopByHopHeaders[lower]; ok {
			continue
		}
		if _, ok := connTokens[lower]; ok {
			continue
		}
		if dropContentLength && (lower == "content-length" || lower == "content-encoding") {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func connectionHeaderTokens(h http.Header) map[string]struct{} {
	tokens := map[string]struct{}{}
	for _, raw := range h.Values("Connection") {
		for _, part := range strings.Split(raw, ",") {
			if tok := strings.ToLower(strings.TrimSpace(part)); tok != "" {
				tokens[tok] = struct{}{}
			}
		}
	}
	return tokens
}

// Forward executes a single upstream call through ForwardAttempt without
// pre-commit holding, flushing any uncommitted HeldResponse directly.
func Forward(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	body []byte,
	spec TargetSpec,
	client *http.Client,
) (Result, error) {
	out, err := ForwardAttempt(ctx, w, r, body, spec, client, HoldOptions{Enabled: false})
	if out.HeldResponse != nil && !out.Committed {
		werr := out.HeldResponse.WriteTo(w)
		out.Result.HeadersWritten = true
		if err == nil {
			err = werr
		}
	}
	return out.Result, err
}

func prepareOutboundBody(body []byte, spec TargetSpec) ([]byte, error) {
	if spec.IsCrossProtocol() {
		return prepareCrossProtocolBody(body, spec)
	}
	return prepareNativeOutboundBody(body, spec)
}

func prepareCrossProtocolBody(body []byte, spec TargetSpec) ([]byte, error) {
	if spec.PassthroughOnly {
		return nil, fmt.Errorf("%w: cross-protocol translation is forbidden for passthrough_only providers", ErrInvalidRequest)
	}
	translated, _, err := ir.TranslateRequest(
		spec.Protocol,
		spec.EffectiveUpstreamProtocol(),
		body,
		spec.UpstreamModel,
		spec.ThinkingOverride,
		spec.GeminiStream,
	)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	return ApplyPayloadRules(translated, spec.PayloadRules)
}

func prepareNativeOutboundBody(body []byte, spec TargetSpec) ([]byte, error) {
	out := body
	if spec.RewriteBody && len(out) > 0 && spec.UpstreamModel != "" {
		var err error
		out, err = RewriteTopLevelModel(out, spec.UpstreamModel)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
	}
	if spec.ThinkingOverride != nil {
		var err error
		out, err = ir.ApplyThinkingToNativeJSON(spec.Protocol, out, spec.ThinkingOverride)
		if err != nil {
			return nil, err
		}
	}
	return ApplyPayloadRules(out, spec.PayloadRules)
}

func buildUpstreamRequest(ctx context.Context, inbound *http.Request, body []byte, spec TargetSpec) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, inbound.Method, spec.UpstreamURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	CopySanitizedRequestHeaders(req.Header, inbound.Header)
	for k, v := range spec.ExtraHeaders {
		req.Header.Set(k, v)
	}
	// Preserve caller transparency: when neither the inbound client nor provider
	// headers specify User-Agent, prevent net/http from injecting Go-http-client/1.1.
	if _, hasUA := req.Header["User-Agent"]; !hasUA {
		req.Header["User-Agent"] = []string{""}
	}
	// Re-assert transport encoding and resolved provider credentials after ExtraHeaders
	// so custom config headers can never disable plain-text sniffing or override auth.
	req.Header.Set("Accept-Encoding", "identity")
	if spec.AuthHeaderName != "" && spec.AuthHeaderValue != "" {
		req.Header.Set(spec.AuthHeaderName, spec.AuthHeaderValue)
	}
	if spec.EffectiveUpstreamProtocol() == ProtoAnthropicMessages && req.Header.Get("anthropic-version") == "" {
		req.Header.Set("anthropic-version", "2023-06-01")
	}
	return req, nil
}

func doUpstreamHTTP(ctx context.Context, r *http.Request, outBody []byte, spec TargetSpec, client *http.Client) (*http.Response, error) {
	req, err := buildUpstreamRequest(ctx, r, outBody, spec)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = foundation.DefaultOutboundHTTPClient(0)
	}
	return client.Do(req)
}

func isEventStream(contentType string) bool {
	return strings.Contains(strings.ToLower(contentType), "text/event-stream")
}

// WriteSSEHeaders is the single repository gate for committing text/event-stream
// responses. It guarantees a text/event-stream Content-Type and unconditionally
// sets X-Accel-Buffering: no so reverse proxies (Nginx/Caddy) never buffer frames.
func WriteSSEHeaders(w http.ResponseWriter, status int) {
	if !isEventStream(w.Header().Get("Content-Type")) {
		w.Header().Set("Content-Type", "text/event-stream")
	}
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(status)
}

func splitSSEDataLine(line []byte) (prefix, payload, ending []byte, ok bool) {
	body := line
	switch {
	case bytes.HasSuffix(body, []byte("\r\n")):
		ending = []byte("\r\n")
		body = body[:len(body)-2]
	case bytes.HasSuffix(body, []byte("\n")):
		ending = []byte("\n")
		body = body[:len(body)-1]
	}
	switch {
	case bytes.HasPrefix(body, []byte("data: ")):
		return []byte("data: "), body[6:], ending, true
	case bytes.HasPrefix(body, []byte("data:")):
		return []byte("data:"), body[5:], ending, true
	default:
		return nil, nil, nil, false
	}
}

func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var line []byte
	for {
		frag, err := r.ReadSlice('\n')
		if len(line)+len(frag) > maxBytes {
			return nil, false, ErrSSELineTooLarge
		}
		line = append(line, frag...)
		if err == nil {
			return line, false, nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(err, io.EOF) {
			return line, true, nil
		}
		return nil, false, err
	}
}

func formatClientProtocolErrorJSON(proto Protocol, msg string) []byte {
	if strings.TrimSpace(msg) == "" {
		msg = "upstream error"
	}
	var payload any
	switch proto {
	case ProtoAnthropicMessages:
		payload = map[string]any{"type": "error", "error": map[string]any{"type": "api_error", "message": msg}}
	case ProtoGemini:
		payload = map[string]any{"error": map[string]any{"code": http.StatusOK, "message": msg, "status": "INTERNAL"}}
	default:
		payload = map[string]any{"error": map[string]any{"message": msg, "type": "upstream_error"}}
	}
	raw, _ := json.Marshal(payload)
	return raw
}
