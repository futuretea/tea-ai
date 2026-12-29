package gateway_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/store"
)

func TestBudgetReserveSettleNoOversellUnderConcurrency(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Allow at most 2 concurrent requests and 500 daily tokens total.
	ck, _, err := st.CreateClientKey(store.CreateKeyInput{
		Name:   "budgeted-user",
		Role:   "user",
		Limits: store.KeyLimits{MaxConcurrency: 2, DayTokens: 500},
	})
	if err != nil {
		t.Fatal(err)
	}

	bm := gateway.NewBudgetManager(st, nil)
	var admitted atomic.Int32
	var rejected atomic.Int32
	var activeNow atomic.Int32
	var maxObserved atomic.Int32

	var wg sync.WaitGroup
	// 25 goroutines each requesting 100 tokens -> at most 5 can ever succeed (500 / 100) and <= 2 concurrent.
	for range 25 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resv, err := bm.Reserve(ck, 100, 0)
			if err != nil {
				rejected.Add(1)
				return
			}
			cur := activeNow.Add(1)
			for {
				prev := maxObserved.Load()
				if cur <= prev || maxObserved.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			activeNow.Add(-1)
			bm.Settle(resv, 100, 0.001)
			admitted.Add(1)
		}()
	}
	wg.Wait()

	if admitted.Load() > 5 || admitted.Load() == 0 {
		t.Fatalf("budget oversell or under-admission: admitted=%d rejected=%d (cap=5)", admitted.Load(), rejected.Load())
	}
	if maxObserved.Load() > 2 {
		t.Fatalf("concurrency limit exceeded: maxObserved=%d, want <=2", maxObserved.Load())
	}
	used, inFlight := bm.Snapshot(ck.ID)
	if inFlight != 0 || used.Day.Tokens != int64(admitted.Load())*100 {
		t.Fatalf("settled state mismatch: used=%+v inFlight=%d", used, inFlight)
	}

	// Fail-closed: budget key without backing store must reject.
	bmDown := gateway.NewBudgetManager(nil, nil)
	if _, err := bmDown.Reserve(ck, 10, 0); err != gateway.ErrBudgetStoreDown {
		t.Fatalf("expected ErrBudgetStoreDown when store is nil, got %v", err)
	}
}

