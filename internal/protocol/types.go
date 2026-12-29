package protocol

import (
	"bytes"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/protocol/ir"
)

// Protocol identifies one of the 4 supported wire protocols (aliased from ir.Protocol).
type Protocol = ir.Protocol

const (
	ProtoOpenAIChat        Protocol = ir.ProtoOpenAIChat
	ProtoOpenAIResponses   Protocol = ir.ProtoOpenAIResponses
	ProtoAnthropicMessages Protocol = ir.ProtoAnthropicMessages
	ProtoGemini            Protocol = ir.ProtoGemini
)

// ThinkingMode describes normalized reasoning/thinking intent across vendors.
type ThinkingMode = ir.ThinkingMode

const (
	ThinkingUnset  ThinkingMode = ir.ThinkingUnset
	ThinkingAuto   ThinkingMode = ir.ThinkingAuto
	ThinkingNone   ThinkingMode = ir.ThinkingNone
	ThinkingLevel  ThinkingMode = ir.ThinkingLevel
	ThinkingBudget ThinkingMode = ir.ThinkingBudget
)

// ThinkingSpec carries normalized thinking effort or token budget.
type ThinkingSpec = ir.ThinkingSpec

// SessionHeaderName is the canonical explicit session affinity header stripped
// before forwarding to upstream providers.
const SessionHeaderName = "X-Tea-Session-Id"

// ModelRef represents a parsed model reference with its optional thinking suffix.
type ModelRef struct {
	Base      string
	Thinking  *ThinkingSpec
	RawSuffix string
}

// ParseModelRef splits an optional trailing "(level|budget|none|auto)" thinking
// directive from raw once, preserving the exact raw suffix text.
func ParseModelRef(raw string) ModelRef {
	trimmed := strings.TrimSpace(raw)
	base, spec := ir.ParseModelThinkingSuffix(trimmed)
	var rawSuffix string
	if spec != nil {
		rawSuffix = strings.TrimPrefix(trimmed, base)
	}
	return ModelRef{
		Base:      base,
		Thinking:  spec,
		RawSuffix: rawSuffix,
	}
}

const (
	MaxInboundBodyBytes   int64 = 64 << 20 // 64 MiB (accommodates multimodal base64)
	MaxSSELineBytes       int   = 32 << 20 // 32 MiB (accommodates large tool-echo trailing events)
	MaxInlineErrorBytes   int   = 64 << 10 // 64 KiB cap for retained inline error payloads
	DefaultHoldMaxFrames  int   = 48
	DefaultHoldMaxBytes   int   = 1 << 20 // 1 MiB
	DefaultBootstrapWait        = 20 * time.Second
)

var (
	ErrBootstrapTimeout = errors.New("upstream bootstrap timeout before first output")
	ErrEmptyStream      = errors.New("upstream closed stream without substantive output")
	ErrInvalidRequest   = errors.New("invalid client request payload")
)

// TargetSpec carries the resolved upstream destination for a single call.
// When UpstreamProtocol is empty or equals Protocol, the zero-overhead native
// passthrough fast-path is used; otherwise the center star-IR translates both
// request and response/SSE stream.
type TargetSpec struct {
	Protocol         Protocol
	UpstreamProtocol Protocol
	UpstreamURL      string
	UpstreamModel    string
	AuthHeaderName   string
	AuthHeaderValue  string
	ExtraHeaders     map[string]string
	RewriteBody      bool
	PassthroughOnly  bool
	ThinkingOverride *ThinkingSpec
	PayloadRules     PayloadRules
	GeminiStream     bool
}

// EffectiveUpstreamProtocol returns the resolved upstream protocol (defaulting to Protocol).
func (s TargetSpec) EffectiveUpstreamProtocol() Protocol {
	if s.UpstreamProtocol == "" {
		return s.Protocol
	}
	return s.UpstreamProtocol
}

// IsCrossProtocol reports whether star-IR translation is required.
func (s TargetSpec) IsCrossProtocol() bool {
	return s.EffectiveUpstreamProtocol() != s.Protocol
}

// Usage captures token accounting extracted passively from upstream payloads
// (aliased from ir.Usage so protocol and ir share a single wire type).
type Usage = ir.Usage

// Result summarizes observable metrics of a completed passthrough request.
type Result struct {
	StatusCode      int
	HeadersWritten  bool
	Streamed        bool
	InlineErrorSeen bool
	InlineErrorBody []byte
	Usage           Usage
	TTFT            time.Duration
	Duration        time.Duration
}

// CapInlineErrorBody returns a bounded copy of an inline error payload.
func CapInlineErrorBody(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	if len(raw) > MaxInlineErrorBytes {
		raw = raw[:MaxInlineErrorBytes]
	}
	return append([]byte(nil), raw...)
}

