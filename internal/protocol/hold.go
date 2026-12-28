package protocol

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

const (
	DefaultHoldMaxFrames = 48
	DefaultHoldMaxBytes  = 1 << 20 // 1 MiB
	DefaultBootstrapWait = 20 * time.Second

	holdStatePending   int32 = 0
	holdStateCommitted int32 = 1
	holdStateTimedOut  int32 = 2
)

var (
	ErrBootstrapTimeout = errors.New("upstream bootstrap timeout before first output")
	ErrEmptyStream      = errors.New("upstream closed stream without substantive output")
)

// HoldOptions configures pre-commit response buffering for transparent failover.
type HoldOptions struct {
	Enabled          bool
	MaxFrames        int
	MaxBytes         int
	BootstrapTimeout time.Duration
}

// AttemptOutcome holds the full outcome of a single upstream attempt. When
// Committed is false and HeldResponse is non-nil, zero bytes have been written
// to the client ResponseWriter so the caller may either fail over or flush it.
type AttemptOutcome struct {
	Result       Result
	Committed    bool
	HeldResponse *HeldResponse
	InlineError  bool
	EmptyStream  bool
	TimedOut     bool
}

// HeldResponse captures a complete non-committed upstream response (HTTP error,
// HTTP 200 inline JSON/SSE error, or empty SSE buffer) for inspection or replay.
type HeldResponse struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	ErrorBody  []byte
	IsSSE      bool
}

// WriteTo flushes a held upstream response to the downstream ResponseWriter.
func (hr *HeldResponse) WriteTo(w http.ResponseWriter) error {
	if hr == nil {
		return nil
	}
	copySanitizedResponseHeaders(w.Header(), hr.Headers, hr.IsSSE)
	if !hr.IsSSE {
		w.Header().Set("Content-Length", strconv.Itoa(len(hr.Body)))
	}
	w.WriteHeader(hr.StatusCode)
	if len(hr.Body) == 0 {
		return nil
	}
	_, err := w.Write(hr.Body)
	return err
}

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

func startBootstrapGuard(ctx context.Context, hold HoldOptions) (context.Context, context.CancelFunc, *atomic.Int32, *time.Timer) {
	attemptCtx, cancel := context.WithCancel(ctx)
	state := &atomic.Int32{}
	if !hold.Enabled {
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
	attemptCtx, cancel, state, bootTimer := startBootstrapGuard(ctx, hold)
	defer cancel()
	if bootTimer != nil {
		defer bootTimer.Stop()
	}
	resp, err := doUpstreamHTTP(attemptCtx, r, outBody, spec, client)
	if err != nil {
		if state.Load() == holdStateTimedOut {
			return AttemptOutcome{Result: Result{Duration: time.Since(start)}, TimedOut: true}, ErrBootstrapTimeout
		}
		return AttemptOutcome{Result: Result{Duration: time.Since(start)}}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return handleNon2xxAttempt(resp, start, maxSSELine, state)
	}
	sniffer := NewUsageSniffer(spec.Protocol)
	if isEventStream(resp.Header.Get("Content-Type")) {
		return dispatchSSEAttempt(w, resp, spec.Protocol, sniffer, start, maxSSELine, hold, state, bootTimer)
	}
	return handleBuffered2xxAttempt(w, resp, spec.Protocol, sniffer, start, maxSSELine, hold.Enabled, state, bootTimer)
}

func doUpstreamHTTP(ctx context.Context, r *http.Request, outBody []byte, spec TargetSpec, client *http.Client) (*http.Response, error) {
	req, err := buildUpstreamRequest(ctx, r, outBody, spec)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	return client.Do(req)
}

func dispatchSSEAttempt(
	w http.ResponseWriter,
	resp *http.Response,
	proto Protocol,
	sniffer *UsageSniffer,
	start time.Time,
	maxSSELine int,
	hold HoldOptions,
	state *atomic.Int32,
	bootTimer *time.Timer,
) (AttemptOutcome, error) {
	if !hold.Enabled {
		state.Store(holdStateCommitted)
		ttft, written, inlineErr, streamErr := relaySSEStreamDetail(w, resp, proto, sniffer, start, maxSSELine)
		return AttemptOutcome{
			Result: Result{
				StatusCode: resp.StatusCode, HeadersWritten: written, Streamed: true,
				InlineErrorSeen: inlineErr, Usage: sniffer.Usage(), TTFT: ttft, Duration: time.Since(start),
			},
			Committed:   written,
			InlineError: inlineErr,
		}, streamErr
	}
	st := &sseHoldState{
		w:         w,
		resp:      resp,
		proto:     proto,
		sniffer:   sniffer,
		start:     start,
		maxFrames: positiveOr(hold.MaxFrames, DefaultHoldMaxFrames),
		maxBytes:  positiveOr(hold.MaxBytes, DefaultHoldMaxBytes),
		state:     state,
		bootTimer: bootTimer,
		rc:        http.NewResponseController(w),
	}
	return st.relay(maxSSELine)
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
		Result:    Result{StatusCode: resp.StatusCode, Duration: time.Since(start)},
		Committed: false,
		HeldResponse: &HeldResponse{
			StatusCode: resp.StatusCode,
			Headers:    resp.Header.Clone(),
			Body:       raw,
			ErrorBody:  raw,
			IsSSE:      isEventStream(resp.Header.Get("Content-Type")),
		},
	}, nil
}

func handleBuffered2xxAttempt(
	w http.ResponseWriter,
	resp *http.Response,
	proto Protocol,
	sniffer *UsageSniffer,
	start time.Time,
	limit int,
	holdEnabled bool,
	state *atomic.Int32,
	bootTimer *time.Timer,
) (AttemptOutcome, error) {
	payload, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		if state.Load() == holdStateTimedOut {
			return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}, TimedOut: true}, ErrBootstrapTimeout
		}
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, err
	}
	if len(payload) > limit {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, ErrSSELineTooLarge
	}
	patched, changed := PatchRelayJSON(proto, payload)
	sniffer.ObserveJSON(patched)

	inlineErr := isInlineErrorJSON(patched)
	if holdEnabled && inlineErr {
		return AttemptOutcome{
			Result:      Result{StatusCode: resp.StatusCode, InlineErrorSeen: true, Usage: sniffer.Usage(), Duration: time.Since(start)},
			Committed:   false,
			InlineError: true,
			HeldResponse: &HeldResponse{
				StatusCode: resp.StatusCode,
				Headers:    resp.Header.Clone(),
				Body:       patched,
				ErrorBody:  patched,
			},
		}, nil
	}
	if holdEnabled && !state.CompareAndSwap(holdStatePending, holdStateCommitted) {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}, TimedOut: true}, ErrBootstrapTimeout
	}
	if bootTimer != nil {
		bootTimer.Stop()
	}
	copySanitizedResponseHeaders(w.Header(), resp.Header, changed)
	if changed {
		w.Header().Set("Content-Length", strconv.Itoa(len(patched)))
	}
	w.WriteHeader(resp.StatusCode)
	_, writeErr := w.Write(patched)
	return AttemptOutcome{
		Result: Result{
			StatusCode: resp.StatusCode, HeadersWritten: true, InlineErrorSeen: inlineErr,
			Usage: sniffer.Usage(), Duration: time.Since(start),
		},
		Committed:   true,
		InlineError: inlineErr,
	}, writeErr
}

func positiveOr(val, def int) int {
	if val > 0 {
		return val
	}
	return def
}
