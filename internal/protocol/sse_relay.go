package protocol

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/futuretea/tea-ai/internal/protocol/ir"
)

type sseLineResult struct {
	frames      [][]byte
	rawPayload  []byte
	substantive bool
	inlineError bool
}

// sseLineAdapter isolates same-protocol passthrough line handling from star-IR
// stream translation so one sseRelay drives both with identical commit/hold semantics.
type sseLineAdapter interface {
	processLine(line []byte) sseLineResult
	flush() [][]byte
	usage() Usage
	inlineError() bool
}

func relaySSEAttempt(
	committer *attemptCommitter,
	resp *http.Response,
	spec TargetSpec,
	start time.Time,
	maxLine int,
	hold HoldOptions,
) (AttemptOutcome, error) {
	defer committer.finish()
	adapter, err := newSSELineAdapter(spec)
	if err != nil {
		return AttemptOutcome{Result: Result{StatusCode: resp.StatusCode, Duration: time.Since(start)}}, err
	}
	relay := &sseRelay{
		committer: committer,
		resp:      resp,
		adapter:   adapter,
		maxFrames: positiveOr(hold.MaxFrames, DefaultHoldMaxFrames),
		maxBytes:  positiveOr(hold.MaxBytes, DefaultHoldMaxBytes),
		start:     start,
	}
	if !hold.Enabled {
		if err := committer.commitSSE(); err != nil {
			return relay.outcome(err)
		}
	} else {
		committer.armFlushTimer(spec, hold)
	}
	return relay.run(maxLine)
}

func newSSELineAdapter(spec TargetSpec) (sseLineAdapter, error) {
	if spec.IsCrossProtocol() {
		tr, err := ir.NewStreamTranslator(spec.EffectiveUpstreamProtocol(), spec.Protocol, spec.UpstreamModel)
		if err != nil {
			return nil, err
		}
		return &translatedSSEAdapter{tr: tr}, nil
	}
	return &nativeSSEAdapter{proto: spec.Protocol, sniffer: NewUsageSniffer(spec.Protocol)}, nil
}

type sseRelay struct {
	committer     *attemptCommitter
	resp          *http.Response
	adapter       sseLineAdapter
	maxFrames     int
	maxBytes      int
	start         time.Time
	ttft          time.Duration
	inlineErrBody []byte
}

func (r *sseRelay) outcome(err error) (AttemptOutcome, error) {
	inlineErr := r.adapter.inlineError()
	committed := r.committer.isCommitted()
	return AttemptOutcome{
		Result: Result{
			StatusCode: r.resp.StatusCode, HeadersWritten: committed, Streamed: true,
			InlineErrorSeen: inlineErr, InlineErrorBody: r.inlineErrBody,
			Usage: r.adapter.usage(), TTFT: r.ttft, Duration: time.Since(r.start),
		},
		Committed: committed, InlineError: inlineErr,
	}, err
}

func (r *sseRelay) run(maxLine int) (AttemptOutcome, error) {
	reader := bufio.NewReaderSize(r.resp.Body, 32*1024)
	for {
		line, eof, err := readBoundedLine(reader, maxLine)
		if err != nil {
			return r.outcome(err)
		}
		if len(line) > 0 {
			if done, out, werr := r.handleLine(line); done || werr != nil {
				return out, werr
			}
		}
		if eof {
			return r.handleEOF()
		}
	}
}

func (r *sseRelay) handleLine(line []byte) (bool, AttemptOutcome, error) {
	step := r.adapter.processLine(line)
	if step.inlineError {
		if raw, committed := r.committer.snapshotUncommitted(step.frames); !committed {
			return true, r.holdPreCommitError(step, raw), nil
		}
		if len(r.inlineErrBody) == 0 && len(step.rawPayload) > 0 {
			r.inlineErrBody = CapInlineErrorBody(step.rawPayload)
		}
	}
	if step.substantive && r.ttft == 0 {
		r.ttft = time.Since(r.start)
	}
	if werr := r.emitFrames(step.frames, step.substantive); werr != nil {
		out, err := r.outcome(werr)
		return true, out, err
	}
	return false, AttemptOutcome{}, nil
}

func (r *sseRelay) holdPreCommitError(step sseLineResult, raw []byte) AttemptOutcome {
	return AttemptOutcome{
		Result: Result{
			StatusCode:      r.resp.StatusCode,
			Streamed:        true,
			InlineErrorSeen: true,
			Usage:           r.adapter.usage(),
			Duration:        time.Since(r.start),
		},
		Committed:   false,
		InlineError: true,
		HeldResponse: &HeldResponse{
			StatusCode: r.resp.StatusCode,
			Headers:    r.resp.Header.Clone(),
			Body:       ensureSSEEventTerminator(raw),
			ErrorBody:  append([]byte(nil), step.rawPayload...),
			IsSSE:      true,
		},
	}
}

func (r *sseRelay) emitFrames(frames [][]byte, substantive bool) error {
	if substantive && len(frames) == 0 {
		// Buffered client encoders (e.g. Gemini tool calls) produce frames only at done,
		// yet substantive output has started so commit immediately and stop bootTimer.
		return r.committer.commitSSE()
	}
	for _, f := range frames {
		if err := r.committer.emitFrame(f, substantive, r.maxFrames, r.maxBytes); err != nil {
			return err
		}
	}
	return nil
}

