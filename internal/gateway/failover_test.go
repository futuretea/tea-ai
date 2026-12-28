package gateway_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/gateway"
)

func TestGatewayFailoverOnHTTP200SSEInlineErrorToOneByteBackup(t *testing.T) {
	var primaryHits, backupHits atomic.Int32

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n")
	}))
	defer primary.Close()

	backupPayload := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello from backup\"}}\n\n"
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		for i := range len(backupPayload) {
			_, _ = w.Write([]byte(backupPayload[i : i+1]))
			if fl != nil {
				fl.Flush()
			}
		}
	}))
	defer backup.Close()

	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"p1": {APIKey: "none", Endpoints: config.EndpointsConfig{Anthropic: primary.URL}},
		"p2": {APIKey: "none", Endpoints: config.EndpointsConfig{Anthropic: backup.URL}},
	}
	cfg.Groups["coding"] = config.RouteGroupConfig{
		Strategy: "order",
		Members:  []string{"p1/claude-sonnet-4-6", "p2/claude-sonnet-4-6"},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "tok",
	})
	defer func() { _ = h.Close() }()

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"group/coding","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "overloaded_error") {
		t.Fatalf("client stream leaked primary error frame:\n%s", body)
	}
	if !strings.Contains(body, "hello from backup") {
		t.Fatalf("client stream missing backup output:\n%s", body)
	}
	if primaryHits.Load() != 1 || backupHits.Load() != 1 {
		t.Fatalf("hits primary=%d backup=%d, want 1,1", primaryHits.Load(), backupHits.Load())
	}
}

func TestGatewayContextOverflowStopsWithoutRetryOrCooldown(t *testing.T) {
	var p1Hits, p2Hits atomic.Int32
	p1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p1Hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"code":"context_length_exceeded","message":"prompt too long"}}`)
	}))
	defer p1.Close()

	p2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p2Hits.Add(1)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"should not run"}}]}`)
	}))
	defer p2.Close()

	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"p1": {APIKey: "none", Endpoints: config.EndpointsConfig{Chat: p1.URL + "/v1"}},
		"p2": {APIKey: "none", Endpoints: config.EndpointsConfig{Chat: p2.URL + "/v1"}},
	}
	cfg.Groups["chat"] = config.RouteGroupConfig{
		Strategy: "order",
		Members:  []string{"p1/gpt-5", "p2/gpt-5"},
	}

	h := gateway.NewHandler(gateway.Options{Snapshot: config.NewSnapshot(cfg), AuthToken: "tok"})
	defer func() { _ = h.Close() }()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/chat","messages":[]}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || p1Hits.Load() != 1 || p2Hits.Load() != 0 {
		t.Fatalf("overflow should stop immediately: code=%d p1=%d p2=%d", rec.Code, p1Hits.Load(), p2Hits.Load())
	}
	if snaps := h.Cooldown().Snapshot(); len(snaps) != 0 {
		t.Fatalf("context overflow should not cool candidate: %+v", snaps)
	}
}

