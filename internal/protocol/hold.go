package protocol

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/protocol/ir"
)

// ForwardAttempt executes one upstream attempt with optional bounded pre-commit
// holding (HoldWriter) so multi-candidate failover never leaks partial frames.
//
// Two-stage timeout contract:
//  1. Before HTTP response headers arrive, upstream liveness is bounded by the
//     HTTP Transport's ResponseHeaderTimeout (default 5m) so dead upstreams fail
//     over cleanly.
//  2. After HTTP 200 text/event-stream headers arrive while HoldWriter buffers
//     pre-substantive frames, expiring BootstrapTimeout commits SSE headers and
//     flushes the held buffer to the client WITHOUT canceling the healthy
//     upstream request.
func ForwardAttempt(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	body []byte,
	spec TargetSpec,
	client *http.Client,
	hold HoldOptions,
) (AttemptOutcome, error) {
	return forwardAttemptWithLimit(ctx, w, r, body, spec, client, hold, MaxSSELineBytes)
}

func forwardAttemptWithLimit(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	body []byte,
	spec TargetSpec,
	client *http.Client,
	hold HoldOptions,
	maxSSELine int,
) (AttemptOutcome, error) {
	start := time.Now()
	outBody, err := prepareOutboundBody(body, spec)
	if err != nil {
		return AttemptOutcome{}, err
	}

	for attempt := range 2 {
		resp, err := doUpstreamHTTP(ctx, r, outBody, spec, client)
		if err != nil {
			return AttemptOutcome{Result: Result{Duration: time.Since(start)}}, err
		}
		if !isNon2xxStatus(resp.StatusCode) {
			defer func() { _ = resp.Body.Close() }()
			return handle2xxUpstreamResponse(w, resp, spec, start, maxSSELine, hold)
		}
		out, nerr := handleNon2xxAttempt(resp, start, maxSSELine)
		_ = resp.Body.Close()
		if attempt == 0 {
			if downgraded, ok := maybeDowngradeAnthropicTTL(spec, resp.StatusCode, out, nerr, outBody); ok {
				outBody = downgraded
				continue
			}
		}
		return out, nerr
	}
	return AttemptOutcome{Result: Result{Duration: time.Since(start)}}, nil
}

func isNon2xxStatus(code int) bool { return code < 200 || code >= 300 }

func maybeDowngradeAnthropicTTL(spec TargetSpec, status int, out AttemptOutcome, nerr error, outBody []byte) ([]byte, bool) {
	if nerr != nil || out.HeldResponse == nil || !shouldRetryAnthropicTTL400(spec, status, out.HeldResponse.ErrorBody) {
		return nil, false
	}
	return ir.DowngradeAnthropicCacheTTL(outBody)
}

func shouldRetryAnthropicTTL400(spec TargetSpec, status int, errBody []byte) bool {
	if spec.PassthroughOnly || spec.EffectiveUpstreamProtocol() != ProtoAnthropicMessages || status != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(string(errBody))
	return strings.Contains(lower, "ttl") || strings.Contains(lower, "1h") || strings.Contains(lower, "cache_control")
}

func handle2xxUpstreamResponse(
	w http.ResponseWriter,
	resp *http.Response,
	spec TargetSpec,
	start time.Time,
	maxSSELine int,
	hold HoldOptions,
) (AttemptOutcome, error) {
	committer := newAttemptCommitter(w, resp)
	if isEventStream(resp.Header.Get("Content-Type")) {
		return relaySSEAttempt(committer, resp, spec, start, maxSSELine, hold)
	}
	return handleBuffered2xxAttempt(committer, resp, spec, start, maxSSELine, hold.Enabled)
}

func handleNon2xxAttempt(resp *http.Response, start time.Time, limit int) (AttemptOutcome, error) {
	capLimit := DefaultHoldMaxBytes
	if limit > 0 && limit < capLimit {
		capLimit = limit
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(capLimit)))
	if err != nil {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, err
	}
	return AttemptOutcome{
		Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)},
		HeldResponse: &HeldResponse{
			StatusCode: resp.StatusCode, Headers: resp.Header.Clone(),
			Body: raw, ErrorBody: raw, IsSSE: isEventStream(resp.Header.Get("Content-Type")),
		},
	}, nil
}

