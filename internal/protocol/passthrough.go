package protocol

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/klauspost/compress/zstd"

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
	"forwarded":                {},
	"via":                      {},
	"cdn-loop":                 {},
	"x-real-ip":                {},
	"x-client-ip":              {},
	"x-original-forwarded-for": {},
	"x-cluster-client-ip":      {},
	"true-client-ip":           {},
	"fastly-client-ip":         {},
	"fly-client-ip":            {},
	"x-azure-clientip":         {},
	"x-arr-log-id":             {},
	"cookie":                   {},
	"origin":                   {},
	"referer":                  {},
}

// ReadInboundBody enforces MaxInboundBodyBytes and transparently decompresses
// bounded gzip and zstd request bodies while rejecting unsupported encodings with 415.
func ReadInboundBody(r *http.Request) ([]byte, int, error) {
	return ReadInboundBodyLimit(r, MaxInboundBodyBytes)
}

func ReadInboundBodyLimit(r *http.Request, limit int64) ([]byte, int, error) {
	if r.Body == nil {
		return nil, http.StatusOK, nil
	}
	reader, limitedWire, cleanup, status, err := openInboundBodyReader(r, limit)
	if err != nil {
		return nil, status, err
	}
	defer cleanup()

	data, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if int64(len(data)) > limit {
		return nil, http.StatusRequestEntityTooLarge, ErrBodyTooLarge
	}
	if err != nil {
		if limitedWire != nil && limitedWire.N == 0 {
			return nil, http.StatusRequestEntityTooLarge, ErrBodyTooLarge
		}
		return nil, http.StatusBadRequest, fmt.Errorf("read request body: %w", err)
	}
	return data, http.StatusOK, nil
}

func openInboundBodyReader(r *http.Request, limit int64) (io.Reader, *io.LimitedReader, func(), int, error) {
	noop := func() {}
	enc, err := singleContentEncoding(r.Header.Values("Content-Encoding"))
	if err != nil {
		return nil, nil, noop, http.StatusUnsupportedMediaType, err
	}
	switch enc {
	case "", "identity":
		return r.Body, nil, noop, http.StatusOK, nil
	case "gzip", "x-gzip":
		lw := &io.LimitedReader{R: r.Body, N: limit + 1}
		gz, err := gzip.NewReader(lw)
		if err != nil {
			return nil, nil, noop, http.StatusBadRequest, fmt.Errorf("invalid gzip request body: %w", err)
		}
		return gz, lw, func() { _ = gz.Close() }, http.StatusOK, nil
	case "zstd":
		lw := &io.LimitedReader{R: r.Body, N: limit + 1}
		dec, err := zstd.NewReader(lw, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(MaxInboundBodyBytes)))
		if err != nil {
			return nil, nil, noop, http.StatusBadRequest, fmt.Errorf("invalid zstd request body: %w", err)
		}
		return dec, lw, dec.Close, http.StatusOK, nil
	default:
		return nil, nil, noop, http.StatusUnsupportedMediaType, fmt.Errorf("%w: %s", ErrUnsupportedEnc, enc)
	}
}

func singleContentEncoding(vals []string) (string, error) {
	var enc string
	for _, raw := range vals {
		for part := range strings.SplitSeq(raw, ",") {
			tok := strings.ToLower(strings.TrimSpace(part))
			if tok == "" {
				continue
			}
			if enc != "" {
				return "", fmt.Errorf("%w: stacked encoding", ErrUnsupportedEnc)
			}
			enc = tok
		}
	}
	return enc, nil
}

// CopySanitizedRequestHeaders copies non-hop-by-hop, non-credential, non-boundary
// headers to dst and strips Accept-Encoding so Go's http.Transport advertises
// standard gzip and transparently decompresses responses for plain-text sniffing.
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
	if _, ok := proxyBoundaryStripHeaders[lower]; ok || hasProxyOrBrowserHeaderPrefix(lower) {
		return true
	}
	switch lower {
	case "host", "content-length", "content-encoding", "accept-encoding":
		return true
	default:
		return false
	}
}

var proxyBoundaryHeaderPrefixes = []string{
	"x-forwarded-",
	"cf-",
	"tailscale-",
	"x-hc-",
	"x-envoy-",
	"x-proxy-",
	"x-vercel-",
	"x-fly-",
	"x-railway-",
	"x-render-",
	"x-nginx-",
	"x-tea-",
	"sec-",
}

func hasProxyOrBrowserHeaderPrefix(lower string) bool {
	for _, prefix := range proxyBoundaryHeaderPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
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
	// Re-assert transport encoding absence (letting net/http negotiate gzip and
	// auto-decompress transparently) and resolved provider credentials after ExtraHeaders.
	req.Header.Del("Accept-Encoding")
	if spec.AuthHeaderName != "" && spec.AuthHeaderValue != "" {
		req.Header.Set(spec.AuthHeaderName, spec.AuthHeaderValue)
	}
	applyAnthropicHeaderHygiene(req.Header, spec)
	return req, nil
}

func applyAnthropicHeaderHygiene(h http.Header, spec TargetSpec) {
	if spec.EffectiveUpstreamProtocol() != ProtoAnthropicMessages {
		return
	}
	if h.Get("anthropic-version") == "" {
		h.Set("anthropic-version", "2023-06-01")
	}
	if vals := h.Values("Accept"); len(vals) > 0 && !hasConcreteAcceptMedia(vals) {
		h.Set("Accept", "application/json, text/event-stream")
	}
	if !spec.PassthroughOnly {
		stripOAuthAnthropicBetas(h)
	}
}

func hasConcreteAcceptMedia(vals []string) bool {
	for _, v := range vals {
		for part := range strings.SplitSeq(v, ",") {
			media, _, _ := strings.Cut(part, ";")
			media = strings.TrimSpace(media)
			if media != "" && media != "*/*" && media != "*" {
				return true
			}
		}
	}
	return false
}

func stripOAuthAnthropicBetas(h http.Header) {
	vals := h.Values("Anthropic-Beta")
	if len(vals) == 0 {
		return
	}
	var kept []string
	removed := false
	for _, v := range vals {
		for part := range strings.SplitSeq(v, ",") {
			tok := strings.TrimSpace(part)
			if tok == "" {
				continue
			}
			if strings.HasPrefix(strings.ToLower(tok), "oauth-") {
				removed = true
				continue
			}
			kept = append(kept, tok)
		}
	}
	if !removed {
		return
	}
	if len(kept) == 0 {
		h.Del("Anthropic-Beta")
		return
	}
	h.Set("Anthropic-Beta", strings.Join(kept, ","))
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