func TestGatewayCapsRetryAfterOnExhaustedCandidates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "99999")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"insufficient_quota","message":"quota exhausted"}}`)
	}))
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"openai": {
			Endpoints: config.EndpointsConfig{Chat: srv.URL + "/v1"},
			Keys: []config.KeyAccountConfig{
				{ID: "k1", APIKey: "none"},
				{ID: "k2", APIKey: "none"},
			},
		},
	}

	h := gateway.NewHandler(gateway.Options{Snapshot: config.NewSnapshot(cfg), AuthToken: "tok"})
	defer func() { _ = h.Close() }()

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-5","messages":[]}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if got := rec.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %q, want 60", got)
	}
	if got := rec.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry = %q, want false", got)
	}
}

func TestGatewayGroupAffinitySurvivesTransient503Failover(t *testing.T) {
	var failP1 atomic.Bool
	var hits []string

	p1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, "p1")
		if failP1.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"temporary 503"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m1","usage":{"input_tokens":100,"cache_creation_input_tokens":2048,"output_tokens":10}}`)
	}))
	defer p1.Close()

	p2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, "p2")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m2","usage":{"input_tokens":100,"cache_creation_input_tokens":2048,"output_tokens":10}}`)
	}))
	defer p2.Close()

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	cfg := config.DefaultConfig()
	cfg.Routing.TransientCooldownSeconds = 5
	cfg.Providers = map[string]config.ProviderConfig{
		"p1": {APIKey: "none", Endpoints: config.EndpointsConfig{Anthropic: p1.URL}},
		"p2": {APIKey: "none", Endpoints: config.EndpointsConfig{Anthropic: p2.URL}},
	}
	cfg.Groups["coding"] = config.RouteGroupConfig{
		Strategy: "rotate",
		Members:  []string{"p1/claude-sonnet-4-6", "p2/claude-sonnet-4-6"},
		Affinity: config.AffinityConfig{Mode: "auto", RebindOn: "quota", TTLSeconds: 300},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "tok",
		Now:       func() time.Time { return now },
	})
	defer func() { _ = h.Close() }()

	post := func(ts string) int {
		body := `{"model":"group/coding","system":"now=` + ts + `","messages":[{"role":"user","content":"solve"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	// Turn 1: p1 succeeds and binds hot cache (2048 cache write tokens).
	if code := post("2026-12-01T10:00:01Z"); code != 200 {
		t.Fatalf("turn 1 status = %d", code)
	}
	// Turn 2: p1 returns transient 503 -> failover to p2 succeeds, but binding MUST stay on p1.
	failP1.Store(true)
	if code := post("2026-12-01T10:00:02Z"); code != 200 {
		t.Fatalf("turn 2 status = %d", code)
	}
	// Turn 3: after p1 cooldown expires and recovers, masked LCP affinity routes back to p1!
	failP1.Store(false)
	now = now.Add(10 * time.Second)
	if code := post("2026-12-01T10:00:12Z"); code != 200 {
		t.Fatalf("turn 3 status = %d", code)
	}

	want := "p1,p1,p2,p1"
	if got := strings.Join(hits, ","); got != want {
		t.Fatalf("hit sequence = %s, want %s", got, want)
	}
}

func TestGatewayClientDisconnectNeverCoolsUpstream(t *testing.T) {
	started := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
	}))
	defer slow.Close()
	defer slow.CloseClientConnections()

	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"p1": {APIKey: "none", Endpoints: config.EndpointsConfig{Chat: slow.URL + "/v1"}},
		"p2": {APIKey: "none", Endpoints: config.EndpointsConfig{Chat: slow.URL + "/v1"}},
	}
	cfg.Groups["chat"] = config.RouteGroupConfig{Strategy: "order", Members: []string{"p1/gpt-5", "p2/gpt-5"}}

	h := gateway.NewHandler(gateway.Options{Snapshot: config.NewSnapshot(cfg), AuthToken: "tok"})
	defer func() { _ = h.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/chat","messages":[]}`)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer tok")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-started
	cancel()
	<-done

	if snaps := h.Cooldown().Snapshot(); len(snaps) != 0 {
		t.Fatalf("client cancel improperly cooled upstream: %+v", snaps)
	}
}

func TestProxyPoolDirectBypassesEnvAndRefusesRedirect(t *testing.T) {
	var proxyHit atomic.Bool
	trapProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit.Store(true)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer trapProxy.Close()

	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/leak", http.StatusFound)
	}))
	defer redirectTarget.Close()

	t.Setenv("HTTP_PROXY", trapProxy.URL)
	t.Setenv("NO_PROXY", "")

	pool := gateway.NewProxyPool(nil)
	defer pool.CloseIdleConnections()

	// direct client must bypass HTTP_PROXY and NOT follow 302 redirect.
	directClient := pool.ClientFor("direct")
	resp, err := directClient.Get(redirectTarget.URL)
	if err != nil {
		t.Fatalf("direct client GET failed: %v", err)
	}
	_ = resp.Body.Close()
	if proxyHit.Load() {
		t.Fatalf("direct proxy_url unexpectedly used HTTP_PROXY")
	}
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("direct client followed redirect: status=%d, want 302", resp.StatusCode)
	}
}
