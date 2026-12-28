package foundation_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/futuretea/tea-ai/internal/foundation"
)

func TestExitCodeMapsAppErrorAndFallback(t *testing.T) {
	if got := foundation.ExitCode(nil); got != foundation.ExitOK {
		t.Fatalf("nil error exit code = %d, want %d", got, foundation.ExitOK)
	}
	err := foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "vault locked").
		WithHint("unlock keychain").
		WithCause(errors.New("raw cause"))
	if got := foundation.ExitCode(err); got != foundation.ExitSecurity {
		t.Fatalf("AppError exit code = %d, want %d", got, foundation.ExitSecurity)
	}
	if !strings.Contains(err.Error(), "vault locked") {
		t.Fatalf("AppError.Error() = %q, want message included", err.Error())
	}
	if got := foundation.ExitCode(errors.New("plain")); got != foundation.ExitUsage {
		t.Fatalf("plain error exit code = %d, want %d", got, foundation.ExitUsage)
	}
}

func TestWriteErrorJSONAppliesRedactionAndStructuredEnvelope(t *testing.T) {
	var buf bytes.Buffer
	err := foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, "bad key sk-secret-123456").
		WithHint("remove sk-secret-123456 from config").
		WithRetryable(false)
	redactFn := func(s string) string {
		return strings.ReplaceAll(s, "sk-secret-123456", "[REDACTED]")
	}
	if writeErr := foundation.WriteError(&buf, err, true, redactFn); writeErr != nil {
		t.Fatalf("WriteError failed: %v", writeErr)
	}
	if strings.Contains(buf.String(), "sk-secret-123456") {
		t.Fatalf("WriteError leaked secret: %s", buf.String())
	}
	var env struct {
		Error struct {
			Code      int    `json:"code"`
			Category  string `json:"category"`
			Message   string `json:"message"`
			Hint      string `json:"hint"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	if decErr := json.Unmarshal(buf.Bytes(), &env); decErr != nil {
		t.Fatalf("invalid json error output %q: %v", buf.String(), decErr)
	}
	if env.Error.Code != foundation.ExitSecurity || env.Error.Category != string(foundation.CategorySecurity) {
		t.Fatalf("unexpected envelope: %+v", env.Error)
	}
	if !strings.Contains(env.Error.Message, "[REDACTED]") || !strings.Contains(env.Error.Hint, "[REDACTED]") {
		t.Fatalf("expected redacted message & hint, got %+v", env.Error)
	}
}

func TestWriteJSONEmitsSingleCleanDocument(t *testing.T) {
	var buf bytes.Buffer
	if err := foundation.WriteJSON(&buf, map[string]any{"ok": true, "count": 2}); err != nil {
		t.Fatalf("WriteJSON failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("WriteJSON output is not valid JSON (%q): %v", buf.String(), err)
	}
	if decoded["ok"] != true {
		t.Fatalf("decoded = %+v", decoded)
	}
}
