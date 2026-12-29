package protocol

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/futuretea/tea-ai/internal/protocol/ir"
)

const (
	holdStatePending   int32 = 0
	holdStateCommitted int32 = 1
	holdStateTimedOut  int32 = 2
)

// ForwardAttempt executes one upstream attempt with optional bounded pre-commit
// holding (HoldWriter) so multi-candidate failover never leaks partial frames.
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

func startBootstrapGuard(ctx context.Context, spec TargetSpec, hold HoldOptions) (context.Context, context.CancelFunc, *atomic.Int32, *time.Timer) {
	attemptCtx, cancel := context.WithCancel(ctx)
	state := &atomic.Int32{}
	if !hold.Enabled || hold.DisableBootstrapTimeout || (spec.PassthroughOnly && hold.BootstrapTimeout <= 0) {
		return attemptCtx, cancel, state, nil
	}
	wait := hold.BootstrapTimeout
	if wait <= 0 {
		wait = DefaultBootstrapWait
	}
	timer := time.AfterFunc(wait, func() {
		if state.CompareAndSwap(holdStatePending, holdStateTimedOut) {
			cancel()
		}
	})
	return attemptCtx, cancel, state, timer
}

// attemptCommitter is the single pre-commit/commit CAS gate shared by buffered
// and streaming responses. Its atomic state transitions monotonically from
// holdStatePending to either holdStateCommitted or holdStateTimedOut.
type attemptCommitter struct {
	w         http.ResponseWriter
	resp      *http.Response
	state     *atomic.Int32
	bootTimer *time.Timer
	rc        *http.ResponseController
	committed bool
}

func newAttemptCommitter(w http.ResponseWriter, resp *http.Response, state *atomic.Int32, bootTimer *time.Timer) *attemptCommitter {
	return &attemptCommitter{
		w: w, resp: resp, state: state, bootTimer: bootTimer, rc: http.NewResponseController(w),
	}
}

func (c *attemptCommitter) timedOut() bool {
	return !c.committed && c.state.Load() == holdStateTimedOut
}

func (c *attemptCommitter) claimCommit() error {
	if c.committed {
		return nil
	}
	if !c.state.CompareAndSwap(holdStatePending, holdStateCommitted) {
		return ErrBootstrapTimeout
	}
	if c.bootTimer != nil {
		c.bootTimer.Stop()
	}
	return nil
}

func (c *attemptCommitter) commitSSE(buf *bytes.Buffer) error {
	if c.committed {
		return nil
	}
	if err := c.claimCommit(); err != nil {
		return err
	}
	copySanitizedResponseHeaders(c.w.Header(), c.resp.Header, true)
	WriteSSEHeaders(c.w, c.resp.StatusCode)
	c.committed = true
	if buf != nil && buf.Len() > 0 {
		_, err := c.w.Write(buf.Bytes())
		// Release the up-to-1 MiB backing array immediately upon commit.
		*buf = bytes.Buffer{}
		if err != nil {
			return err
		}
	}
	if c.rc != nil {
		_ = c.rc.Flush()
	}
	return nil
}

func (c *attemptCommitter) writeStream(p []byte) error {
	if _, err := c.w.Write(p); err != nil {
		return err
	}
	if c.rc != nil {
		_ = c.rc.Flush()
	}
	return nil
}

