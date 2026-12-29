package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

	req := newLocalRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"group/coding","messages":[{"role":"user","content":"hi"}]}`))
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

	req := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/chat","messages":[]}`))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || p1Hits.Load() != 1 || p2Hits.Load() != 0 {
		t.Fatalf("overflow should stop immediately: code=%d p1=%d p2=%d", rec.Code, p1Hits.Load(), p2Hits.Load())
	}
	if snaps := h.CooldownSnapshot(); len(snaps) != 0 {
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

	req := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-5","messages":[]}`))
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
		req := newLocalRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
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
		req := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/chat","messages":[]}`)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer tok")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}()
	<-started
	cancel()
	<-done

	if snaps := h.CooldownSnapshot(); len(snaps) != 0 {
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
	directClient, err := pool.ClientFor("direct")
	if err != nil {
		t.Fatalf("ClientFor(direct) failed: %v", err)
	}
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
	if _, err := pool.ClientFor("ftp://bad-proxy.invalid:21"); err == nil {
		t.Fatalf("ClientFor accepted unsupported proxy scheme instead of failing closed")
	}
}

func TestGatewayCrossProtocolRoutingThinkingSuffixAndPayloadRules(t *testing.T) {
	var seenPath, seenAuthHeader, seenBody string
	anthropicOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPath = r.URL.Path
		seenAuthHeader = r.Header.Get("x-api-key")
		raw, _ := io.ReadAll(r.Body)
		seenBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_x","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"cross-proto ok"}],"stop_reason":"end_turn","usage":{"input_tokens":12,"output_tokens":4}}`)
	}))
	defer anthropicOnly.Close()

	cfg := config.DefaultConfig()
	cfg.Providers["anth"] = config.ProviderConfig{
		APIKey:    "${ANTH_KEY}",
		Endpoints: config.EndpointsConfig{Anthropic: anthropicOnly.URL},
		Payload: config.PayloadRulesConfig{
			Default: map[string]any{"metadata.source": "tea-ai"},
			Filter:  []string{"top_p"},
		},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "tok",
		Getenv:    func(k string) string { return "anth-secret-123" },
	})
	defer func() { _ = h.Close() }()

	reqBody := `{"model":"anth/claude-sonnet-4-6(high)","top_p":0.9,"messages":[{"role":"user","content":"hello"}]}`
	req := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	if seenPath != "/v1/messages" || seenAuthHeader != "anth-secret-123" {
		t.Fatalf("unexpected upstream route/auth: path=%q x-api-key=%q", seenPath, seenAuthHeader)
	}
	if !strings.Contains(seenBody, `"budget_tokens":16384`) || !strings.Contains(seenBody, `"source":"tea-ai"`) || strings.Contains(seenBody, `"top_p"`) {
		t.Fatalf("upstream translated/payload body unexpected: %s", seenBody)
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("invalid OpenAI Chat JSON response: %v (%s)", err, rec.Body.String())
	}
	if resp["object"] != "chat.completion" || !strings.Contains(rec.Body.String(), "cross-proto ok") {
		t.Fatalf("unexpected translated OpenAI response: %s", rec.Body.String())
	}
}

func TestNativeFastPathSkipsIRTranslationAndPreservesUnknownFields(t *testing.T) {
	var seenBody string
	openaiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		seenBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"native"},"finish_reason":"stop"}]}`)
	}))
	defer openaiSrv.Close()

	cfg := config.DefaultConfig()
	cfg.Providers["oa"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: openaiSrv.URL + "/v1"},
	}

	h := gateway.NewHandler(gateway.Options{Snapshot: config.NewSnapshot(cfg), AuthToken: "tok"})
	defer func() { _ = h.Close() }()

	reqBody := `{"model":"oa/gpt-5","x_vendor_flag":{"k":1},"messages":[{"role":"user","content":"hi"}]}`
	req := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	wantBody := strings.Replace(reqBody, `"oa/gpt-5"`, `"gpt-5"`, 1)
	if seenBody != wantBody {
		t.Fatalf("native fast-path drifted:\ngot:  %s\nwant: %s", seenBody, wantBody)
	}
}

