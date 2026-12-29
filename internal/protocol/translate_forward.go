package protocol

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/futuretea/tea-ai/internal/protocol/ir"
)

func prepareOutboundBody(body []byte, spec TargetSpec) ([]byte, error) {
	if spec.IsCrossProtocol() {
		if spec.PassthroughOnly {
			return nil, fmt.Errorf("%w: cross-protocol translation is forbidden for passthrough_only providers", ErrInvalidRequest)
		}
		translated, _, err := ir.TranslateRequest(
			ir.Protocol(spec.Protocol),
			ir.Protocol(spec.EffectiveUpstreamProtocol()),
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
		out, err = ir.ApplyThinkingToNativeJSON(ir.Protocol(spec.Protocol), out, spec.ThinkingOverride)
		if err != nil {
			return nil, err
		}
	}
	return ApplyPayloadRules(out, spec.PayloadRules)
}

func shouldRetryAnthropicTTL400(spec TargetSpec, status int, errBody []byte) bool {
	if spec.PassthroughOnly || spec.EffectiveUpstreamProtocol() != ProtoAnthropicMessages || status != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(string(errBody))
	return strings.Contains(lower, "ttl") || strings.Contains(lower, "1h") || strings.Contains(lower, "cache_control")
}

func handleTranslatedBuffered2xx(
	w http.ResponseWriter,
	resp *http.Response,
	spec TargetSpec,
	payload []byte,
	start time.Time,
	holdEnabled bool,
	state *atomic.Int32,
	bootTimer *time.Timer,
) (AttemptOutcome, error) {
	translated, irUsage, err := ir.TranslateResponse(
		ir.Protocol(spec.EffectiveUpstreamProtocol()),
		ir.Protocol(spec.Protocol),
		payload,
		spec.UpstreamModel,
	)
	if err != nil {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, err
	}
	usage := fromIRUsage(irUsage)
	if holdEnabled && !state.CompareAndSwap(holdStatePending, holdStateCommitted) {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}, TimedOut: true}, ErrBootstrapTimeout
	}
	if bootTimer != nil {
		bootTimer.Stop()
	}
	copySanitizedResponseHeaders(w.Header(), resp.Header, true)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(translated)))
	w.WriteHeader(resp.StatusCode)
	_, writeErr := w.Write(translated)
	return AttemptOutcome{
		Result:    Result{StatusCode: resp.StatusCode, HeadersWritten: true, Usage: usage, Duration: time.Since(start)},
		Committed: true,
	}, writeErr
}

type sseTranslateState struct {
	w          http.ResponseWriter
	resp       *http.Response
	spec       TargetSpec
	tr         *ir.StreamTranslator
	hold       bool
	maxFrames  int
	maxBytes   int
	buf        bytes.Buffer
	frames     int
	start      time.Time
	ttft       time.Duration
	state      *atomic.Int32
	bootTimer  *time.Timer
	rc         *http.ResponseController
	flushedOut bool
}

func relayTranslatedSSE(
	w http.ResponseWriter,
	resp *http.Response,
	spec TargetSpec,
	start time.Time,
	maxLine int,
	hold HoldOptions,
	state *atomic.Int32,
	bootTimer *time.Timer,
) (AttemptOutcome, error) {
	tr, err := ir.NewStreamTranslator(ir.Protocol(spec.EffectiveUpstreamProtocol()), ir.Protocol(spec.Protocol), spec.UpstreamModel)
	if err != nil {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, err
	}
	st := &sseTranslateState{
		w:         w,
		resp:      resp,
		spec:      spec,
		tr:        tr,
		hold:      hold.Enabled,
		maxFrames: positiveOr(hold.MaxFrames, DefaultHoldMaxFrames),
		maxBytes:  positiveOr(hold.MaxBytes, DefaultHoldMaxBytes),
		start:     start,
		state:     state,
		bootTimer: bootTimer,
		rc:        http.NewResponseController(w),
	}
	if !hold.Enabled {
		if err := st.commit(); err != nil {
			return st.outcome(err)
		}
	}
	return st.relay(maxLine)
}

func (s *sseTranslateState) outcome(err error) (AttemptOutcome, error) {
	return AttemptOutcome{
		Result: Result{
			StatusCode: s.resp.StatusCode, HeadersWritten: s.flushedOut, Streamed: true,
			InlineErrorSeen: s.tr.InlineError(), Usage: fromIRUsage(s.tr.Usage()),
			TTFT: s.ttft, Duration: time.Since(s.start),
		},
		Committed:   s.flushedOut,
		InlineError: s.tr.InlineError(),
	}, err
}

func (s *sseTranslateState) commit() error {
	if s.flushedOut {
		return nil
	}
	if s.hold && !s.state.CompareAndSwap(holdStatePending, holdStateCommitted) {
		return ErrBootstrapTimeout
	}
	if !s.hold {
		s.state.Store(holdStateCommitted)
	}
	if s.bootTimer != nil {
		s.bootTimer.Stop()
	}
	copySanitizedResponseHeaders(s.w.Header(), s.resp.Header, true)
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("X-Accel-Buffering", "no")
	s.w.WriteHeader(s.resp.StatusCode)
	s.flushedOut = true
	if s.buf.Len() > 0 {
		if _, err := s.w.Write(s.buf.Bytes()); err != nil {
			s.buf = bytes.Buffer{}
			return err
		}
		s.buf = bytes.Buffer{}
	}
	_ = s.rc.Flush()
	return nil
}