func (r *sseRelay) handleEOF() (AttemptOutcome, error) {
	if raw, committed := r.committer.snapshotUncommitted(nil); !committed {
		return AttemptOutcome{
			Result: Result{
				StatusCode: r.resp.StatusCode,
				Streamed:   true,
				Usage:      r.adapter.usage(),
				Duration:   time.Since(r.start),
			},
			Committed:   false,
			EmptyStream: true,
			HeldResponse: &HeldResponse{
				StatusCode: r.resp.StatusCode,
				Headers:    r.resp.Header.Clone(),
				Body:       raw,
				IsSSE:      true,
			},
		}, ErrEmptyStream
	}
	if err := r.committer.flushError(); err != nil {
		return r.outcome(err)
	}
	if err := r.emitFrames(r.adapter.flush(), true); err != nil {
		return r.outcome(err)
	}
	return r.outcome(nil)
}

type nativeSSEAdapter struct {
	proto     Protocol
	sniffer   *UsageSniffer
	inlineErr bool
}

func (a *nativeSSEAdapter) processLine(line []byte) sseLineResult {
	prefix, payload, ending, ok := splitSSEDataLine(line)
	if !ok || bytes.Equal(bytes.TrimSpace(payload), []byte("[DONE]")) {
		return sseLineResult{frames: [][]byte{line}}
	}
	patched, changed := PatchRelayJSON(a.proto, payload)
	a.sniffer.ObserveJSON(patched)

	outLine := line
	dataPayload := payload
	if changed {
		outLine = make([]byte, 0, len(prefix)+len(patched)+len(ending))
		outLine = append(outLine, prefix...)
		outLine = append(outLine, patched...)
		outLine = append(outLine, ending...)
		dataPayload = patched
	}
	if ir.IsInlineErrorJSON(dataPayload) {
		a.inlineErr = true
		return sseLineResult{frames: [][]byte{outLine}, rawPayload: dataPayload, inlineError: true}
	}
	return sseLineResult{
		frames:      [][]byte{outLine},
		rawPayload:  dataPayload,
		substantive: isSubstantiveSSEPayload(a.proto, dataPayload),
	}
}

func (a *nativeSSEAdapter) flush() [][]byte   { return nil }
func (a *nativeSSEAdapter) usage() Usage      { return a.sniffer.Usage() }
func (a *nativeSSEAdapter) inlineError() bool { return a.inlineErr }

type translatedSSEAdapter struct {
	tr *ir.StreamTranslator
}

func (a *translatedSSEAdapter) processLine(line []byte) sseLineResult {
	// Skip SSE comments (: keepalive\n) and non-data lines cleanly.
	_, payload, _, ok := splitSSEDataLine(line)
	if !ok {
		return sseLineResult{}
	}
	res := a.tr.Feed(payload)
	return sseLineResult{
		frames:      res.Frames,
		rawPayload:  payload,
		substantive: res.Substantive,
		inlineError: res.InlineError,
	}
}

func (a *translatedSSEAdapter) flush() [][]byte   { return a.tr.Flush() }
func (a *translatedSSEAdapter) usage() Usage      { return a.tr.Usage() }
func (a *translatedSSEAdapter) inlineError() bool { return a.tr.InlineError() }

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

func isSubstantiveSSEPayload(proto Protocol, payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' {
		return false
	}
	var obj map[string]any
	if json.Unmarshal(trimmed, &obj) != nil {
		return false
	}
	switch proto {
	case ProtoAnthropicMessages:
		return isSubstantiveAnthropicEvent(obj)
	case ProtoOpenAIResponses:
		return isSubstantiveResponsesEvent(obj)
	case ProtoGemini:
		return isSubstantiveGeminiEvent(obj)
	default:
		return isSubstantiveChatEvent(obj)
	}
}

func isSubstantiveChatEvent(obj map[string]any) bool {
	choices, ok := obj["choices"].([]any)
	if !ok || len(choices) == 0 {
		return false
	}
	c0, ok := choices[0].(map[string]any)
	if !ok {
		return false
	}
	if fr, _ := c0["finish_reason"].(string); fr != "" {
		return true
	}
	delta, ok := c0["delta"].(map[string]any)
	if !ok {
		return false
	}
	if hasDeltaText(delta) {
		return true
	}
	tc, ok := delta["tool_calls"].([]any)
	return ok && len(tc) > 0
}

func hasDeltaText(delta map[string]any) bool {
	for _, key := range []string{"content", "reasoning_content", "reasoning"} {
		if s, _ := delta[key].(string); s != "" {
			return true
		}
	}
	return false
}

func isSubstantiveAnthropicEvent(obj map[string]any) bool {
	t, _ := obj["type"].(string)
	return t == "content_block_start" || t == "content_block_delta" || t == "message_delta"
}

func isSubstantiveResponsesEvent(obj map[string]any) bool {
	t, _ := obj["type"].(string)
	switch t {
	case "response.output_text.delta", "response.reasoning_summary_text.delta",
		"response.function_call_arguments.delta", "response.output_item.added",
		"response.completed":
		return true
	default:
		return false
	}
}

func isSubstantiveGeminiEvent(obj map[string]any) bool {
	cands, ok := obj["candidates"].([]any)
	if !ok || len(cands) == 0 {
		return false
	}
	c0, ok := cands[0].(map[string]any)
	if !ok {
		return false
	}
	if fr, _ := c0["finishReason"].(string); fr != "" {
		return true
	}
	content, ok := c0["content"].(map[string]any)
	if !ok {
		return false
	}
	parts, ok := content["parts"].([]any)
	return ok && len(parts) > 0
}

func splitSSEDataLine(line []byte) (prefix, payload, ending []byte, ok bool) {
	body := line
	switch {
	case bytes.HasSuffix(body, []byte("\r\n")):
		ending, body = []byte("\r\n"), body[:len(body)-2]
	case bytes.HasSuffix(body, []byte("\n")):
		ending, body = []byte("\n"), body[:len(body)-1]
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
