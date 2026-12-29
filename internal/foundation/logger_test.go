package foundation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/futuretea/tea-ai/internal/foundation"
)

type secretValuer struct {
	secret string
}

func (v secretValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.String("nested", "Bearer "+v.secret))
}

type cyclicValuer struct{}

func (c cyclicValuer) LogValue() slog.Value {
	return slog.AnyValue(c)
}

type panickingValuer struct{}

func (panickingValuer) LogValue() slog.Value {
	panic("valuer boom")
}

type typedNilErr struct{ msg string }

func (e *typedNilErr) Error() string { return e.msg }

type panickingStringer struct{}

func (panickingStringer) String() string { panic("stringer boom") }

type secretStruct struct {
	Token string `json:"token"`
	URL   string `json:"url,omitempty"`
}

func TestParseLogLevel(t *testing.T) {
	cases := []struct {
		in      string
		want    slog.Level
		wantErr bool
	}{
		{"", slog.LevelInfo, false},
		{"INFO", slog.LevelInfo, false},
		{"debug", slog.LevelDebug, false},
		{"warn", slog.LevelWarn, false},
		{"warning", slog.LevelWarn, false},
		{"error", slog.LevelError, false},
		{"trace", slog.LevelInfo, true},
	}
	for _, tc := range cases {
		got, err := foundation.ParseLogLevel(tc.in)
		if (err != nil) != tc.wantErr {
			t.Fatalf("ParseLogLevel(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if !tc.wantErr && got != tc.want {
			t.Fatalf("ParseLogLevel(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestRedactedLoggerMasksAllKindsAndLogValuer(t *testing.T) {
	const rawSecret = "sk-super-secret-value-99999"
	redactFn := func(s string) string {
		return strings.ReplaceAll(s, rawSecret, "[REDACTED]")
	}
	var buf bytes.Buffer
	logger, lv := foundation.NewRedactedLogger(&buf, slog.LevelInfo, redactFn)

	// Pre-bound WithAttrs and WithGroup must also be redacted.
	scoped := logger.With("bound", "key="+rawSecret).WithGroup("ctx")
	scoped.Debug("debug-skipped-before-level-change")
	lv.Set(slog.LevelDebug)

	scoped.Error(
		"failed with "+rawSecret,
		slog.Any("err", errors.New("upstream rejected "+rawSecret)),
		slog.Any("valuer", secretValuer{secret: rawSecret}),
		slog.Any("cycle", cyclicValuer{}),
		slog.Any("payload", secretStruct{Token: rawSecret}),
		slog.Any("raw_bytes", []byte("raw="+rawSecret)),
		slog.Int("status", 502),
	)

	out := buf.String()
	if strings.Contains(out, "debug-skipped-before-level-change") {
		t.Fatalf("debug message emitted before LevelVar update: %s", out)
	}
	if strings.Contains(out, rawSecret) {
		t.Fatalf("redacted logger leaked secret: %s", out)
	}
	if !strings.Contains(out, "[REDACTED]") {
		t.Fatalf("expected [REDACTED] markers in output: %s", out)
	}
	var decoded map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(buf.Bytes()), &decoded); err != nil {
		t.Fatalf("log output is not valid JSON: %v (%s)", err, out)
	}
}

func TestRedactedLoggerNoHTMLEscapeBypassAndRecoversAnyPanics(t *testing.T) {
	const specialSecret = "sec&part<1>secret"
	const querySecret = "query-secret-abc123"
	redactFn := func(s string) string {
		s = strings.ReplaceAll(s, specialSecret, "[REDACTED]")
		return strings.ReplaceAll(s, "&key="+querySecret, "&key=[REDACTED]")
	}
	var buf bytes.Buffer
	logger, _ := foundation.NewRedactedLogger(&buf, slog.LevelInfo, redactFn)

	var nilErr *typedNilErr
	logger.Error("edge-any",
		slog.Any("struct_special", secretStruct{
			Token: specialSecret,
			URL:   "https://example.invalid/v1?a=1&key=" + querySecret,
		}),
		slog.Any("panic_valuer", panickingValuer{}),
		slog.Any("typed_nil_err", error(nilErr)),
		slog.Any("panic_stringer", panickingStringer{}),
	)

	out := buf.String()
	for _, raw := range []string{specialSecret, querySecret, `\u0026`, `\u003c`, `\u003e`} {
		if strings.Contains(out, raw) {
			t.Fatalf("logger leaked or HTML-escaped %q: %s", raw, out)
		}
	}
	for _, marker := range []string{"[REDACTED]", "[REDACTED:valuer-panic]", "[REDACTED:any-panic]"} {
		if !strings.Contains(out, marker) {
			t.Fatalf("expected marker %q in output: %s", marker, out)
		}
	}
}

func TestRequestIDContextAndUniqueness(t *testing.T) {
	id1 := foundation.NewRequestID()
	id2 := foundation.NewRequestID()
	if !strings.HasPrefix(id1, "req_") || len(id1) < 12 {
		t.Fatalf("unexpected RequestID format: %q", id1)
	}
	if id1 == id2 {
		t.Fatalf("NewRequestID produced duplicate IDs: %q", id1)
	}
	ctx := foundation.WithRequestID(context.Background(), id1)
	if got := foundation.RequestIDFromContext(ctx); got != id1 {
		t.Fatalf("RequestIDFromContext = %q, want %q", got, id1)
	}
	if got := foundation.RequestIDFromContext(context.Background()); got != "" {
		t.Fatalf("empty context RequestID = %q, want empty", got)
	}
}