func (s *sseTranslateState) emitFrames(frames [][]byte, substantive bool) error {
	if substantive && !s.flushedOut && len(frames) == 0 {
		// Buffered client encoders (e.g. Gemini tool calls) produce frames only at done,
		// yet substantive output has started so commit immediately and stop bootTimer.
		return s.commit()
	}
	for _, f := range frames {
		if err := s.emitOneFrame(f, substantive); err != nil {
			return err
		}
	}
	return nil
}

func (s *sseTranslateState) emitOneFrame(f []byte, substantive bool) error {
	if s.flushedOut {
		if _, err := s.w.Write(f); err != nil {
			return err
		}
		_ = s.rc.Flush()
		return nil
	}
	s.buf.Write(f)
	s.frames++
	if substantive || s.frames >= s.maxFrames || s.buf.Len() >= s.maxBytes {
		return s.commit()
	}
	return nil
}

func (s *sseTranslateState) relay(maxLine int) (AttemptOutcome, error) {
	reader := bufio.NewReaderSize(s.resp.Body, 32*1024)
	for {
		line, eof, err := readBoundedLine(reader, maxLine)
		if err != nil {
			if !s.flushedOut && s.state.Load() == holdStateTimedOut {
				return AttemptOutcome{
					Result: Result{StatusCode: s.resp.StatusCode, Streamed: true, Duration: time.Since(s.start)}, TimedOut: true,
				}, ErrBootstrapTimeout
			}
			return s.outcome(err)
		}
		if len(line) > 0 {
			if done, out, werr := s.handleLine(line); done || werr != nil {
				return out, werr
			}
		}
		if eof {
			return s.handleEOF()
		}
	}
}

func (s *sseTranslateState) handleLine(line []byte) (bool, AttemptOutcome, error) {
	// Skip SSE comments (: keepalive\n) and non-data lines cleanly.
	_, payload, _, ok := splitSSEDataLine(line)
	if !ok {
		return false, AttemptOutcome{}, nil
	}
	if !s.flushedOut && isInlineErrorJSON(payload) {
		frames, _ := s.tr.FeedData(payload)
		for _, f := range frames {
			s.buf.Write(f)
		}
		return true, AttemptOutcome{
			Result:      Result{StatusCode: s.resp.StatusCode, Streamed: true, InlineErrorSeen: true, Usage: fromIRUsage(s.tr.Usage()), Duration: time.Since(s.start)},
			Committed:   false,
			InlineError: true,
			HeldResponse: &HeldResponse{
				StatusCode: s.resp.StatusCode, Headers: s.resp.Header.Clone(),
				Body: ensureSSEEventTerminator(s.buf.Bytes()), ErrorBody: append([]byte(nil), payload...), IsSSE: true,
			},
		}, nil
	}
	frames, substantive := s.tr.FeedData(payload)
	if substantive && s.ttft == 0 {
		s.ttft = time.Since(s.start)
	}
	if werr := s.emitFrames(frames, substantive); werr != nil {
		if !s.flushedOut && werr == ErrBootstrapTimeout {
			return true, AttemptOutcome{
				Result: Result{StatusCode: s.resp.StatusCode, Streamed: true, Duration: time.Since(s.start)}, TimedOut: true,
			}, ErrBootstrapTimeout
		}
		out, err := s.outcome(werr)
		return false, out, err
	}
	return false, AttemptOutcome{}, nil
}

func (s *sseTranslateState) handleEOF() (AttemptOutcome, error) {
	if s.hold && !s.flushedOut && !s.tr.SubstantiveSeen() {
		return AttemptOutcome{
			Result:      Result{StatusCode: s.resp.StatusCode, Streamed: true, Usage: fromIRUsage(s.tr.Usage()), Duration: time.Since(s.start)},
			Committed:   false,
			EmptyStream: true,
			HeldResponse: &HeldResponse{
				StatusCode: s.resp.StatusCode, Headers: s.resp.Header.Clone(),
				Body: append([]byte(nil), s.buf.Bytes()...), IsSSE: true,
			},
		}, ErrEmptyStream
	}
	if !s.flushedOut {
		if err := s.commit(); err != nil {
			if errors.Is(err, ErrBootstrapTimeout) {
				return AttemptOutcome{
					Result:   Result{StatusCode: s.resp.StatusCode, Streamed: true, Duration: time.Since(s.start)},
					TimedOut: true,
				}, ErrBootstrapTimeout
			}
			return s.outcome(err)
		}
	}
	if !s.tr.InlineError() {
		if err := s.emitFrames(s.tr.Flush(), true); err != nil {
			return s.outcome(err)
		}
	}
	return s.outcome(nil)
}

func fromIRUsage(u ir.Usage) Usage {
	return Usage{
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens,
		ReasoningTokens:  u.ReasoningTokens,
	}
}