func TestObservabilityStatusEventsReplayUsageAndMe(t *testing.T) {
	baseline := runtime.NumGoroutine()
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	userKey, userSecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name:          "alice",
		Role:          "user",
		AllowedModels: []string{"oa/gpt-5"},
		ModelAliases:  map[string]string{"fast": "oa/gpt-5"},
		Limits:        store.KeyLimits{DayTokens: 10000},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, roSecret, err := st.CreateClientKey(store.CreateKeyInput{Name: "viewer", Role: "readonly"})
	if err != nil {
		t.Fatal(err)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"secret prompt response"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":10}}`)
	}))
	defer upstream.Close()

	cfg := config.DefaultConfig()
	cfg.Providers["oa"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: upstream.URL + "/v1"},
		Models:    map[string]config.ModelOverride{"gpt-5": {}},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		Catalog:   catalog.NewService(home, upstream.Client()),
		Store:     st,
		AuthToken: "local-admin-token",
		Version:   "0.4.0-test",
	})
	defer func() { _ = h.Close() }()

	// 1. Readonly key CANNOT call generation endpoints (403), CAN read status.
	roGenReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"oa/gpt-5","messages":[]}`))
	roGenReq.Header.Set("Authorization", "Bearer "+roSecret)
	roGenRec := httptest.NewRecorder()
	h.ServeHTTP(roGenRec, roGenReq)
	if roGenRec.Code != http.StatusForbidden {
		t.Fatalf("readonly key generation status = %d, want 403", roGenRec.Code)
	}

	// 2. User key uses alias "fast" -> "oa/gpt-5" (200), while disallowed model -> 403.
	okReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"fast","messages":[{"role":"user","content":"private prompt"}]}`))
	okReq.Header.Set("Authorization", "Bearer "+userSecret)
	okRec := httptest.NewRecorder()
	h.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("aliased request status = %d, want 200 (body=%s)", okRec.Code, okRec.Body.String())
	}

	denyReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"oa/other","messages":[]}`))
	denyReq.Header.Set("Authorization", "Bearer "+userSecret)
	denyRec := httptest.NewRecorder()
	h.ServeHTTP(denyRec, denyReq)
	if denyRec.Code != http.StatusForbidden {
		t.Fatalf("disallowed model status = %d, want 403", denyRec.Code)
	}

	// Flush async usage ledger and verify /v1/tea-ai/status, /usage, /me.
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}
	statusReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+roSecret)
	statusRec := httptest.NewRecorder()
	h.ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusOK || !strings.Contains(statusRec.Body.String(), `"version":"0.4.0-test"`) {
		t.Fatalf("status response unexpected: code=%d body=%s", statusRec.Code, statusRec.Body.String())
	}

	meReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+userSecret)
	meRec := httptest.NewRecorder()
	h.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK || !strings.Contains(meRec.Body.String(), userKey.ID) {
		t.Fatalf("me response unexpected: code=%d body=%s", meRec.Code, meRec.Body.String())
	}

	usageReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/usage?range=24h", nil)
	usageReq.Header.Set("Authorization", "Bearer "+userSecret)
	usageRec := httptest.NewRecorder()
	h.ServeHTTP(usageRec, usageReq)
	var uRep store.UsageReport
	if err := json.Unmarshal(usageRec.Body.Bytes(), &uRep); err != nil || uRep.Summary.Requests != 1 || uRep.Summary.InputTokens != 20 {
		t.Fatalf("usage report unexpected: err=%v rep=%+v", err, uRep)
	}

	// 3. SSE /v1/tea-ai/events sends snapshot + replays missed events via Last-Event-ID and leaks NO prompt/response text.
	srv := httptest.NewServer(h)
	defer srv.Close()

	evCtx, evCancel := context.WithCancel(context.Background())
	evReq, _ := http.NewRequestWithContext(evCtx, http.MethodGet, srv.URL+"/v1/tea-ai/events", nil)
	evReq.Header.Set("Authorization", "Bearer "+roSecret)
	evReq.Header.Set("Last-Event-ID", "1")
	evResp, err := srv.Client().Do(evReq)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(evResp.Body)
	var seen strings.Builder
	for range 12 {
		line, err := reader.ReadString('\n')
		seen.WriteString(line)
		if strings.Contains(seen.String(), "request_done") || err != nil {
			break
		}
	}
	evCancel()
	_ = evResp.Body.Close()

	if !strings.Contains(seen.String(), "event: snapshot") || !strings.Contains(seen.String(), "event: request_done") {
		t.Fatalf("events stream missing snapshot or replayed request_done:\n%s", seen.String())
	}
	if strings.Contains(seen.String(), "private prompt") || strings.Contains(seen.String(), "secret prompt response") {
		t.Fatalf("events stream leaked prompt/response content:\n%s", seen.String())
	}

	srv.CloseClientConnections()
	srv.Close()
	_ = h.Close()
	_ = st.Close()
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestBudgetUSDOversellExactCapColdLoadFlushAndPricing(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// P0-1: USD cap with concurrent requests must neither oversell nor allow post-cap bypass.
	ck, _, err := st.CreateClientKey(store.CreateKeyInput{
		Name:   "usd-capped",
		Role:   "user",
		Limits: store.KeyLimits{DayUSD: 0.05},
	})
	if err != nil {
		t.Fatal(err)
	}
	bm := gateway.NewBudgetManager(st, nil)
	var admitted atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resv, err := bm.Reserve(ck, 1000, 0.01)
			if err != nil {
				return
			}
			time.Sleep(3 * time.Millisecond)
			bm.Settle(resv, 1000, 0.01)
			admitted.Add(1)
		}()
	}
	wg.Wait()
	if admitted.Load() != 5 {
		t.Fatalf("USD concurrent admitted = %d, want exactly 5 (0.05 / 0.01)", admitted.Load())
	}
	// Exact-cap check: even a zero-estimate request must be rejected once committed == cap.
	if _, err := bm.Reserve(ck, 0, 0); err != gateway.ErrBudgetExceeded {
		t.Fatalf("exact USD cap bypass: err=%v, want ErrBudgetExceeded", err)
	}

	// P1-1: cold-load slow path flushes queued async usage before evaluating budget.
	ck2, _, err := st.CreateClientKey(store.CreateKeyInput{
		Name:   "async-flush-check",
		Role:   "user",
		Limits: store.KeyLimits{DayTokens: 500},
	})
	if err != nil {
		t.Fatal(err)
	}
	st.RecordUsageAsync(store.UsageRecord{
		ClientKeyID: ck2.ID, Provider: "oa", Model: "m1", StatusCode: 200, InputTokens: 450, OutputTokens: 50,
	})
	// Do NOT call st.Flush() manually: Reserve must flush before reading KeyWindowTotals.
	bm2 := gateway.NewBudgetManager(st, nil)
	if _, err := bm2.Reserve(ck2, 10, 0); err != gateway.ErrBudgetExceeded {
		t.Fatalf("cold-load missed queued async usage: err=%v, want ErrBudgetExceeded", err)
	}

	// P1-3: ComputeActualCostUSD must NOT double-bill OpenAI reasoning_tokens (OutputTokens is inclusive).
	inP, outP := 2.0, 10.0
	prov := config.ProviderConfig{
		Models: map[string]config.ModelOverride{
			"gpt-5": {Pricing: &config.ModelPricingOverride{Input: &inP, Output: &outP}},
		},
	}
	cost := gateway.ComputeActualCostUSD("gpt-5", prov, protocol.Usage{
		InputTokens:     1_000_000,
		OutputTokens:    1_000_000, // already includes 600k reasoning tokens
		ReasoningTokens: 600_000,
	})
	if cost < 11.999 || cost > 12.001 {
		t.Fatalf("ComputeActualCostUSD double-billed reasoning: got %.6f, want 12.0", cost)
	}
}

func TestGatewayRemoteTokenRestrictionIsolationAliasAndMidStreamAbortBudget(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	alice, aliceSecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name:          "alice",
		Role:          "user",
		AllowedModels: []string{"oa/gpt-5"},
		ModelAliases:  map[string]string{"fast": "oa/gpt-5(low)"},
		Limits:        store.KeyLimits{DayTokens: 45},
	})
	if err != nil {
		t.Fatal(err)
	}
	bob, _, err := st.CreateClientKey(store.CreateKeyInput{Name: "bob", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	st.RecordUsageAsync(store.UsageRecord{
		ClientKeyID: bob.ID, Provider: "oa", Model: "gpt-5", StatusCode: 200, InputTokens: 999,
	})
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}

	firstChunkSent := make(chan struct{})
	releaseStream := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-5"},{"id":"gpt-secret"}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-firstChunkSent:
		default:
			close(firstChunkSent)
		}
		select {
		case <-r.Context().Done():
		case <-releaseStream:
		}
	}))
	var closeOnce sync.Once
	release := func() { closeOnce.Do(func() { close(releaseStream) }) }
	defer func() {
		release()
		upstream.CloseClientConnections()
		upstream.Close()
	}()

	cfg := config.DefaultConfig()
	cfg.Server.AllowRemote = true
	cfg.Providers["oa"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: upstream.URL + "/v1"},
		Models:    map[string]config.ModelOverride{"gpt-5": {}, "gpt-secret": {}},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		Catalog:   catalog.NewService(home, upstream.Client()),
		Store:     st,
		AuthToken: "local-daemon-secret",
		Version:   "0.4.0-test",
	})
	defer func() { _ = h.Close() }()

	// P1-6: local daemon token must be rejected from non-loopback IP (even if channel-tagged)
	// and from untagged loopback in remote mode; allowed only with WithLocalDaemonChannel + loopback/IPv4-mapped loopback.
	remoteReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/me", nil)
	remoteReq.RemoteAddr = "203.0.113.42:5555"
	remoteReq = remoteReq.WithContext(gateway.WithLocalDaemonChannel(remoteReq.Context()))
	remoteReq.Header.Set("Authorization", "Bearer local-daemon-secret")
	remoteRec := httptest.NewRecorder()
	h.ServeHTTP(remoteRec, remoteReq)
	if remoteRec.Code != http.StatusUnauthorized {
		t.Fatalf("local token from non-loopback = %d, want 401", remoteRec.Code)
	}
	v4MappedReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/me", nil)
	v4MappedReq.RemoteAddr = "[::ffff:127.0.0.1]:5555"
	v4MappedReq = v4MappedReq.WithContext(gateway.WithLocalDaemonChannel(v4MappedReq.Context()))
	v4MappedReq.Header.Set("Authorization", "Bearer local-daemon-secret")
	v4MappedRec := httptest.NewRecorder()
	h.ServeHTTP(v4MappedRec, v4MappedReq)
	if v4MappedRec.Code != http.StatusOK {
		t.Fatalf("local token from ::ffff:127.0.0.1 with WithLocalDaemonChannel = %d, want 200", v4MappedRec.Code)
	}

	// P2-4 & P2-7: /v1/models filters by AllowedModels; /v1/tea-ai/usage isolates user to own client_key_id; alias target thinking suffix resolves.
	modReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	modReq.Header.Set("Authorization", "Bearer "+aliceSecret)
	modRec := httptest.NewRecorder()
	h.ServeHTTP(modRec, modReq)
	if modRec.Code != http.StatusOK || !strings.Contains(modRec.Body.String(), "oa/gpt-5") || strings.Contains(modRec.Body.String(), "oa/gpt-secret") {
		t.Fatalf("/v1/models did not enforce AllowedModels: code=%d body=%s", modRec.Code, modRec.Body.String())
	}

	uReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/usage?range=24h&client_key_id="+bob.ID, nil)
	uReq.Header.Set("Authorization", "Bearer "+aliceSecret)
	uRec := httptest.NewRecorder()
	h.ServeHTTP(uRec, uReq)
	var uRep store.UsageReport
	if err := json.Unmarshal(uRec.Body.Bytes(), &uRep); err != nil || uRep.Summary.Requests != 0 {
		t.Fatalf("user key saw bob's usage: err=%v rep=%+v", err, uRep)
	}

	caller := &gateway.CallerIdentity{Key: alice}
	if got, ok := gateway.ResolveModelForCaller(caller, "fast"); !ok || got != "oa/gpt-5(low)" {
		t.Fatalf("alias target suffix = (%q, %v), want (oa/gpt-5(low), true)", got, ok)
	}
	if got, ok := gateway.ResolveModelForCaller(caller, "fast(high)"); !ok || got != "oa/gpt-5(high)" {
		t.Fatalf("caller suffix override = (%q, %v), want (oa/gpt-5(high), true)", got, ok)
	}

	// P1-2: mid-stream client disconnect before [DONE] must still settle conservative token estimate against budget.
	gwSrv := httptest.NewServer(h)
	defer func() {
		release()
		upstream.CloseClientConnections()
		gwSrv.CloseClientConnections()
		gwSrv.Close()
	}()
	bodyStr := `{"model":"oa/gpt-5","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("a", 80) + `"}]}`
	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(reqCtx, http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(bodyStr))
	req.Header.Set("Authorization", "Bearer "+aliceSecret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := gwSrv.Client().Do(req)
	if err != nil {
		t.Fatalf("first streaming request failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		t.Fatalf("first streaming request status = %d, want 200 (body=%s)", resp.StatusCode, string(body))
	}
	<-firstChunkSent
	// Read first SSE line so the gateway has committed headers and flushed chunk 1, then abort client side.
	_, _ = bufio.NewReader(resp.Body).ReadString('\n')
	cancel()
	_ = resp.Body.Close()

	// Wait for gateway handler to observe client disconnect and settle conservative estimate (>= 30 tokens).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		meReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/me", nil)
		meReq.Header.Set("Authorization", "Bearer "+aliceSecret)
		meRec := httptest.NewRecorder()
		h.ServeHTTP(meRec, meReq)
		var me struct {
			InFlight int                `json:"in_flight"`
			Used     store.WindowTotals `json:"used"`
		}
		if json.Unmarshal(meRec.Body.Bytes(), &me) == nil && me.InFlight == 0 && me.Used.Day.Tokens >= 30 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	// Alice's 45-token daily cap should now be exhausted by the aborted stream + next request (~17 tokens).
	nextReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"oa/gpt-5","messages":[{"role":"user","content":"second"}]}`))
	nextReq.Header.Set("Authorization", "Bearer "+aliceSecret)
	nextRec := httptest.NewRecorder()
	h.ServeHTTP(nextRec, nextReq)
	if nextRec.Code != http.StatusTooManyRequests {
		t.Fatalf("aborted stream bypassed budget: follow-up status = %d, want 429 (body=%s)", nextRec.Code, nextRec.Body.String())
	}
}

