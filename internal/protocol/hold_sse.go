package protocol

import (
	"bufio"
	"bytes"
	"net/http"
	"sync/atomic"
	"time"
)

type sseHoldState struct {
	w          http.ResponseWriter
	resp       *http.Response
	proto      Protocol
	sniffer    *UsageSniffer
	start      time.Time
	maxFrames  int
	maxBytes   int
	buf        bytes.Buffer
	frames     int
	ttft       time.Duration
	state      *atomic.Int32
	bootTimer  *time.Timer
	rc         *http.ResponseController
	flushedOut bool
	inlineErr  bool
}

func (s *sseHoldState) outcome(err error) (AttemptOutcome, error) {
	return AttemptOutcome{
		Result: Result{
			StatusCode: s.resp.StatusCode, HeadersWritten: s.flushedOut, Streamed: true,
			InlineErrorSeen: s.inlineErr, Usage: s.sniffer.Usage(), TTFT: s.ttft, Duration: time.Since(s.start),
		},
		Committed:   s.flushedOut,
		InlineError: s.inlineErr,
	}, err
}

func (s *sseHoldState) commit() error {
	if s.flushedOut {
		return nil
	}
	if !s.state.CompareAndSwap(holdStatePending, holdStateCommitted) {
		return ErrBootstrapTimeout
	}
	if s.bootTimer != nil {
		s.bootTimer.Stop()
	}
	copySanitizedResponseHeaders(s.w.Header(), s.resp.Header, true)
	WriteSSEHeaders(s.w, s.resp.StatusCode)
	s.flushedOut = true
	if s.buf.Len() > 0 {
		if _, err := s.w.Write(s.buf.Bytes()); err != nil {
			s.buf = bytes.Buffer{}
			return err
		}
		// Release the up-to-1 MiB backing array immediately upon commit.
		s.buf = bytes.Buffer{}
	}
	_ = s.rc.Flush()
	return nil
}

func (s *sseHoldState) writeOrBuffer(outLine []byte, substantive bool) error {
	if s.flushedOut {
		if _, err := s.w.Write(outLine); err != nil {
			return err
		}
		_ = s.rc.Flush()
		return nil
	}
	s.buf.Write(outLine)
	if len(bytes.TrimSpace(outLine)) > 0 {
		s.frames++
	}
	if substantive || s.frames >= s.maxFrames || s.buf.Len() >= s.maxBytes {
		return s.commit()
	}
	return nil
}

func (s *sseHoldState) relay(maxLine int) (AttemptOutcome, error) {
	reader := bufio.NewReaderSize(s.resp.Body, 32*1024)
	for {
		line, eof, err := readBoundedLine(reader, maxLine)
		if err != nil {
			if !s.flushedOut && s.state.Load() == holdStateTimedOut {
				return AttemptOutcome{
					Result:   Result{StatusCode: s.resp.StatusCode, Streamed: true, Duration: time.Since(s.start)},
					TimedOut: true,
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

func (s *sseHoldState) handleLine(line []byte) (bool, AttemptOutcome, error) {
	outLine, payload, hasData := processSSELineDetail(s.proto, line, s.sniffer)
	if hasData && isInlineErrorJSON(payload) {
		s.inlineErr = true
		if !s.flushedOut {
			s.buf.Write(outLine)
			rawBuf := ensureSSEEventTerminator(s.buf.Bytes())
			return true, AttemptOutcome{
				Result:      Result{StatusCode: s.resp.StatusCode, Streamed: true, InlineErrorSeen: true, Usage: s.sniffer.Usage(), Duration: time.Since(s.start)},
				Committed:   false,
				InlineError: true,
				HeldResponse: &HeldResponse{
					StatusCode: s.resp.StatusCode,
					Headers:    s.resp.Header.Clone(),
					Body:       rawBuf,
					ErrorBody:  append([]byte(nil), payload...),
					IsSSE:      true,
				},
			}, nil
		}
	}
	substantive := hasData && isSubstantiveSSEPayload(s.proto, payload)
	if substantive && s.ttft == 0 {
		s.ttft = time.Since(s.start)
	}
	if werr := s.writeOrBuffer(outLine, substantive); werr != nil {
		if !s.flushedOut && werr == ErrBootstrapTimeout {
			return true, AttemptOutcome{
				Result:   Result{StatusCode: s.resp.StatusCode, Streamed: true, Duration: time.Since(s.start)},
				TimedOut: true,
			}, ErrBootstrapTimeout
		}
		out, err := s.outcome(werr)
		return false, out, err
	}
	return false, AttemptOutcome{}, nil
}

func ensureSSEEventTerminator(raw []byte) []byte {
	out := append([]byte(nil), raw...)
	if bytes.HasSuffix(out, []byte("\n\n")) || bytes.HasSuffix(out, []byte("\r\n\r\n")) {
		return out
	}
	if bytes.HasSuffix(out, []byte("\n")) {
		return append(out, '\n')
	}
	return append(out, '\n', '\n')
}

func (s *sseHoldState) handleEOF() (AttemptOutcome, error) {
	if !s.flushedOut {
		return AttemptOutcome{
			Result:      Result{StatusCode: s.resp.StatusCode, Streamed: true, Usage: s.sniffer.Usage(), Duration: time.Since(s.start)},
			Committed:   false,
			EmptyStream: true,
			HeldResponse: &HeldResponse{
				StatusCode: s.resp.StatusCode,
				Headers:    s.resp.Header.Clone(),
				Body:       append([]byte(nil), s.buf.Bytes()...),
				IsSSE:      true,
			},
		}, ErrEmptyStream
	}
	return s.outcome(nil)
}

func processSSELineDetail(proto Protocol, line []byte, sniffer *UsageSniffer) ([]byte, []byte, bool) {
	prefix, payload, ending, ok := splitSSEDataLine(line)
	if !ok {
		return line, nil, false
	}
	if bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		return line, nil, false
	}
	patched, changed := PatchRelayJSON(proto, payload)
	sniffer.ObserveJSON(patched)
	if !changed {
		return line, payload, true
	}
	out := make([]byte, 0, len(prefix)+len(patched)+len(ending))
	out = append(out, prefix...)
	out = append(out, patched...)
	out = append(out, ending...)
	return out, patched, true
}