func handleBuffered2xxAttempt(
	committer *attemptCommitter,
	resp *http.Response,
	spec TargetSpec,
	start time.Time,
	limit int,
	holdEnabled bool,
) (AttemptOutcome, error) {
	payload, out, err := readBounded2xxPayload(resp, start, limit)
	if err != nil {
		return out, err
	}
	if spec.IsCrossProtocol() {
		return handleCrossProtocolBuffered2xx(committer, resp, spec, payload, start, holdEnabled)
	}
	return handleNativeBuffered2xx(committer, resp, spec.Protocol, payload, start, holdEnabled)
}

func handleCrossProtocolBuffered2xx(
	committer *attemptCommitter,
	resp *http.Response,
	spec TargetSpec,
	payload []byte,
	start time.Time,
	holdEnabled bool,
) (AttemptOutcome, error) {
	if ir.IsInlineErrorJSON(payload) {
		clientBody := formatClientProtocolErrorJSON(spec.Protocol, ir.ExtractErrorMessageJSON(payload))
		if holdEnabled {
			headers := resp.Header.Clone()
			headers.Set("Content-Type", "application/json")
			headers.Del("Content-Length")
			headers.Del("Content-Encoding")
			return AttemptOutcome{
				Result:      Result{StatusCode: resp.StatusCode, InlineErrorSeen: true, Duration: time.Since(start)},
				InlineError: true,
				HeldResponse: &HeldResponse{
					StatusCode: resp.StatusCode, Headers: headers,
					Body: clientBody, ErrorBody: append([]byte(nil), payload...),
				},
			}, nil
		}
		return commitBufferedOutcome(committer, resp, clientBody, "application/json", true, true, payload, Usage{}, start)
	}
	translated, usage, err := ir.TranslateResponse(spec.EffectiveUpstreamProtocol(), spec.Protocol, payload, spec.UpstreamModel)
	if err != nil {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, err
	}
	return commitBufferedOutcome(committer, resp, translated, "application/json", true, false, nil, usage, start)
}

func handleNativeBuffered2xx(
	committer *attemptCommitter,
	resp *http.Response,
	proto Protocol,
	payload []byte,
	start time.Time,
	holdEnabled bool,
) (AttemptOutcome, error) {
	sniffer := NewUsageSniffer(proto)
	patched, changed := PatchRelayJSON(proto, payload)
	sniffer.ObserveJSON(patched)

	inlineErr := ir.IsInlineErrorJSON(patched)
	if holdEnabled && inlineErr {
		return AttemptOutcome{
			Result:      Result{StatusCode: resp.StatusCode, InlineErrorSeen: true, Usage: sniffer.Usage(), Duration: time.Since(start)},
			InlineError: true,
			HeldResponse: &HeldResponse{
				StatusCode: resp.StatusCode, Headers: resp.Header.Clone(), Body: patched, ErrorBody: patched,
			},
		}, nil
	}
	var errBody []byte
	if inlineErr {
		errBody = patched
	}
	return commitBufferedOutcome(committer, resp, patched, "", changed, inlineErr, errBody, sniffer.Usage(), start)
}

func commitBufferedOutcome(
	committer *attemptCommitter,
	resp *http.Response,
	body []byte,
	contentType string,
	dropContentLength, inlineErr bool,
	inlineErrBody []byte,
	usage Usage,
	start time.Time,
) (AttemptOutcome, error) {
	writeErr := committer.commitBuffered(body, contentType, dropContentLength)
	committed := committer.isCommitted()
	return AttemptOutcome{
		Result: Result{
			StatusCode: resp.StatusCode, HeadersWritten: committed,
			InlineErrorSeen: inlineErr, InlineErrorBody: CapInlineErrorBody(inlineErrBody),
			Usage: usage, Duration: time.Since(start),
		},
		Committed: committed, InlineError: inlineErr,
	}, writeErr
}

func readBounded2xxPayload(resp *http.Response, start time.Time, limit int) ([]byte, AttemptOutcome, error) {
	payload, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return nil, AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, err
	}
	if len(payload) > limit {
		return nil, AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, ErrSSELineTooLarge
	}
	return payload, AttemptOutcome{}, nil
}

func positiveOr(val, def int) int {
	if val > 0 {
		return val
	}
	return def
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