func TestGatewayInvalidCrossProtocolBodyReturns400WithoutCoolingUpstream(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Providers["anth"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Anthropic: "http://127.0.0.1:1"},
	}

	h := gateway.NewHandler(gateway.Options{Snapshot: config.NewSnapshot(cfg), AuthToken: "tok"})
	defer func() { _ = h.Close() }()

	req := newLocalRequest(http.MethodPost, "/v1beta/models/anth/claude-sonnet-4-6:generateContent", strings.NewReader("{bad json"))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed cross-protocol body status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if snaps := h.CooldownSnapshot(); len(snaps) != 0 {
		t.Fatalf("invalid client request improperly cooled upstream: %+v", snaps)
	}

	ctReq := newLocalRequest(http.MethodPost, "/v1beta/models/anth/claude-sonnet-4-6:countTokens", strings.NewReader(`{"contents":[]}`))
	ctReq.Header.Set("Authorization", "Bearer tok")
	ctRec := httptest.NewRecorder()
	h.ServeHTTP(ctRec, ctReq)
	if ctRec.Code != http.StatusBadRequest {
		t.Fatalf("Gemini :countTokens on Anthropic-only provider status = %d, want 400", ctRec.Code)
	}
}

func TestPassthroughOnlyGuardrailsRetryAfterPreservationAndChannelTrust(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "1800")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"rate limit exceeded"}}`)
	}))
	defer up.Close()

	cfg := config.DefaultConfig()
	cfg.Server.AllowRemote = true
	cfg.Providers["cpa"] = config.ProviderConfig{
		APIKey:          "none",
		PassthroughOnly: true,
		Endpoints:       config.EndpointsConfig{Responses: up.URL + "/v1"},
	}
	h := gateway.NewHandler(gateway.Options{Snapshot: config.NewSnapshot(cfg), AuthToken: "local-daemon-tok"})
	defer func() { _ = h.Close() }()

	// 1. Cross-protocol request to passthrough_only provider is rejected (400) without touching upstream.
	crossReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"cpa/gpt-5.4","messages":[{"role":"user","content":"hi"}]}`))
	crossReq.RemoteAddr = "127.0.0.1:54321"
	crossReq = crossReq.WithContext(gateway.WithLocalDaemonChannel(crossReq.Context()))
	crossReq.Header.Set("Authorization", "Bearer local-daemon-tok")
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusBadRequest || !strings.Contains(crossRec.Body.String(), "passthrough_only") {
		t.Fatalf("cross-protocol on passthrough_only = %d body=%s, want 400 passthrough_only", crossRec.Code, crossRec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("passthrough_only hit upstream on cross-protocol mismatch: hits=%d", hits.Load())
	}

	// 2. Native request hitting 429 preserves exact Retry-After: 1800, sets X-Should-Retry: false, and does NOT cool down.
	nativeReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"cpa/gpt-5.4","input":"hi"}`))
	nativeReq.RemoteAddr = "127.0.0.1:54321"
	nativeReq = nativeReq.WithContext(gateway.WithLocalDaemonChannel(nativeReq.Context()))
	nativeReq.Header.Set("Authorization", "Bearer local-daemon-tok")
	nativeRec := httptest.NewRecorder()
	h.ServeHTTP(nativeRec, nativeReq)
	if nativeRec.Code != http.StatusTooManyRequests {
		t.Fatalf("native 429 status = %d, want 429", nativeRec.Code)
	}
	if got := nativeRec.Header().Get("Retry-After"); got != "1800" {
		t.Fatalf("passthrough_only truncated Retry-After = %q, want 1800", got)
	}
	if got := nativeRec.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("passthrough_only X-Should-Retry = %q, want false", got)
	}
	if snaps := h.CooldownSnapshot(); len(snaps) != 0 {
		t.Fatalf("passthrough_only cooled down by default: %+v", snaps)
	}

	// 3. WithRemoteChannel rejects local daemon token even when RemoteAddr is 127.0.0.1 (reverse proxy).
	remReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	remReq.RemoteAddr = "127.0.0.1:54321"
	remReq.Header.Set("Authorization", "Bearer local-daemon-tok")
	remReq = remReq.WithContext(gateway.WithRemoteChannel(remReq.Context()))
	remRec := httptest.NewRecorder()
	h.ServeHTTP(remRec, remReq)
	if remRec.Code != http.StatusUnauthorized {
		t.Fatalf("WithRemoteChannel accepted daemon token on loopback peer: status=%d, want 401", remRec.Code)
	}

	// 4. WithLocalDaemonChannel accepts local daemon token and /v1/tea-ai/events emits X-Accel-Buffering: no.
	evCtx, evCancel := context.WithCancel(gateway.WithLocalDaemonChannel(context.Background()))
	evReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/events", nil).WithContext(evCtx)
	evReq.RemoteAddr = "127.0.0.1:54321"
	evReq.Header.Set("Authorization", "Bearer local-daemon-tok")
	evRec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(evRec, evReq)
	}()
	evCancel()
	<-done
	if evRec.Header().Get("X-Accel-Buffering") != "no" {
		t.Fatalf("/v1/tea-ai/events X-Accel-Buffering = %q, want no", evRec.Header().Get("X-Accel-Buffering"))
	}
}

func TestMalformedGeminiModelDoesNotCoolSharedKeyAnd3xxFailsOver(t *testing.T) {
	// P1-9: Malformed Gemini model IDs via cross-protocol /v1/chat/completions must return 400 and NOT cool the shared provider key.
	gemSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`)
	}))
	defer gemSrv.Close()

	// P1-8: Primary returning 302 must fail over cleanly to backup without committing 302.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://redirect.example/login")
		w.WriteHeader(http.StatusFound)
	}))
	defer redirSrv.Close()
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","choices":[{"message":{"role":"assistant","content":"recovered"},"finish_reason":"stop"}]}`)
	}))
	defer okSrv.Close()

	cfg := config.DefaultConfig()
	cfg.Providers["gem"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Gemini: gemSrv.URL},
	}
	cfg.Providers["p302"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: redirSrv.URL},
	}
	cfg.Providers["pok"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: okSrv.URL},
	}
	cfg.Groups["redir-test"] = config.RouteGroupConfig{
		Strategy: "order",
		Members:  []string{"p302/m1", "pok/m1"},
	}
	cfg.Groups["bad-gem-fallback"] = config.RouteGroupConfig{
		Strategy: "order",
		Members:  []string{"gem/./bad", "pok/m1"},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "tok",
	})
	defer func() { _ = h.Close() }()

	// Bad Gemini model ID -> 400, zero cooldowns on shared key.
	badReq := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gem/..bad","messages":[{"role":"user","content":"hi"}]}`))
	badReq.Header.Set("Authorization", "Bearer tok")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("malformed Gemini model status = %d, want 400 (body=%s)", badRec.Code, badRec.Body.String())
	}
	if snaps := h.CooldownSnapshot(); len(snaps) != 0 {
		t.Fatalf("malformed Gemini model poisoned shared key cooldown: %+v", snaps)
	}

	// 302 primary -> fails over to backup 200.
	foReq := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/redir-test","messages":[{"role":"user","content":"hi"}]}`))
	foReq.Header.Set("Authorization", "Bearer tok")
	foRec := httptest.NewRecorder()
	h.ServeHTTP(foRec, foReq)
	if foRec.Code != http.StatusOK || !strings.Contains(foRec.Body.String(), "recovered") {
		t.Fatalf("302 primary did not fail over to backup: code=%d body=%s", foRec.Code, foRec.Body.String())
	}

	// Group with invalid Gemini member skips invalid member cleanly and succeeds on healthy backup.
	grpReq := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/bad-gem-fallback","messages":[{"role":"user","content":"hi"}]}`))
	grpReq.Header.Set("Authorization", "Bearer tok")
	grpRec := httptest.NewRecorder()
	h.ServeHTTP(grpRec, grpReq)
	if grpRec.Code != http.StatusOK || !strings.Contains(grpRec.Body.String(), "recovered") {
		t.Fatalf("group with invalid Gemini member did not skip to healthy backup: code=%d body=%s", grpRec.Code, grpRec.Body.String())
	}
}