// HoldOptions configures pre-commit response buffering for transparent failover.
type HoldOptions struct {
	Enabled                 bool
	MaxFrames               int
	MaxBytes                int
	BootstrapTimeout        time.Duration
	DisableBootstrapTimeout bool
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
	if hr.StatusCode == http.StatusNoContent || hr.StatusCode == http.StatusNotModified {
		w.Header().Del("Content-Length")
		w.WriteHeader(hr.StatusCode)
		return nil
	}
	if hr.IsSSE {
		WriteSSEHeaders(w, hr.StatusCode)
	} else {
		w.Header().Set("Content-Length", strconv.Itoa(len(hr.Body)))
		w.WriteHeader(hr.StatusCode)
	}
	if len(hr.Body) == 0 {
		return nil
	}
	_, err := w.Write(hr.Body)
	return err
}

func resolveSSEFlushWait(spec TargetSpec, hold HoldOptions) time.Duration {
	if !hold.Enabled || hold.DisableBootstrapTimeout || (spec.PassthroughOnly && hold.BootstrapTimeout <= 0) {
		return 0
	}
	if hold.BootstrapTimeout > 0 {
		return hold.BootstrapTimeout
	}
	return DefaultBootstrapWait
}

// attemptCommitter serializes pre-commit holding, non-aborting bootstrap flush
// timers, and downstream ResponseWriter writes under a single mutex so late
// timers never race with ResponseWriter writes or handler return.
type attemptCommitter struct {
	mu        sync.Mutex
	w         http.ResponseWriter
	resp      *http.Response
	rc        *http.ResponseController
	buf       bytes.Buffer
	frames    int
	committed bool
	closed    bool
	bootTimer *time.Timer
	flushErr  error
}

func newAttemptCommitter(w http.ResponseWriter, resp *http.Response) *attemptCommitter {
	return &attemptCommitter{
		w: w, resp: resp, rc: http.NewResponseController(w),
	}
}

func (c *attemptCommitter) armFlushTimer(spec TargetSpec, hold HoldOptions) {
	wait := resolveSSEFlushWait(spec, hold)
	if wait <= 0 {
		return
	}
	c.mu.Lock()
	if !c.closed && !c.committed {
		c.bootTimer = time.AfterFunc(wait, c.flushOnTimeout)
	}
	c.mu.Unlock()
}

func (c *attemptCommitter) flushOnTimeout() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.committed {
		return
	}
	c.flushErr = c.commitSSELocked()
}

func (c *attemptCommitter) finish() {
	c.mu.Lock()
	c.closed = true
	if c.bootTimer != nil {
		c.bootTimer.Stop()
		c.bootTimer = nil
	}
	c.mu.Unlock()
}

func (c *attemptCommitter) isCommitted() bool {
	c.mu.Lock()
	v := c.committed
	c.mu.Unlock()
	return v
}

func (c *attemptCommitter) flushError() error {
	c.mu.Lock()
	err := c.flushErr
	c.mu.Unlock()
	return err
}

func (c *attemptCommitter) commitSSE() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flushErr != nil {
		return c.flushErr
	}
	if c.committed {
		return nil
	}
	return c.commitSSELocked()
}

func (c *attemptCommitter) commitSSELocked() error {
	if c.bootTimer != nil {
		c.bootTimer.Stop()
		c.bootTimer = nil
	}
	copySanitizedResponseHeaders(c.w.Header(), c.resp.Header, true)
	WriteSSEHeaders(c.w, c.resp.StatusCode)
	c.committed = true
	if c.buf.Len() > 0 {
		_, err := c.w.Write(c.buf.Bytes())
		// Release the up-to-1 MiB backing array immediately upon commit.
		c.buf = bytes.Buffer{}
		if err != nil {
			return err
		}
	}
	if c.rc != nil {
		_ = c.rc.Flush()
	}
	return nil
}

func (c *attemptCommitter) emitFrame(f []byte, substantive bool, maxFrames, maxBytes int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flushErr != nil {
		return c.flushErr
	}
	if c.committed {
		return c.writeStreamLocked(f)
	}
	c.buf.Write(f)
	if len(bytes.TrimSpace(f)) > 0 {
		c.frames++
	}
	if substantive || c.frames >= maxFrames || c.buf.Len() >= maxBytes {
		return c.commitSSELocked()
	}
	return nil
}

func (c *attemptCommitter) writeStreamLocked(p []byte) error {
	if _, err := c.w.Write(p); err != nil {
		return err
	}
	if c.rc != nil {
		_ = c.rc.Flush()
	}
	return nil
}

// snapshotUncommitted atomically checks whether headers are still uncommitted.
// If uncommitted, closes the committer (stopping any pending flush timer) and
// returns a copy of the held bytes plus extraFrames for failover inspection.
func (c *attemptCommitter) snapshotUncommitted(extraFrames [][]byte) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.committed {
		return nil, true
	}
	c.closed = true
	if c.bootTimer != nil {
		c.bootTimer.Stop()
		c.bootTimer = nil
	}
	for _, f := range extraFrames {
		c.buf.Write(f)
	}
	raw := append([]byte(nil), c.buf.Bytes()...)
	c.buf = bytes.Buffer{}
	return raw, false
}

func (c *attemptCommitter) commitBuffered(body []byte, contentType string, dropContentLength bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.committed {
		return nil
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
