package foundation

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
)

const maxLogValuerDepth = 8

type requestIDCtxKey struct{}

var fallbackReqSeq atomic.Uint64

// ParseLogLevel validates a declarative config log_level string (empty defaults to info).
func ParseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, NewError(
			ExitUsage,
			CategoryConfig,
			fmt.Sprintf("unsupported server.log_level %q (expected debug, info, warn, or error)", raw),
		)
	}
}

// NewRequestID generates a server-side request correlation identifier (req_<16hex>).
func NewRequestID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "req_" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("req_%016x", fallbackReqSeq.Add(1))
}

// WithRequestID returns a derived context carrying the request correlation ID.
func WithRequestID(ctx context.Context, id string) context.Context {
	if strings.TrimSpace(id) == "" {
		return ctx
	}
	return context.WithValue(ctx, requestIDCtxKey{}, id)
}

// RequestIDFromContext extracts the request correlation ID stored in ctx, if any.
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	id, _ := ctx.Value(requestIDCtxKey{}).(string)
	return id
}

// NewRedactedLogger constructs a JSON slog.Logger whose messages, pre-bound
// attributes, groups, LogValuers, and arbitrary KindAny values are all passed
// through redactFn before reaching w.
func NewRedactedLogger(w io.Writer, level slog.Level, redactFn func(string) string) (*slog.Logger, *slog.LevelVar) {
	if w == nil {
		w = io.Discard
	}
	lv := &slog.LevelVar{}
	lv.Set(level)
	base := slog.NewJSONHandler(w, &slog.HandlerOptions{Level: lv})
	return slog.New(&redactedHandler{inner: base, redactFn: redactFn}), lv
}

type redactedHandler struct {
	inner    slog.Handler
	redactFn func(string) string
}

func (h *redactedHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *redactedHandler) Handle(ctx context.Context, rec slog.Record) error {
	clean := slog.NewRecord(rec.Time, rec.Level, applyRedact(h.redactFn, rec.Message), rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		clean.AddAttrs(sanitizeAttr(a, h.redactFn, 0))
		return true
	})
	return h.inner.Handle(ctx, clean)
}

func (h *redactedHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = sanitizeAttr(a, h.redactFn, 0)
	}
	return &redactedHandler{inner: h.inner.WithAttrs(clean), redactFn: h.redactFn}
}

func (h *redactedHandler) WithGroup(name string) slog.Handler {
	return &redactedHandler{inner: h.inner.WithGroup(name), redactFn: h.redactFn}
}

func applyRedact(redactFn func(string) string, s string) string {
	if redactFn == nil || s == "" {
		return s
	}
	return redactFn(s)
}

func sanitizeAttr(a slog.Attr, redactFn func(string) string, depth int) slog.Attr {
	if a.Equal(slog.Attr{}) {
		return a
	}
	return slog.Attr{Key: a.Key, Value: sanitizeValue(a.Value, redactFn, depth)}
}

func sanitizeValue(v slog.Value, redactFn func(string) string, depth int) slog.Value {
	if v.Kind() == slog.KindLogValuer {
		return sanitizeLogValuer(v, redactFn, depth)
	}
	switch v.Kind() {
	case slog.KindString:
		return slog.StringValue(applyRedact(redactFn, v.String()))
	case slog.KindGroup:
		attrs := v.Group()
		clean := make([]slog.Attr, len(attrs))
		for i, a := range attrs {
			clean[i] = sanitizeAttr(a, redactFn, depth+1)
		}
		return slog.GroupValue(clean...)
	case slog.KindAny:
		return slog.StringValue(applyRedact(redactFn, stringifyAny(v.Any())))
	default:
		return v
	}
}

func sanitizeLogValuer(v slog.Value, redactFn func(string) string, depth int) (out slog.Value) {
	if depth >= maxLogValuerDepth {
		return slog.StringValue("[REDACTED:max-depth]")
	}
	defer func() {
		if recover() != nil {
			out = slog.StringValue("[REDACTED:valuer-panic]")
		}
	}()
	resolved := v.LogValuer().LogValue()
	return sanitizeValue(resolved, redactFn, depth+1)
}

func stringifyAny(val any) (out string) {
	if val == nil {
		return ""
	}
	defer func() {
		if recover() != nil {
			out = "[REDACTED:any-panic]"
		}
	}()
	switch t := val.(type) {
	case error:
		return t.Error()
	case []byte:
		return string(t)
	case fmt.Stringer:
		return t.String()
	default:
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(val); err == nil {
			return strings.TrimRight(buf.String(), "\n")
		}
		return fmt.Sprintf("%+v", val)
	}
}