func (c *attemptCommitter) commitBuffered(body []byte, contentType string, dropContentLength bool) error {
	if c.committed {
		return nil
	}
	if err := c.claimCommit(); err != nil {
		return err
	}
	copySanitizedResponseHeaders(c.w.Header(), c.resp.Header, dropContentLength)
	if contentType != "" {
		c.w.Header().Set("Content-Type", contentType)
	}
	if c.resp.StatusCode == http.StatusNoContent || c.resp.StatusCode == http.StatusNotModified {
		c.w.Header().Del("Content-Length")
		c.w.WriteHeader(c.resp.StatusCode)
		c.committed = true
		return nil
	}
	if dropContentLength {
		c.w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	c.w.WriteHeader(c.resp.StatusCode)
	c.committed = true
	if len(body) == 0 {
		return nil
	}
	_, err := c.w.Write(body)
	return err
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
	attemptCtx, cancel, state, bootTimer := startBootstrapGuard(ctx, spec, hold)
	defer cancel()
	if bootTimer != nil {
		defer bootTimer.Stop()
	}

	for attempt := range 2 {
		resp, err := doUpstreamHTTP(attemptCtx, r, outBody, spec, client)
		if err != nil {
			return httpErrorOutcome(start, state, err)
		}
		if !isNon2xxStatus(resp.StatusCode) {
			defer func() { _ = resp.Body.Close() }()
			return handle2xxUpstreamResponse(w, resp, spec, start, maxSSELine, hold, state, bootTimer)
		}
		out, nerr := handleNon2xxAttempt(resp, start, maxSSELine, state)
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

func httpErrorOutcome(start time.Time, state *atomic.Int32, err error) (AttemptOutcome, error) {
	if state.Load() == holdStateTimedOut {
		return AttemptOutcome{Result: Result{Duration: time.Since(start)}, TimedOut: true}, ErrBootstrapTimeout
	}
	return AttemptOutcome{Result: Result{Duration: time.Since(start)}}, err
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
	state *atomic.Int32,
	bootTimer *time.Timer,
) (AttemptOutcome, error) {
	committer := newAttemptCommitter(w, resp, state, bootTimer)
	if isEventStream(resp.Header.Get("Content-Type")) {
		return relaySSEAttempt(committer, resp, spec, start, maxSSELine, hold)
	}
	return handleBuffered2xxAttempt(committer, resp, spec, start, maxSSELine, hold.Enabled)
}

func handleNon2xxAttempt(resp *http.Response, start time.Time, limit int, state *atomic.Int32) (AttemptOutcome, error) {
	capLimit := DefaultHoldMaxBytes
	if limit > 0 && limit < capLimit {
		capLimit = limit
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, int64(capLimit)))
	if err != nil {
		if state.Load() == holdStateTimedOut {
			return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}, TimedOut: true}, ErrBootstrapTimeout
		}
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
	payload, out, err := readBounded2xxPayload(resp, start, limit, committer.state)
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
		return commitBufferedOutcome(committer, resp, clientBody, "application/json", true, true, Usage{}, start)
	}
	translated, usage, err := ir.TranslateResponse(spec.EffectiveUpstreamProtocol(), spec.Protocol, payload, spec.UpstreamModel)
	if err != nil {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, err
	}
	return commitBufferedOutcome(committer, resp, translated, "application/json", true, false, usage, start)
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
	return commitBufferedOutcome(committer, resp, patched, "", changed, inlineErr, sniffer.Usage(), start)
}

func commitBufferedOutcome(
	committer *attemptCommitter,
	resp *http.Response,
	body []byte,
	contentType string,
	dropContentLength, inlineErr bool,
	usage Usage,
	start time.Time,
) (AttemptOutcome, error) {
	writeErr := committer.commitBuffered(body, contentType, dropContentLength)
	if errors.Is(writeErr, ErrBootstrapTimeout) && !committer.committed {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}, TimedOut: true}, ErrBootstrapTimeout
	}
	return AttemptOutcome{
		Result: Result{
			StatusCode: resp.StatusCode, HeadersWritten: committer.committed,
			InlineErrorSeen: inlineErr, Usage: usage, Duration: time.Since(start),
		},
		Committed: committer.committed, InlineError: inlineErr,
	}, writeErr
}

func readBounded2xxPayload(resp *http.Response, start time.Time, limit int, state *atomic.Int32) ([]byte, AttemptOutcome, error) {
	payload, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		if state.Load() == holdStateTimedOut {
			return nil, AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}, TimedOut: true}, ErrBootstrapTimeout
		}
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
