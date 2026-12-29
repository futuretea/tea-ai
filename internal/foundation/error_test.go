package foundation_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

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

func TestOutboundHTTPClientRefusesRedirectsAndFailsClosedOnBadProxy(t *testing.T) {
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/never", http.StatusFound)
	}))
	defer redir.Close()

	c := foundation.DefaultOutboundHTTPClient(2 * time.Second)
	resp, err := c.Get(redir.URL)
	if err != nil {
		t.Fatalf("DefaultOutboundHTTPClient GET failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("DefaultOutboundHTTPClient followed redirect: status=%d, want 302", resp.StatusCode)
	}

	for _, bad := range []string{"ftp://proxy.invalid:21", "http://user:pass@proxy.invalid:8080", "http://", "http://:8080", "http://[]:8080"} {
		if _, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{ProxyURL: bad}); err == nil {
			t.Fatalf("NewOutboundHTTPClient accepted invalid proxy_url %q", bad)
		}
	}
	if _, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{ProxyURL: "direct"}); err != nil {
		t.Fatalf("NewOutboundHTTPClient(direct) failed: %v", err)
	}

	// Repeated DefaultOutboundHTTPClient calls must reuse shared default transport (Transport == nil)
	// rather than allocating per-call idle transport pools.
	c1 := foundation.DefaultOutboundHTTPClient(time.Second)
	c2 := foundation.DefaultOutboundHTTPClient(2 * time.Second)
	if c1.Transport != nil || c2.Transport != nil {
		t.Fatalf("DefaultOutboundHTTPClient allocated per-call Transport: c1=%T c2=%T", c1.Transport, c2.Transport)
	}

	// Custom non-*http.Transport BaseTransport with proxy/limit override must fail closed
	// instead of silently falling back to http.DefaultTransport.
	customRT := roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("custom rt")
	})
	if _, err := foundation.NewOutboundHTTPClient(foundation.HTTPClientOptions{
		BaseTransport: customRT,
		ProxyURL:      "direct",
	}); err == nil {
		t.Fatalf("non-*http.Transport BaseTransport with ProxyURL silently fell back instead of failing closed")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
