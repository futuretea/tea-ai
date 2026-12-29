package foundation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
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

func TestOutboundClientPoolPreservesBaseTransportAndCaches(t *testing.T) {
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer proxySrv.Close()

	var dialCalls atomic.Int32
	baseDialer := &net.Dialer{Timeout: 5 * time.Second}
	customTr := http.DefaultTransport.(*http.Transport).Clone()
	customTr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCalls.Add(1)
		return baseDialer.DialContext(ctx, network, addr)
	}

	base := &http.Client{Transport: customTr}
	pool := foundation.NewOutboundClientPool(base, func(proxyKey string) foundation.HTTPClientOptions {
		return foundation.HTTPClientOptions{
			MaxIdleConnsPerHost: 32,
			ProxyURL:            proxyKey,
		}
	})
	defer pool.CloseIdleConnections()

	cBase, err := pool.ClientFor("")
	if err != nil || cBase != base {
		t.Fatalf("ClientFor(\"\") = (%p, %v), want base %p", cBase, err, base)
	}
	c1, err := pool.ClientFor(proxySrv.URL)
	if err != nil {
		t.Fatalf("ClientFor(proxy) failed: %v", err)
	}
	c2, err := pool.ClientFor("  " + proxySrv.URL + "  ")
	if err != nil || c1 != c2 {
		t.Fatalf("expected cached proxy client reuse: c1=%p c2=%p err=%v", c1, c2, err)
	}
	resp, err := c1.Get("http://upstream.invalid/v1/models")
	if err != nil {
		t.Fatalf("proxied GET failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || dialCalls.Load() == 0 {
		t.Fatalf("proxied GET status=%d dialCalls=%d, want 200 and >0", resp.StatusCode, dialCalls.Load())
	}

	// ClientForScope isolates distinct accounts onto separate *http.Transport instances even on empty proxy.
	k1, err := pool.ClientForScope("", "anthropic/k1")
	if err != nil {
		t.Fatalf("ClientForScope(k1) failed: %v", err)
	}
	k2, err := pool.ClientForScope("", "anthropic/k2")
	if err != nil {
		t.Fatalf("ClientForScope(k2) failed: %v", err)
	}
	k1Again, err := pool.ClientForScope("", "anthropic/k1")
	if err != nil {
		t.Fatalf("ClientForScope(k1 again) failed: %v", err)
	}
	if k1 != k1Again {
		t.Fatalf("expected same scoped client reuse: %p != %p", k1, k1Again)
	}
	if k1 == k2 || k1.Transport == k2.Transport {
		t.Fatalf("distinct account scopes shared HTTP client/transport: k1=%p/%p k2=%p/%p", k1, k1.Transport, k2, k2.Transport)
	}

	// Reset drops cached scoped clients so key rotations start fresh TLS pools.
	pool.Reset()
	k1AfterReset, err := pool.ClientForScope("", "anthropic/k1")
	if err != nil {
		t.Fatalf("ClientForScope after Reset failed: %v", err)
	}
	if k1AfterReset == k1 || k1AfterReset.Transport == k1.Transport {
		t.Fatalf("Reset did not rotate scoped transport")
	}

	// Custom non-*http.Transport RoundTripper falls back cleanly to base when proxyURL is empty.
	customRT := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	rtBase := &http.Client{Transport: customRT}
	rtPool := foundation.NewOutboundClientPool(rtBase, nil)
	gotRT, err := rtPool.ClientForScope("", "prov/k1")
	if err != nil || gotRT != rtBase {
		t.Fatalf("non-*http.Transport fallback = (%p, %v), want %p", gotRT, err, rtBase)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIsLoopbackHostAndAddr(t *testing.T) {
	for _, host := range []string{"localhost", "LOCALHOST", "127.0.0.1", "127.0.0.2", "::1", "[::1]", "::1%lo0", "::ffff:127.0.0.1", "::ffff:127.0.0.2"} {
		if !foundation.IsLoopbackHost(host) {
			t.Fatalf("IsLoopbackHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"", "0.0.0.0", "::", "192.168.1.1", "::ffff:192.0.2.1", "example.com"} {
		if foundation.IsLoopbackHost(host) {
			t.Fatalf("IsLoopbackHost(%q) = true, want false", host)
		}
	}
	for _, addr := range []string{"127.0.0.1:3435", "localhost:3435", "[::1]:3435", "[::ffff:127.0.0.1]:3435"} {
		if !foundation.IsLoopbackAddr(addr) {
			t.Fatalf("IsLoopbackAddr(%q) = false, want true", addr)
		}
	}
	for _, addr := range []string{"127.0.0.1", "0.0.0.0:3435", "[::]:3435", "192.168.1.10:3435", "bad"} {
		if foundation.IsLoopbackAddr(addr) {
			t.Fatalf("IsLoopbackAddr(%q) = true, want false", addr)
		}
	}
}