func TestCooldownChangeTelemetryOnAllFailurePaths(t *testing.T) {
	sseUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"partial\"}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"rate limit\"}}\n\n")
		if fl != nil {
			fl.Flush()
		}
	}))
	defer sseUp.Close()

	cfg := config.DefaultConfig()
	cfg.Providers["badproxy"] = config.ProviderConfig{
		APIKey:    "none",
		ProxyURL:  "ftp://bad-proxy.invalid:21",
		Endpoints: config.EndpointsConfig{Chat: "http://127.0.0.1:1/v1"},
	}
	cfg.Providers["badkey"] = config.ProviderConfig{
		APIKey:    "${MISSING_ENV_VAR}",
		Endpoints: config.EndpointsConfig{Chat: "http://127.0.0.1:1/v1"},
	}
	cfg.Providers["sseerr"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: sseUp.URL + "/v1"},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "tok",
		Getenv:    func(string) string { return "" },
	})
	defer func() { _ = h.Close() }()

	srv := httptest.NewServer(h)
	defer func() {
		srv.CloseClientConnections()
		srv.Close()
	}()

	evCtx, evCancel := context.WithCancel(context.Background())
	evReq, err := http.NewRequestWithContext(evCtx, http.MethodGet, srv.URL+"/v1/tea-ai/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	evReq.Header.Set("Authorization", "Bearer tok")
	evResp, err := srv.Client().Do(evReq)
	if err != nil {
		t.Fatalf("subscribe /v1/tea-ai/events failed: %v", err)
	}
	if evResp.StatusCode != http.StatusOK {
		_ = evResp.Body.Close()
		t.Fatalf("/v1/tea-ai/events status = %d, want 200", evResp.StatusCode)
	}

	snapshotReady := make(chan struct{})
	allDone := make(chan struct{})
	readerDone := make(chan struct{})
	var (
		evMu        sync.Mutex
		cooldownEvs []gateway.TelemetryEvent
	)
	go func() {
		defer close(readerDone)
		reader := bufio.NewReader(evResp.Body)
		var curEvent, curData string
		var snapOnce, doneOnce sync.Once
		doneCount := 0
		for {
			line, readErr := reader.ReadString('\n')
			trimmed := strings.TrimSpace(line)
			switch {
			case strings.HasPrefix(trimmed, "event:"):
				curEvent = strings.TrimSpace(strings.TrimPrefix(trimmed, "event:"))
			case strings.HasPrefix(trimmed, "data:"):
				curData = strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
			case trimmed == "":
				if curEvent == "snapshot" {
					snapOnce.Do(func() { close(snapshotReady) })
				} else if curData != "" {
					var ev gateway.TelemetryEvent
					if json.Unmarshal([]byte(curData), &ev) == nil {
						if ev.Type == "cooldown_change" {
							evMu.Lock()
							cooldownEvs = append(cooldownEvs, ev)
							evMu.Unlock()
						}
						if ev.Type == "request_done" {
							doneCount++
							if doneCount >= 3 {
								doneOnce.Do(func() { close(allDone) })
								return
							}
						}
					}
				}
				curEvent, curData = "", ""
			}
			if readErr != nil {
				return
			}
		}
	}()
	defer func() {
		evCancel()
		<-readerDone
		_ = evResp.Body.Close()
	}()

	select {
	case <-snapshotReady:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for initial SSE snapshot")
	}

	postChat := func(body string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST /v1/chat/completions failed: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	// (a) invalid proxy_url -> proxyPool.ClientFor error
	postChat(`{"model":"badproxy/gpt-5","messages":[{"role":"user","content":"hi"}]}`)
	// (b) missing env var -> buildTargetSpec key_resolve_error
	postChat(`{"model":"badkey/gpt-5","messages":[{"role":"user","content":"hi"}]}`)
	// (c) post-commit HTTP 200 SSE inline error (single candidate, hold.Enabled=false)
	postChat(`{"model":"sseerr/gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`)

	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for 3 request_done telemetry events")
	}

	evMu.Lock()
	got := append([]gateway.TelemetryEvent(nil), cooldownEvs...)
	evMu.Unlock()

	want := []struct {
		provider string
		reason   string
	}{
		{provider: "badproxy", reason: "invalid_proxy_url"},
		{provider: "badkey", reason: "key_resolve_error"},
		{provider: "sseerr", reason: "inline_stream_error"},
	}
	for _, w := range want {
		found := false
		for _, ev := range got {
			if ev.Provider == w.provider && ev.Reason == w.reason {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing cooldown_change event for provider=%q reason=%q (received %d cooldown_change events: %+v)", w.provider, w.reason, len(got), got)
		}
	}
}

func TestProxyPoolPreservesCustomBaseTransport(t *testing.T) {
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "proxied-ok")
	}))
	defer proxySrv.Close()

	var dialCalls atomic.Int32
	baseDialer := &net.Dialer{Timeout: 5 * time.Second}
	customTr := http.DefaultTransport.(*http.Transport).Clone()
	customTr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialCalls.Add(1)
		return baseDialer.DialContext(ctx, network, addr)
	}

	pool := gateway.NewProxyPool(&http.Client{Transport: customTr})
	defer pool.CloseIdleConnections()

	client, err := pool.ClientFor(proxySrv.URL)
	if err != nil {
		t.Fatalf("ClientFor(%q) failed: %v", proxySrv.URL, err)
	}
	resp, err := client.Get("http://upstream.invalid/v1/models")
	if err != nil {
		t.Fatalf("proxied GET failed: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxied status = %d, want 200", resp.StatusCode)
	}
	if dialCalls.Load() == 0 {
		t.Fatalf("custom base Transport.DialContext was not invoked (ProxyPool dropped base transport)")
	}
}

