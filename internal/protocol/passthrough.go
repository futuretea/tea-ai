package protocol

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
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
	"forwarded":        {},
	"x-real-ip":        {},
	"true-client-ip":   {},
	"x-tea-session-id": {},
	"cookie":           {},
	"origin":           {},
	"referer":          {},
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

// Forward executes a native fast-path passthrough to spec.UpstreamURL with
// inbound credential stripping, in-place model rewriting, streaming SSE relay,
// and passive usage sniffing.
func Forward(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	body []byte,
	spec TargetSpec,
	client *http.Client,
) (Result, error) {
	if spec.IsCrossProtocol() {
		out, err := ForwardAttempt(ctx, w, r, body, spec, client, HoldOptions{Enabled: false})
		if out.HeldResponse != nil && !out.Committed {
			_ = out.HeldResponse.WriteTo(w)
			out.Result.HeadersWritten = true
		}
		return out.Result, err
	}
	return forwardWithSSELimit(ctx, w, r, body, spec, client, MaxSSELineBytes)
}

func forwardWithSSELimit(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	body []byte,
	spec TargetSpec,
	client *http.Client,
	maxSSELine int,
) (Result, error) {
	start := time.Now()
	outBody, err := prepareOutboundBody(body, spec)
	if err != nil {
		return Result{}, err
	}
	req, err := buildUpstreamRequest(ctx, r, outBody, spec)
	if err != nil {
		return Result{}, err
	}
	if client == nil {
		client = foundation.DefaultOutboundHTTPClient(0)
	}
	resp, err := client.Do(req)
	if err != nil {
		return Result{Duration: time.Since(start)}, err
	}
	defer resp.Body.Close()

	sniffer := NewUsageSniffer(spec.Protocol)
	if isEventStream(resp.Header.Get("Content-Type")) {
		ttft, written, streamErr := relaySSEStream(w, resp, spec.Protocol, sniffer, start, maxSSELine)
		return Result{
			StatusCode:     resp.StatusCode,
			HeadersWritten: written,
			Streamed:       true,
			Usage:          sniffer.Usage(),
			TTFT:           ttft,
			Duration:       time.Since(start),
		}, streamErr
	}
	written, err := relayBufferedResponse(w, resp, spec.Protocol, sniffer, maxSSELine)
	return Result{
		StatusCode:     resp.StatusCode,
		HeadersWritten: written,
		Streamed:       false,
		Usage:          sniffer.Usage(),
		Duration:       time.Since(start),
	}, err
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

func relayBufferedResponse(w http.ResponseWriter, resp *http.Response, proto Protocol, sniffer *UsageSniffer, limit int) (bool, error) {
	payload, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return false, err
	}
	if len(payload) > limit {
		return false, ErrSSELineTooLarge
	}
	patched, changed := PatchRelayJSON(proto, payload)
	sniffer.ObserveJSON(patched)

	copySanitizedResponseHeaders(w.Header(), resp.Header, changed)
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotModified {
		w.Header().Del("Content-Length")
		w.WriteHeader(resp.StatusCode)
		return true, nil
	}
	if changed {
		w.Header().Set("Content-Length", strconv.Itoa(len(patched)))
	}
	w.WriteHeader(resp.StatusCode)
	_, err = w.Write(patched)
	return true, err
}

func relaySSEStream(
	w http.ResponseWriter,
	resp *http.Response,
	proto Protocol,
	sniffer *UsageSniffer,
	start time.Time,
	maxLine int,
) (time.Duration, bool, error) {
	ttft, written, _, err := relaySSEStreamDetail(w, resp, proto, sniffer, start, maxLine)
	return ttft, written, err
}

func relaySSEStreamDetail(
	w http.ResponseWriter,
	resp *http.Response,
	proto Protocol,
	sniffer *UsageSniffer,
	start time.Time,
	maxLine int,
) (time.Duration, bool, bool, error) {
	copySanitizedResponseHeaders(w.Header(), resp.Header, true)
	WriteSSEHeaders(w, resp.StatusCode)
	rc := http.NewResponseController(w)
	_ = rc.Flush()

	reader := bufio.NewReaderSize(resp.Body, 32*1024)
	var ttft time.Duration
	inlineErr := false
	for {
		line, eof, err := readBoundedLine(reader, maxLine)
		if err != nil {
			return ttft, true, inlineErr, err
		}
		if len(line) > 0 {
			outLine, payload, hasData := processSSELineDetail(proto, line, sniffer)
			if hasData {
				if ttft == 0 {
					ttft = time.Since(start)
				}
				if isInlineErrorJSON(payload) {
					inlineErr = true
				}
			}
			if _, werr := w.Write(outLine); werr != nil {
				return ttft, true, inlineErr, werr
			}
			_ = rc.Flush()
		}
		if eof {
			return ttft, true, inlineErr, nil
		}
	}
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