func TestBudgetSettleOnCommittedInlineErrorAndPreCommitCancel(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	_, bobSecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name:   "bob",
		Role:   "user",
		Limits: store.KeyLimits{DayTokens: 500},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Committed HTTP 200 SSE stream emits usage=180 then mid-stream inline error.
	inlineErrUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":100,\"completion_tokens\":80}}\n\n")
		_, _ = io.WriteString(w, "data: {\"error\":{\"type\":\"server_error\",\"message\":\"boom\"}}\n\n")
	}))
	defer inlineErrUp.Close()

	// 2. Held HTTP 200 JSON inline error on multi-candidate failover (terminal) carrying usage=70.
	heldJSONErrUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"error":{"type":"server_error","message":"held boom"},"usage":{"prompt_tokens":50,"completion_tokens":20}}`)
	}))
	defer heldJSONErrUp.Close()

	// 3. Slow upstream for pre-commit client cancellation before any response headers.
	reqArrived := make(chan struct{}, 1)
	releaseSlow := make(chan struct{})
	slowUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case reqArrived <- struct{}{}:
		default:
		}
		select {
		case <-r.Context().Done():
		case <-releaseSlow:
		}
	}))
	defer func() {
		close(releaseSlow)
		slowUp.CloseClientConnections()
		slowUp.Close()
	}()

	cfg := config.DefaultConfig()
	cfg.Providers["oa"] = config.ProviderConfig{APIKey: "none", Endpoints: config.EndpointsConfig{Chat: inlineErrUp.URL}}
	cfg.Providers["held1"] = config.ProviderConfig{APIKey: "none", Endpoints: config.EndpointsConfig{Chat: heldJSONErrUp.URL}}
	cfg.Providers["held2"] = config.ProviderConfig{APIKey: "none", Endpoints: config.EndpointsConfig{Chat: heldJSONErrUp.URL}}
	cfg.Providers["slow"] = config.ProviderConfig{APIKey: "none", Endpoints: config.EndpointsConfig{Chat: slowUp.URL}}
	cfg.Groups["held-err"] = config.RouteGroupConfig{Strategy: "order", Members: []string{"held1/m", "held2/m"}}
	h := gateway.NewHandler(gateway.Options{Snapshot: config.NewSnapshot(cfg), Store: st, AuthToken: "local"})
	defer func() { _ = h.Close() }()

	queryDayTokens := func() int64 {
		meReq := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/me", nil)
		meReq.Header.Set("Authorization", "Bearer "+bobSecret)
		meRec := httptest.NewRecorder()
		h.ServeHTTP(meRec, meReq)
		var me struct {
			Used store.WindowTotals `json:"used"`
		}
		if err := json.Unmarshal(meRec.Body.Bytes(), &me); err != nil {
			t.Fatal(err)
		}
		return me.Used.Day.Tokens
	}

	// Case 1: Committed post-flush inline error settles 180 tokens.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"oa/gpt-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+bobSecret)
	h.ServeHTTP(httptest.NewRecorder(), req)
	if got := queryDayTokens(); got != 180 {
		t.Fatalf("committed inline error settled %d tokens, want 180", got)
	}

	// Case 2: Terminal held HTTP 200 inline JSON error settles 70 tokens (180 -> 250).
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/held-err","messages":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("Authorization", "Bearer "+bobSecret)
	h.ServeHTTP(httptest.NewRecorder(), req2)
	if got := queryDayTokens(); got != 250 {
		t.Fatalf("terminal held 200 inline error settled to %d tokens, want 250", got)
	}

	// Case 3: Pre-commit client cancel before headers settles conservative estTokens (>= 25 tokens -> >= 275).
	cancelCtx, cancel := context.WithCancel(context.Background())
	req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"slow/m","messages":[{"role":"user","content":"`+strings.Repeat("x", 100)+`"}]}`)).WithContext(cancelCtx)
	req3.Header.Set("Authorization", "Bearer "+bobSecret)
	done3 := make(chan struct{})
	go func() {
		defer close(done3)
		h.ServeHTTP(httptest.NewRecorder(), req3)
	}()
	<-reqArrived
	cancel()
	<-done3
	if got := queryDayTokens(); got < 275 {
		t.Fatalf("pre-commit client cancel settled to %d tokens, want >= 275", got)
	}
}

func TestCanGenerateStrictWhitelist(t *testing.T) {
	cases := []struct {
		name   string
		caller *gateway.CallerIdentity
		want   bool
	}{
		{name: "nil caller", caller: nil, want: false},
		{name: "empty caller", caller: &gateway.CallerIdentity{}, want: false},
		{name: "unknown role", caller: &gateway.CallerIdentity{Key: &store.ClientKey{Role: "unknown"}}, want: false},
		{name: "readonly role", caller: &gateway.CallerIdentity{Key: &store.ClientKey{Role: "readonly"}}, want: false},
		{name: "local daemon", caller: &gateway.CallerIdentity{IsLocalDaemon: true}, want: true},
		{name: "user role", caller: &gateway.CallerIdentity{Key: &store.ClientKey{Role: "user"}}, want: true},
		{name: "admin role", caller: &gateway.CallerIdentity{Key: &store.ClientKey{Role: "admin"}}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.caller.CanGenerate(); got != tc.want {
				t.Fatalf("CanGenerate() = %v, want %v", got, tc.want)
			}
		})
	}
}