func TestRemoteChannelFailClosedWithoutContextTag(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Server.AllowRemote = true

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "local-daemon-secret",
	})
	defer func() { _ = h.Close() }()

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Authorization", "Bearer local-daemon-secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("allow_remote without WithLocalDaemonChannel status = %d, want 401 (body=%s)", rec.Code, rec.Body.String())
	}

	// Default httptest synthetic RemoteAddr (192.0.2.1:1234) is rejected even in local mode.
	localCfg := config.DefaultConfig()
	var dynamicSafe atomic.Bool
	dynamicSafe.Store(true)
	localH := gateway.NewHandler(gateway.Options{
		Snapshot:   config.NewSnapshot(localCfg),
		AuthToken:  "local-daemon-secret",
		Version:    "test-snap",
		SafeModeFn: dynamicSafe.Load,
	})
	defer func() { _ = localH.Close() }()

	synReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/status", nil)
	synReq.Header.Set("Authorization", "Bearer local-daemon-secret")
	synRec := httptest.NewRecorder()
	localH.ServeHTTP(synRec, synReq)
	if synRec.Code != http.StatusUnauthorized {
		t.Fatalf("synthetic 192.0.2.1:1234 RemoteAddr status = %d, want 401", synRec.Code)
	}

	okReq := newLocalRequest(http.MethodGet, "/v1/tea-ai/status", nil)
	okReq.Header.Set("Authorization", "Bearer local-daemon-secret")
	okRec := httptest.NewRecorder()
	localH.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("loopback status = %d, want 200", okRec.Code)
	}
	var snap gateway.StatusSnapshot
	if err := json.Unmarshal(okRec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal StatusSnapshot: %v", err)
	}
	if snap.Status != "ok" || snap.Version != "test-snap" || !snap.SafeMode || snap.Cooldowns == nil || snap.InFlight == nil {
		t.Fatalf("unexpected StatusSnapshot: %+v", snap)
	}
}
