package gateway_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/store"
)

func newLocalRequest(method, target string, body io.Reader) *http.Request {
	req := httptest.NewRequest(method, target, body)
	req.RemoteAddr = "127.0.0.1:12345"
	return req
}

func TestGatewayAuthMultiSlashGeminiCountTokensAndIsolation(t *testing.T) {
	const daemonToken = "local-daemon-secret-999"

	var lastPath, lastQuery, lastBody, lastAuth, lastAPIKey, lastGoogKey string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		lastQuery = r.URL.RawQuery
		raw, _ := io.ReadAll(r.Body)
		lastBody = string(raw)
		lastAuth = r.Header.Get("Authorization")
		lastAPIKey = r.Header.Get("X-Api-Key")
		lastGoogKey = r.Header.Get("X-Goog-Api-Key")

		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	disabled := false
	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"openrouter": {
			Preset: "openrouter",
			APIKey: "${OR_KEY}",
			Endpoints: config.EndpointsConfig{
				Chat: upstream.URL + "/v1",
			},
		},
		"anthropic": {
			Preset: "anthropic",
			APIKey: "${ANT_KEY}",
			Endpoints: config.EndpointsConfig{
				Anthropic: upstream.URL,
			},
		},
		"gemini": {
			Preset: "gemini",
			APIKey: "${GEM_KEY}",
			Endpoints: config.EndpointsConfig{
				Gemini: upstream.URL + "/v1beta",
			},
		},
		"local-ollama": {
			APIKey: "none",
			Endpoints: config.EndpointsConfig{
				Chat: upstream.URL + "/v1",
			},
		},
		"disabled-vendor": {
			Enabled: &disabled,
			APIKey:  "${OPENAI_API_KEY}",
			Endpoints: config.EndpointsConfig{
				Chat: upstream.URL + "/v1",
			},
		},
	}

	env := map[string]string{
		"OR_KEY":         "or-upstream-key",
		"ANT_KEY":        "ant-upstream-key",
		"GEM_KEY":        "gem-upstream-key",
		"OPENAI_API_KEY": "sk-env-secret-must-not-leak",
	}
	h := gateway.NewHandler(gateway.Options{
		Snapshot:   config.NewSnapshot(cfg),
		Catalog:    catalog.NewService(t.TempDir(), upstream.Client()),
		AuthToken:  daemonToken,
		Getenv:     func(k string) string { return env[k] },
		HTTPClient: upstream.Client(),
	})

	// 1. Unauthorized request -> 401.
	unauthRec := httptest.NewRecorder()
	h.ServeHTTP(unauthRec, newLocalRequest(http.MethodGet, "/v1/models", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthRec.Code)
	}

	// 2. Bare model ID without <provider>/ prefix -> 400.
	bareReq := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-5"}`))
	bareReq.Header.Set("Authorization", "Bearer "+daemonToken)
	bareRec := httptest.NewRecorder()
	h.ServeHTTP(bareRec, bareReq)
	if bareRec.Code != http.StatusBadRequest {
		t.Fatalf("bare model status = %d, want 400", bareRec.Code)
	}

	// 3. Multi-slash upstream model ID preserved (openrouter/anthropic/claude-sonnet-4).
	orReq := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openrouter/anthropic/claude-sonnet-4","messages":[]}`))
	orReq.Header.Set("Authorization", "Bearer "+daemonToken)
	orRec := httptest.NewRecorder()
	h.ServeHTTP(orRec, orReq)
	if orRec.Code != http.StatusOK {
		t.Fatalf("openrouter status = %d body=%s", orRec.Code, orRec.Body.String())
	}
	if !strings.Contains(lastBody, `"model":"anthropic/claude-sonnet-4"`) || lastAuth != "Bearer or-upstream-key" {
		t.Fatalf("openrouter forward mismatch: body=%s auth=%q", lastBody, lastAuth)
	}

	// 4. Anthropic /v1/messages/count_tokens strips inbound Bearer daemonToken and sends only x-api-key.
	ctReq := newLocalRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"anthropic/claude-sonnet-4-6","messages":[]}`))
	ctReq.Header.Set("Authorization", "Bearer "+daemonToken)
	ctRec := httptest.NewRecorder()
	h.ServeHTTP(ctRec, ctReq)
	if ctRec.Code != http.StatusOK || lastPath != "/v1/messages/count_tokens" {
		t.Fatalf("count_tokens failed: code=%d path=%q body=%s", ctRec.Code, lastPath, ctRec.Body.String())
	}
	if lastAuth != "" || lastAPIKey != "ant-upstream-key" {
		t.Fatalf("anthropic leaked inbound auth or wrong key: auth=%q x-api-key=%q", lastAuth, lastAPIKey)
	}

	// 5. Gemini %2F path + ?key= stripped + ?alt=sse preserved.
	gemReq := newLocalRequest(http.MethodPost, "/v1beta/models/gemini%2Fgemini-2.5-pro:streamGenerateContent?key="+daemonToken+"&alt=sse", strings.NewReader(`{"contents":[]}`))
	gemRec := httptest.NewRecorder()
	h.ServeHTTP(gemRec, gemReq)
	if gemRec.Code != http.StatusOK {
		t.Fatalf("gemini failed: code=%d body=%s", gemRec.Code, gemRec.Body.String())
	}
	if lastPath != "/v1beta/models/gemini-2.5-pro:streamGenerateContent" || lastQuery != "alt=sse" || lastGoogKey != "gem-upstream-key" {
		t.Fatalf("gemini forward mismatch: path=%q query=%q googKey=%q", lastPath, lastQuery, lastGoogKey)
	}

	// 6. api_key: none local-ollama never leaks OPENAI_API_KEY or daemonToken.
	localReq := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"local-ollama/qwen3"}`))
	localReq.Header.Set("Authorization", "Bearer "+daemonToken)
	localRec := httptest.NewRecorder()
	h.ServeHTTP(localRec, localReq)
	if localRec.Code != http.StatusOK {
		t.Fatalf("local-ollama failed: %d", localRec.Code)
	}
	if lastAuth != "" || lastAPIKey != "" || lastGoogKey != "" {
		t.Fatalf("local-ollama leaked credentials: auth=%q x-api-key=%q goog=%q", lastAuth, lastAPIKey, lastGoogKey)
	}

	// 7. Disabled provider rejected with 403 without hitting upstream.
	disReq := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"disabled-vendor/m1"}`))
	disReq.Header.Set("Authorization", "Bearer "+daemonToken)
	disRec := httptest.NewRecorder()
	h.ServeHTTP(disRec, disReq)
	if disRec.Code != http.StatusForbidden {
		t.Fatalf("disabled provider status = %d, want 403", disRec.Code)
	}

	// 8. Cross-protocol /v1/responses -> anthropic-only provider translates via star IR (200),
	//    while native-only /v1/messages/count_tokens on a chat-only provider returns structured 400.
	crossReq := newLocalRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"anthropic/claude-sonnet-4-6","input":"hi"}`))
	crossReq.Header.Set("Authorization", "Bearer "+daemonToken)
	crossRec := httptest.NewRecorder()
	h.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusOK {
		t.Fatalf("cross-protocol responses->anthropic status = %d, want 200 (body=%s)", crossRec.Code, crossRec.Body.String())
	}

	misReq := newLocalRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"local-ollama/qwen3","messages":[]}`))
	misReq.Header.Set("Authorization", "Bearer "+daemonToken)
	misRec := httptest.NewRecorder()
	h.ServeHTTP(misRec, misReq)
	if misRec.Code != http.StatusBadRequest {
		t.Fatalf("native-only count_tokens on chat-only provider status = %d, want 400", misRec.Code)
	}

	// 9. GET /v1/models returns aggregated list.
	modReq := newLocalRequest(http.MethodGet, "/v1/models", nil)
	modReq.Header.Set("Authorization", "Bearer "+daemonToken)
	modRec := httptest.NewRecorder()
	h.ServeHTTP(modRec, modReq)
	if modRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/models status = %d", modRec.Code)
	}
	var listResp struct {
		Object string `json:"object"`
		Data   []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(bytes.NewReader(modRec.Body.Bytes())).Decode(&listResp); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	if listResp.Object != "list" || len(listResp.Data) == 0 {
		t.Fatalf("unexpected /v1/models payload: %+v", listResp)
	}
}

func TestGatewayMidStreamAbortBufferedErrorTimeout504AndNoRedirectLeak(t *testing.T) {
	const daemonToken = "tok-gateway-fault-test"

	var redirectTargetSawKey string
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectTargetSawKey = r.Header.Get("X-Api-Key")
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/responses":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"resp_1","usage":{"input_tokens":10,"output_tokens":3}}`))
		case "/v1/rate-limit/chat/completions":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"type":"rate_limit_error","message":"slow down"}}`))
		case "/v1/truncated/chat/completions":
			// Advertise 500 bytes then hijack/close early so buffered ReadAll fails before headers written.
			w.Header().Set("Content-Length", "500")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("partial"))
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		case "/v1/sse-drop/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Length", "5000")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		case "/v1/slow/chat/completions":
			time.Sleep(250 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		case "/v1/redir/v1/messages":
			http.Redirect(w, r, redirectTarget.URL, http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()

	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"openai":    {APIKey: "none", Endpoints: config.EndpointsConfig{Responses: upstream.URL + "/v1"}},
		"ratelimit": {APIKey: "none", Endpoints: config.EndpointsConfig{Chat: upstream.URL + "/v1/rate-limit"}},
		"truncated": {APIKey: "none", Endpoints: config.EndpointsConfig{Chat: upstream.URL + "/v1/truncated"}},
		"ssedrop":   {APIKey: "none", Endpoints: config.EndpointsConfig{Chat: upstream.URL + "/v1/sse-drop"}},
		"slow":      {APIKey: "none", Endpoints: config.EndpointsConfig{Chat: upstream.URL + "/v1/slow"}},
		"redir":     {Preset: "anthropic", APIKey: "${ANT_KEY}", Endpoints: config.EndpointsConfig{Anthropic: upstream.URL + "/v1/redir"}},
		"gemini":    {Preset: "gemini", APIKey: "none", Endpoints: config.EndpointsConfig{Gemini: upstream.URL + "/v1beta"}},
	}

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.ResponseHeaderTimeout = 60 * time.Millisecond
	customClient := &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	h := gateway.NewHandler(gateway.Options{
		Snapshot:   config.NewSnapshot(cfg),
		AuthToken:  daemonToken,
		Getenv:     func(k string) string { return "secret-ant-key" },
		HTTPClient: customClient,
	})
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()

	noFollowClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	doPost := func(path, body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, gwSrv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+daemonToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := noFollowClient.Do(req)
		if err != nil {
			t.Fatalf("POST %s failed: %v", path, err)
		}
		return resp
	}

	// S3: POST /v1/responses passthrough works.
	rResp := doPost("/v1/responses", `{"model":"openai/gpt-5","input":"hi"}`)
	_ = rResp.Body.Close()
	if rResp.StatusCode != http.StatusOK {
		t.Fatalf("/v1/responses status = %d, want 200", rResp.StatusCode)
	}

	// S4: 429 error body passes through verbatim.
	r429 := doPost("/v1/chat/completions", `{"model":"ratelimit/m"}`)
	b429, _ := io.ReadAll(r429.Body)
	_ = r429.Body.Close()
	if r429.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(b429), "slow down") {
		t.Fatalf("429 passthrough mismatch: code=%d body=%s", r429.StatusCode, string(b429))
	}

	// P0-1 buffered: upstream drop before headers committed returns 502 (never silent empty 200).
	rTrunc := doPost("/v1/chat/completions", `{"model":"truncated/m"}`)
	_ = rTrunc.Body.Close()
	if rTrunc.StatusCode != http.StatusBadGateway {
		t.Fatalf("truncated buffered upstream returned %d, want 502", rTrunc.StatusCode)
	}

	// P0-1 SSE: mid-stream drop aborts connection so client sees an error instead of clean EOF.
	rSSE := doPost("/v1/chat/completions", `{"model":"ssedrop/m"}`)
	_, sseReadErr := io.ReadAll(rSSE.Body)
	_ = rSSE.Body.Close()
	if sseReadErr == nil {
		t.Fatalf("expected transport error on mid-stream SSE drop, got clean EOF")
	}

	// P0-1 timeout: ResponseHeaderTimeout returns 504 Gateway Timeout.
	rSlow := doPost("/v1/chat/completions", `{"model":"slow/m"}`)
	_ = rSlow.Body.Close()
	if rSlow.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("ResponseHeaderTimeout returned %d, want 504", rSlow.StatusCode)
	}

	// P1-3 redirect: does NOT follow 302 and never leaks x-api-key to redirect target.
	rRedir := doPost("/v1/messages", `{"model":"redir/claude-sonnet-4-6"}`)
	_ = rRedir.Body.Close()
	if rRedir.StatusCode != http.StatusFound || redirectTargetSawKey != "" {
		t.Fatalf("redirect handling failed: status=%d leakedKey=%q", rRedir.StatusCode, redirectTargetSawKey)
	}

	// P1-4 Gemini traversal rejected with 400.
	rTrav := doPost("/v1beta/models/gemini%2F..%2Fadmin:generateContent", `{}`)
	_ = rTrav.Body.Close()
	if rTrav.StatusCode != http.StatusBadRequest {
		t.Fatalf("Gemini traversal status = %d, want 400", rTrav.StatusCode)
	}
}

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
		{provider: "sseerr", reason: "rate_limited"},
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

func TestAntiBanSkipSameProviderDisabledStopCountTokensAndPerKeyTCPIsolation(t *testing.T) {
	// 1. SkipSameProvider: provA#k1 returns ZCode risk-control 405/3012 -> provA#k2 MUST be skipped,
	//    failing over directly to provB#k1.
	var provAK1Hits, provAK2Hits, provBHits atomic.Int32
	provASrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer key-a1":
			provAK1Hits.Add(1)
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = io.WriteString(w, `{"code":3012,"message":"request has been blocked due to unusual activity"}`)
		case "Bearer key-a2":
			provAK2Hits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"should-not-hit-sibling"}}]}`)
		}
	}))
	defer provASrv.Close()

	provBSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provBHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"safe-other-vendor"}}]}`)
	}))
	defer provBSrv.Close()

	// 2. KindDisabled sole key: 403 TOS_VIOLATION quarantines account; subsequent request returns 503 with 0 upstream hits.
	var tosHits atomic.Int32
	tosSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tosHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"status":"PERMISSION_DENIED","message":"violation of Terms of Service (TOS_VIOLATION)"}}`)
	}))
	defer tosSrv.Close()

	// 3. /v1/messages/count_tokens 404 neither fans out across keys nor cools down generation model.
	var ctK1Hits, ctK2Hits, msgK1Hits atomic.Int32
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			if r.Header.Get("x-api-key") == "anth-1" {
				ctK1Hits.Add(1)
			} else {
				ctK2Hits.Add(1)
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"count_tokens unsupported"}`)
			return
		}
		if r.Header.Get("x-api-key") == "anth-1" {
			msgK1Hits.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","content":[{"type":"text","text":"gen-ok"}],"usage":{"input_tokens":10,"output_tokens":3}}`)
	}))
	defer anthSrv.Close()

	// 4. Per-key TCP/TLS transport isolation: distinct keys under same provider MUST NOT reuse TCP sockets.
	var connMu sync.Mutex
	keyAddrs := map[string]string{}
	isoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connMu.Lock()
		keyAddrs[r.Header.Get("Authorization")] = r.RemoteAddr
		connMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"iso-ok"}}]}`)
	}))
	defer isoSrv.Close()

	env := map[string]string{
		"KA1":   "key-a1",
		"KA2":   "key-a2",
		"KB1":   "key-b1",
		"KTOS":  "key-tos",
		"ANTH1": "anth-1",
		"ANTH2": "anth-2",
		"ISO1":  "iso-1",
		"ISO2":  "iso-2",
	}
	cfg := config.DefaultConfig()
	cfg.Providers["prova"] = config.ProviderConfig{
		Endpoints: config.EndpointsConfig{Chat: provASrv.URL + "/v1"},
		Keys:      []config.KeyAccountConfig{{ID: "k1", APIKey: "${KA1}"}, {ID: "k2", APIKey: "${KA2}"}},
	}
	cfg.Providers["provb"] = config.ProviderConfig{
		APIKey:    "${KB1}",
		Endpoints: config.EndpointsConfig{Chat: provBSrv.URL + "/v1"},
	}
	cfg.Providers["tos"] = config.ProviderConfig{
		APIKey:    "${KTOS}",
		Endpoints: config.EndpointsConfig{Chat: tosSrv.URL + "/v1"},
	}
	cfg.Providers["anth"] = config.ProviderConfig{
		Endpoints: config.EndpointsConfig{Anthropic: anthSrv.URL},
		Keys:      []config.KeyAccountConfig{{ID: "k1", APIKey: "${ANTH1}"}, {ID: "k2", APIKey: "${ANTH2}"}},
	}
	cfg.Providers["iso"] = config.ProviderConfig{
		Endpoints: config.EndpointsConfig{Chat: isoSrv.URL + "/v1"},
		Keys:      []config.KeyAccountConfig{{ID: "k1", APIKey: "${ISO1}"}, {ID: "k2", APIKey: "${ISO2}"}},
	}
	cfg.Groups["risk-group"] = config.RouteGroupConfig{
		Strategy: "order",
		Members:  []string{"prova/m1#k1", "prova/m1#k2", "provb/m1"},
	}
	cfg.Groups["iso-rot"] = config.RouteGroupConfig{
		Strategy: "rotate",
		Affinity: config.AffinityConfig{Mode: "off"},
		Members:  []string{"iso/m1#k1", "iso/m1#k2"},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "tok",
		Getenv:    func(k string) string { return env[k] },
	})
	defer func() { _ = h.Close() }()

	// Verify 1: SkipSameProvider skips provA#k2 and succeeds on provB.
	r1 := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/risk-group","messages":[{"role":"user","content":"hi"}]}`))
	r1.Header.Set("Authorization", "Bearer tok")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, r1)
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "safe-other-vendor") {
		t.Fatalf("risk-group failover = %d body=%s", rec1.Code, rec1.Body.String())
	}
	if provAK1Hits.Load() != 1 || provAK2Hits.Load() != 0 || provBHits.Load() != 1 {
		t.Fatalf("SkipSameProvider failed: a1=%d a2=%d b=%d, want 1,0,1", provAK1Hits.Load(), provAK2Hits.Load(), provBHits.Load())
	}

	// Verify 2: TOS_VIOLATION quarantines sole key; 2nd request fails locally with 503 and 0 upstream calls.
	for i := range 2 {
		r := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"tos/m1","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if i == 0 && rec.Code != http.StatusForbidden {
			t.Fatalf("first TOS call status = %d, want 403", rec.Code)
		}
		if i == 1 && rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("second call to disabled account status = %d, want 503", rec.Code)
		}
	}
	if tosHits.Load() != 1 {
		t.Fatalf("disabled TOS_VIOLATION account was probed again: hits=%d, want 1", tosHits.Load())
	}

	// Verify 3: count_tokens 404 neither retries anth#k2 nor cools down anth#k1.
	ctReq := newLocalRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"anth/claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	ctReq.Header.Set("Authorization", "Bearer tok")
	ctRec := httptest.NewRecorder()
	h.ServeHTTP(ctRec, ctReq)
	if ctRec.Code != http.StatusNotFound || ctK1Hits.Load() != 1 || ctK2Hits.Load() != 0 {
		t.Fatalf("count_tokens amplified or misrouted: code=%d k1=%d k2=%d", ctRec.Code, ctK1Hits.Load(), ctK2Hits.Load())
	}
	msgReq := newLocalRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"anth/claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	msgReq.Header.Set("Authorization", "Bearer tok")
	msgRec := httptest.NewRecorder()
	h.ServeHTTP(msgRec, msgReq)
	if msgRec.Code != http.StatusOK || msgK1Hits.Load() != 1 {
		t.Fatalf("count_tokens 404 poisoned anth#k1 generation: code=%d msgK1Hits=%d", msgRec.Code, msgK1Hits.Load())
	}

	// Verify 4: Two keys rotating under same provider use distinct client TCP sockets (not shared keep-alive conn).
	for range 2 {
		r := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/iso-rot","messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("iso-rot status = %d", rec.Code)
		}
	}
	connMu.Lock()
	addr1, addr2 := keyAddrs["Bearer iso-1"], keyAddrs["Bearer iso-2"]
	connMu.Unlock()
	if addr1 == "" || addr2 == "" || addr1 == addr2 {
		t.Fatalf("distinct keys shared same TCP connection: iso-1=%q iso-2=%q", addr1, addr2)
	}
}

func TestCountTokensNeverClearsGenerationCooldownOrPollutesOnInlineErrorAndSkipSameProviderTerminal(t *testing.T) {
	// P1-3: count_tokens HTTP 200 MUST NOT clear an active generation cooldown, and count_tokens
	// HTTP 200 inline error MUST NOT cool down generation.
	var gen429 atomic.Bool
	gen429.Store(true)
	var ctReturnInlineErr atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			if ctReturnInlineErr.Load() {
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"ct inline fail"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"input_tokens":12}`)
			return
		}
		if gen429.Load() {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"busy"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"id":"msg_ok","type":"message","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":2}}`)
	}))
	defer srv.Close()

	// P2-5 (6): SkipSameProvider when ONLY sibling keys exist stops immediately and writes X-Should-Retry: false.
	var sibK1, sibK2 atomic.Int32
	sibSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer s1" {
			sibK1.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_, _ = io.WriteString(w, `{"code":3012,"message":"blocked due to unusual activity"}`)
			return
		}
		sibK2.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer sibSrv.Close()

	env := map[string]string{"S1": "s1", "S2": "s2"}
	cfg := config.DefaultConfig()
	cfg.Providers["anth"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Anthropic: srv.URL},
	}
	cfg.Providers["sib"] = config.ProviderConfig{
		Endpoints: config.EndpointsConfig{Chat: sibSrv.URL + "/v1"},
		Keys:      []config.KeyAccountConfig{{ID: "k1", APIKey: "${S1}"}, {ID: "k2", APIKey: "${S2}"}},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "tok",
		Getenv:    func(k string) string { return env[k] },
	})
	defer func() { _ = h.Close() }()

	// 1. Generation hits 429 -> anth/claude-sonnet-4-6 enters cooldown.
	g1 := newLocalRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"anth/claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	g1.Header.Set("Authorization", "Bearer tok")
	recG1 := httptest.NewRecorder()
	h.ServeHTTP(recG1, g1)
	if recG1.Code != http.StatusTooManyRequests || len(h.CooldownSnapshot()) != 1 {
		t.Fatalf("expected generation 429 cooldown, code=%d snaps=%+v", recG1.Code, h.CooldownSnapshot())
	}

	// 2. count_tokens returns HTTP 200 -> MUST NOT clear generation cooldown!
	ctOK := newLocalRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"anth/claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	ctOK.Header.Set("Authorization", "Bearer tok")
	recCT := httptest.NewRecorder()
	h.ServeHTTP(recCT, ctOK)
	if recCT.Code != http.StatusOK {
		t.Fatalf("count_tokens status = %d, want 200", recCT.Code)
	}
	if len(h.CooldownSnapshot()) != 1 {
		t.Fatalf("count_tokens HTTP 200 wiped active generation cooldown: snaps=%+v", h.CooldownSnapshot())
	}

	// 3. Reset cooldown, then count_tokens returns HTTP 200 inline error -> MUST NOT cool generation!
	h.ResetCooldown("", "", "")
	ctReturnInlineErr.Store(true)
	ctErr := newLocalRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"anth/claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`))
	ctErr.Header.Set("Authorization", "Bearer tok")
	h.ServeHTTP(httptest.NewRecorder(), ctErr)
	if len(h.CooldownSnapshot()) != 0 {
		t.Fatalf("count_tokens HTTP 200 inline error cooled generation: snaps=%+v", h.CooldownSnapshot())
	}

	// 4. SkipSameProvider with only sibling keys stops after k1, skips k2, returns 405 + X-Should-Retry: false.
	sReq := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"sib/m1","messages":[{"role":"user","content":"hi"}]}`))
	sReq.Header.Set("Authorization", "Bearer tok")
	sRec := httptest.NewRecorder()
	h.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusMethodNotAllowed || sRec.Header().Get("X-Should-Retry") != "false" {
		t.Fatalf("sibling-only SkipSameProvider = code=%d retry=%q, want 405/false", sRec.Code, sRec.Header().Get("X-Should-Retry"))
	}
	if sibK1.Load() != 1 || sibK2.Load() != 0 {
		t.Fatalf("sibling-only SkipSameProvider hit k2: k1=%d k2=%d", sibK1.Load(), sibK2.Load())
	}
}

func TestGatewayResponsesWebSocketMultiTurnAuthBudgetFailoverAndDrain(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ws.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	_, userSecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name:          "codex-user",
		Role:          "user",
		AllowedModels: []string{"codex/gpt-5.4", "group/codex-pool"},
		Limits:        store.KeyLimits{DayTokens: 200},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, roSecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name: "readonly-user",
		Role: "readonly",
	})
	if err != nil {
		t.Fatal(err)
	}

	var primaryHits, backupHits atomic.Int32
	var seenAuth, seenBeta, seenVia string
	var seenModels []string
	var modelsMu sync.Mutex

	// Primary upstream rejects handshake with 429; backup accepts and echoes multi-turn Responses events.
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth == "Bearer key-primary" {
			primaryHits.Add(1)
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limit"}}`)
			return
		}
		backupHits.Add(1)
		seenAuth = auth
		seenBeta = r.Header.Get("OpenAI-Beta")
		seenVia = r.Header.Get("Via")
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			mt, data, err := c.Read(r.Context())
			if err != nil {
				return
			}
			var msg map[string]any
			_ = json.Unmarshal(data, &msg)
			if m, _ := msg["model"].(string); m != "" {
				modelsMu.Lock()
				seenModels = append(seenModels, m)
				modelsMu.Unlock()
			}
			if msg["input"] == "hold-open" {
				// Keep connection open until gateway shutdown closes it.
				_, _, _ = c.Read(r.Context())
				return
			}
			reply := `{"type":"response.completed","response":{"id":"resp_1","usage":{"input_tokens":120,"output_tokens":30,"input_tokens_details":{"cached_tokens":20}}}}`
			if err := c.Write(r.Context(), mt, []byte(reply)); err != nil {
				return
			}
		}
	}))
	defer upSrv.Close()

	cfg := config.DefaultConfig()
	cfg.Providers["codex"] = config.ProviderConfig{
		Keys: []config.KeyAccountConfig{
			{ID: "k1", APIKey: "${CODEX_K1}"},
			{ID: "k2", APIKey: "${CODEX_K2}"},
		},
		Endpoints: config.EndpointsConfig{Responses: upSrv.URL + "/v1"},
	}

	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		Store:     st,
		AuthToken: "local-tok",
		Getenv: func(k string) string {
			if k == "CODEX_K1" {
				return "key-primary"
			}
			if k == "CODEX_K2" {
				return "key-backup"
			}
			return ""
		},
	})
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()

	// 1. Pre-upgrade HTTP checks: unauthenticated -> 401, readonly -> 403, non-WS GET -> 426.
	resp401, err := gwSrv.Client().Get(gwSrv.URL + "/v1/responses")
	if err != nil || resp401.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth GET /v1/responses = %v / %v, want 401", resp401, err)
	}
	_ = resp401.Body.Close()

	req403, _ := http.NewRequest(http.MethodGet, gwSrv.URL+"/v1/responses", nil)
	req403.Header.Set("Authorization", "Bearer "+roSecret)
	resp403, err := gwSrv.Client().Do(req403)
	if err != nil || resp403.StatusCode != http.StatusForbidden {
		t.Fatalf("readonly GET /v1/responses = %v / %v, want 403", resp403, err)
	}
	_ = resp403.Body.Close()

	req426, _ := http.NewRequest(http.MethodGet, gwSrv.URL+"/v1/responses", nil)
	req426.Header.Set("Authorization", "Bearer "+userSecret)
	resp426, err := gwSrv.Client().Do(req426)
	if err != nil || resp426.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("non-WS GET /v1/responses = %v / %v, want 426", resp426, err)
	}
	_ = resp426.Body.Close()

	// 2. Multi-turn WS with failover on handshake 429, model rewrite, header scrub, usage sniffing & turn-2 budget/model enforcement.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := strings.Replace(gwSrv.URL, "http://", "ws://", 1) + "/v1/responses"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{
			"Authorization": []string{"Bearer " + userSecret},
			"OpenAI-Beta":   []string{"responses_websockets=2026-02-06"},
			"Via":           []string{"1.1 proxy"},
			"Session_id":    []string{"codex-sess-1"},
		},
	})
	if err != nil {
		t.Fatalf("WS dial to gateway: %v", err)
	}
	// Turn 1: primary 429 fails over to backup, rewrites model to gpt-5.4, settles 150 tokens (100 input + 30 output + 20 cached).
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/gpt-5.4","input":"turn1"}`)); err != nil {
		t.Fatalf("write turn1: %v", err)
	}
	_, turn1Resp, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(turn1Resp), `"response.completed"`) {
		t.Fatalf("turn1 reply = %q err=%v", turn1Resp, err)
	}
	if primaryHits.Load() != 1 || backupHits.Load() != 1 {
		t.Fatalf("expected handshake failover k1->k2, got primary=%d backup=%d", primaryHits.Load(), backupHits.Load())
	}
	if seenAuth != "Bearer key-backup" || seenBeta != "responses_websockets=2026-02-06" || seenVia != "" {
		t.Fatalf("WS headers wrong: auth=%q beta=%q via=%q", seenAuth, seenBeta, seenVia)
	}
	if len(h.CooldownSnapshot()) == 0 {
		t.Fatalf("expected primary k1 cooled after 429 WS handshake")
	}

	// Turn 2 with disallowed model -> soft WS error frame without forwarding to upstream.
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/forbidden-model","input":"bad"}`)); err != nil {
		t.Fatalf("write disallowed turn: %v", err)
	}
	_, errFrame1, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(errFrame1), `"model_not_allowed"`) {
		t.Fatalf("expected model_not_allowed WS error frame, got %q err=%v", errFrame1, err)
	}

	// Turn 3 with huge input exceeding remaining DayTokens (200 - 150 = 50 left) -> soft budget_exceeded WS error frame.
	bigInput := strings.Repeat("x", 400)
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/gpt-5.4","input":"`+bigInput+`"}`)); err != nil {
		t.Fatalf("write over-budget turn: %v", err)
	}
	_, errFrame2, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(errFrame2), `"budget_exceeded"`) {
		t.Fatalf("expected budget_exceeded WS error frame, got %q err=%v", errFrame2, err)
	}
	_ = conn.Close(websocket.StatusNormalClosure, "done")

	modelsMu.Lock()
	if len(seenModels) != 1 || seenModels[0] != "gpt-5.4" {
		modelsMu.Unlock()
		t.Fatalf("expected only turn1 rewritten to gpt-5.4, got %v", seenModels)
	}
	modelsMu.Unlock()

	if err := st.Flush(); err != nil {
		t.Fatalf("store flush: %v", err)
	}
	rep, err := st.QueryUsage(store.UsageQuery{Range: "24h", Limit: 10})
	if err != nil || rep.Summary.InputTokens != 100 || rep.Summary.OutputTokens != 30 || rep.Summary.CacheReadTokens != 20 {
		t.Fatalf("expected WS sniffed tokens (in=100 out=30 cache=20) recorded in SQLite, got summary=%+v err=%v", rep.Summary, err)
	}

	// 3. Verify graceful shutdown drain closes active hijacked WS immediately with zero goroutine leaks.
	beforeG := runtime.NumGoroutine()
	drainConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer local-tok"}},
	})
	if err != nil {
		t.Fatalf("dial drain WS: %v", err)
	}
	defer func() { _ = drainConn.CloseNow() }()
	if err := drainConn.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/gpt-5.4","input":"hold-open"}`)); err != nil {
		t.Fatalf("write hold-open: %v", err)
	}
	time.Sleep(40 * time.Millisecond)

	closeDone := make(chan error, 1)
	go func() {
		h.CloseEvents()
		closeDone <- h.Close()
	}()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("h.Close() error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("h.Close() hung waiting for active hijacked WS connection to drain")
	}
	if _, _, err := drainConn.Read(ctx); err == nil {
		t.Fatalf("expected drained client WS Read to fail after gateway shutdown")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= beforeG+6 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("WS handler goroutine leak after shutdown drain: before=%d after=%d", beforeG, runtime.NumGoroutine())
}

func TestGatewayUpstreamRateLimitSiblingShiftAnd429WithoutCooldown(t *testing.T) {
	releaseCh := make(chan struct{})
	inK1 := make(chan struct{}, 2)
	inK2 := make(chan struct{}, 2)

	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer k1-sec":
			inK1 <- struct{}{}
		case "Bearer k2-sec":
			inK2 <- struct{}{}
		}
		<-releaseCh
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer upSrv.Close()

	cfg := config.DefaultConfig()
	cfg.Routing.QueueTimeoutSeconds = 1
	cfg.Providers["pool"] = config.ProviderConfig{
		MaxConcurrency: 1,
		Keys: []config.KeyAccountConfig{
			{ID: "k1", APIKey: "${K1}"},
			{ID: "k2", APIKey: "${K2}"},
		},
		Endpoints: config.EndpointsConfig{Chat: upSrv.URL + "/v1"},
	}
	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "tok",
		Getenv: func(k string) string {
			if k == "K1" {
				return "k1-sec"
			}
			return "k2-sec"
		},
	})
	defer func() { _ = h.Close() }()

	call := func() *httptest.ResponseRecorder {
		req := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"pool/m1","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	var wg sync.WaitGroup
	rec1Ch := make(chan *httptest.ResponseRecorder, 1)
	rec2Ch := make(chan *httptest.ResponseRecorder, 1)
	wg.Add(2)
	go func() { defer wg.Done(); rec1Ch <- call() }()
	<-inK1
	// Request 2 immediately shifts to sibling k2 because k1 is at max_concurrency=1!
	go func() { defer wg.Done(); rec2Ch <- call() }()
	<-inK2

	// Request 3 hits both k1 and k2 saturated -> waits 1s queue_timeout -> returns 429 upstream_capacity_limit with ZERO cooldown!
	rec3 := call()
	if rec3.Code != http.StatusTooManyRequests || !strings.Contains(rec3.Body.String(), `"upstream_capacity_limit"`) {
		t.Fatalf("req3 = code=%d body=%q, want 429 upstream_capacity_limit", rec3.Code, rec3.Body.String())
	}
	if rec3.Header().Get("Retry-After") == "" {
		t.Fatalf("req3 missing Retry-After header")
	}
	if len(h.CooldownSnapshot()) != 0 {
		t.Fatalf("local capacity limit must NEVER record upstream cooldown: %+v", h.CooldownSnapshot())
	}

	close(releaseCh)
	wg.Wait()
	if (<-rec1Ch).Code != http.StatusOK || (<-rec2Ch).Code != http.StatusOK {
		t.Fatalf("expected req1 and req2 to succeed")
	}
}

func TestGatewayTwoStageTimeoutNonAbortingSlowThinkingAndHeaderTimeoutReload(t *testing.T) {
	// Stage 2: Slow-thinking SSE primary emits 200 headers + keepalive, thinks past
	// bootstrap_timeout_seconds=1, then emits content -> MUST NOT abort primary or hit backup!
	var backupHits atomic.Int32
	slowPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, ": thinking\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-time.After(1200 * time.Millisecond):
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"deep-thought-answer\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case <-r.Context().Done():
			t.Errorf("slow thinking primary was unexpectedly aborted")
		}
	}))
	defer slowPrimary.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"bk","choices":[{"message":{"content":"backup-ok"}}]}`)
	}))
	defer backupSrv.Close()

	// Stage 1: Hung primary never sends HTTP headers -> ResponseHeaderTimeout (1s) fails over to backup!
	hungDone := make(chan struct{})
	hungPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-hungDone:
		}
	}))
	defer hungPrimary.Close()
	defer close(hungDone)

	cfg := config.DefaultConfig()
	cfg.Routing.ResponseHeaderTimeoutSeconds = 1
	cfg.Providers["slow"] = config.ProviderConfig{APIKey: "none", Endpoints: config.EndpointsConfig{Chat: slowPrimary.URL + "/v1"}}
	cfg.Providers["hung"] = config.ProviderConfig{APIKey: "none", Endpoints: config.EndpointsConfig{Chat: hungPrimary.URL + "/v1"}}
	cfg.Providers["bk"] = config.ProviderConfig{APIKey: "none", Endpoints: config.EndpointsConfig{Chat: backupSrv.URL + "/v1"}}
	cfg.Groups["thinking"] = config.RouteGroupConfig{
		Strategy:                "order",
		BootstrapTimeoutSeconds: 1,
		Members:                 []string{"slow/m1", "bk/m1"},
	}
	cfg.Groups["dead-hdr"] = config.RouteGroupConfig{
		Strategy: "order",
		Members:  []string{"hung/m1", "bk/m1"},
	}

	snap := config.NewSnapshot(cfg)
	h := gateway.NewHandler(gateway.Options{Snapshot: snap, AuthToken: "tok"})
	defer func() { _ = h.Close() }()

	// Verify Stage 2: slow thinking succeeds from primary without aborting or hitting backup.
	reqSlow := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/thinking","stream":true,"messages":[{"role":"user","content":"think"}]}`))
	reqSlow.Header.Set("Authorization", "Bearer tok")
	recSlow := httptest.NewRecorder()
	h.ServeHTTP(recSlow, reqSlow)
	if recSlow.Code != http.StatusOK || !strings.Contains(recSlow.Body.String(), "deep-thought-answer") {
		t.Fatalf("Stage 2 slow thinking failed: code=%d body=%q", recSlow.Code, recSlow.Body.String())
	}
	if backupHits.Load() != 0 {
		t.Fatalf("Stage 2 slow thinking unexpectedly failed over to backup (%d hits)", backupHits.Load())
	}

	// Verify Stage 1: hung primary times out at response_header_timeout_seconds=1 and fails over to backup!
	reqHung := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"group/dead-hdr","messages":[{"role":"user","content":"hi"}]}`))
	reqHung.Header.Set("Authorization", "Bearer tok")
	recHung := httptest.NewRecorder()
	h.ServeHTTP(recHung, reqHung)
	if recHung.Code != http.StatusOK || !strings.Contains(recHung.Body.String(), "backup-ok") || backupHits.Load() != 1 {
		t.Fatalf("Stage 1 header timeout did not fail over to backup: code=%d body=%q bkHits=%d", recHung.Code, recHung.Body.String(), backupHits.Load())
	}

	// Verify hot-reload of response_header_timeout_seconds=-1 actually disables the 1s header timeout!
	delayedHdrSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1250 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"delayed","choices":[{"message":{"content":"reloaded-unlimited-ok"}}]}`)
	}))
	defer delayedHdrSrv.Close()

	cfg2 := *cfg
	cfg2.Routing.ResponseHeaderTimeoutSeconds = -1
	cfg2.Providers = map[string]config.ProviderConfig{
		"delayed": {APIKey: "none", Endpoints: config.EndpointsConfig{Chat: delayedHdrSrv.URL + "/v1"}},
	}
	snap.Store(&cfg2)
	h.OnConfigReload()

	reqReloaded := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"delayed/m1","messages":[{"role":"user","content":"wait"}]}`))
	reqReloaded.Header.Set("Authorization", "Bearer tok")
	recReloaded := httptest.NewRecorder()
	h.ServeHTTP(recReloaded, reqReloaded)
	if recReloaded.Code != http.StatusOK || !strings.Contains(recReloaded.Body.String(), "reloaded-unlimited-ok") {
		t.Fatalf("hot-reloaded response_header_timeout_seconds=-1 failed: code=%d body=%q", recReloaded.Code, recReloaded.Body.String())
	}
}

func TestGatewayWebSocketSecurityReviewRegressions(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ws_sec.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Exhausted tenant key (DayTokens=1) must fail BEFORE dialing upstream.
	_, exhaustedSecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name:   "exhausted",
		Role:   "user",
		Limits: store.KeyLimits{DayTokens: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Active tenant with MaxConcurrency=1, AllowedModels=["codex/gpt-5.4"].
	_, tenantSecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name:          "single-turn",
		Role:          "user",
		AllowedModels: []string{"codex/gpt-5.4"},
		Limits:        store.KeyLimits{MaxConcurrency: 1, DayTokens: 1000},
	})
	if err != nil {
		t.Fatal(err)
	}

	var upDialCount, upFrameCount atomic.Int32
	releaseTurn1 := make(chan struct{})
	turn1Entered := make(chan struct{}, 1)
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upDialCount.Add(1)
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			mt, _, err := c.Read(r.Context())
			if err != nil {
				return
			}
			n := upFrameCount.Add(1)
			if n == 1 {
				turn1Entered <- struct{}{}
				<-releaseTurn1
			}
			reply := `{"type":"response.completed","response":{"id":"r1","usage":{"input_tokens":50,"output_tokens":20}}}`
			if err := c.Write(r.Context(), mt, []byte(reply)); err != nil {
				return
			}
		}
	}))
	defer upSrv.Close()

	cfg := config.DefaultConfig()
	cfg.Routing.QueueTimeoutSeconds = 1
	cfg.Providers["codex"] = config.ProviderConfig{
		APIKey:    "none",
		MaxRPM:    2, // Turn 1 takes slot 1; rejected Turn 2 frames MUST NOT burn slot 2!
		Endpoints: config.EndpointsConfig{Responses: upSrv.URL + "/v1"},
	}
	h := gateway.NewHandler(gateway.Options{Snapshot: config.NewSnapshot(cfg), Store: st, AuthToken: "tok"})
	defer func() { _ = h.Close() }()
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	wsURL := strings.Replace(gwSrv.URL, "http://", "ws://", 1) + "/v1/responses"

	// 1. P1-1: Exhausted key rejected BEFORE dialing upstream (0 upstream dials!).
	cExh, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + exhaustedSecret}},
	})
	if err != nil {
		t.Fatalf("dial exhausted: %v", err)
	}
	_ = cExh.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/gpt-5.4","input":"hello world payload"}`))
	_, exhResp, err := cExh.Read(ctx)
	if err != nil || !strings.Contains(string(exhResp), `"budget_exceeded"`) {
		t.Fatalf("expected budget_exceeded before dial, got %q err=%v", exhResp, err)
	}
	_ = cExh.CloseNow()
	if upDialCount.Load() != 0 {
		t.Fatalf("exhausted key triggered %d upstream WS dials, want 0", upDialCount.Load())
	}

	// 2. P0-1 + P1-1 + P1-2: Pipelined concurrent turn rejected without abandoning Turn 1;
	//    disallowed model & binary frame rejected without burning MaxRPM=2.
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tenantSecret}},
	})
	if err != nil {
		t.Fatalf("dial tenant: %v", err)
	}
	defer func() { _ = c.CloseNow() }()

	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/gpt-5.4","input":"turn1"}`)); err != nil {
		t.Fatal(err)
	}
	<-turn1Entered

	// Pipeline a 2nd response.create while Turn 1 is still running -> MUST reject as concurrent_turn_unsupported.
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/gpt-5.4","input":"pipelined"}`)); err != nil {
		t.Fatal(err)
	}
	_, pipeResp, err := c.Read(ctx)
	if err != nil || !strings.Contains(string(pipeResp), `"concurrent_turn_unsupported"`) {
		t.Fatalf("pipelined turn was not rejected: %q err=%v", pipeResp, err)
	}
	if upFrameCount.Load() != 1 {
		t.Fatalf("pipelined turn leaked to upstream: frames=%d", upFrameCount.Load())
	}

	// Complete Turn 1 cleanly.
	close(releaseTurn1)
	_, t1Resp, err := c.Read(ctx)
	if err != nil || !strings.Contains(string(t1Resp), `"response.completed"`) {
		t.Fatalf("Turn 1 completion lost after rejected pipeline: %q err=%v", t1Resp, err)
	}

	// Send 3 rejected frames on Turn 2 (disallowed model, malformed JSON, binary frame) -> NONE may burn RPM slot 2!
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/forbidden","input":"no"}`))
	_, r1, _ := c.Read(ctx)
	if !strings.Contains(string(r1), `"model_not_allowed"`) {
		t.Fatalf("expected model_not_allowed, got %q", r1)
	}
	_ = c.Write(ctx, websocket.MessageBinary, []byte(`{"type":"response.create","model":"codex/forbidden","input":"bin"}`))
	_, r2, _ := c.Read(ctx)
	if !strings.Contains(string(r2), `"invalid_request"`) {
		t.Fatalf("expected invalid_request on binary frame, got %q", r2)
	}

	// Now valid Turn 2 MUST succeed immediately using RPM slot 2!
	if err := c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codex/gpt-5.4","input":"turn2"}`)); err != nil {
		t.Fatal(err)
	}
	_, t2Resp, err := c.Read(ctx)
	if err != nil || !strings.Contains(string(t2Resp), `"response.completed"`) {
		t.Fatalf("valid Turn 2 failed (rejected frames burned RPM?): %q err=%v", t2Resp, err)
	}
	if upFrameCount.Load() != 2 {
		t.Fatalf("expected exactly 2 upstream frames (turn1 + turn2), got %d", upFrameCount.Load())
	}
}

func TestHardCooldownNoProbeHeadersCatalogSkipAndWSInlineErrorQuarantine(t *testing.T) {
	// 1. Long 429 Retry-After (1800s) triggers noProbe -> 2nd HTTP call returns 429 with
	//    X-Should-Retry: false + Retry-After and ZERO upstream hits.
	var rlHits atomic.Int32
	rlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rlHits.Add(1)
		w.Header().Set("Retry-After", "1800")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"5h window exhausted"}}`)
	}))
	defer rlSrv.Close()

	// 2. Post-commit SSE inline TOS_VIOLATION quarantines account for 24h AND prevents
	//    /v1/models from probing the quarantined key upstream.
	var banChatHits, banModelsHits atomic.Int32
	banSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			banModelsHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"m1"}]}`)
			return
		}
		banChatHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"account_suspended due to TOS_VIOLATION\"}}\n\n")
	}))
	defer banSrv.Close()

	// 3. WebSocket terminal error frame (usage_limit_reached with resets_in_seconds=1800)
	//    triggers noProbe cooldown so the next WS connection is rejected with 0 upstream dials.
	var wsDials atomic.Int32
	wsUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/responses") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		wsDials.Add(1)
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		_, _, err = conn.Read(r.Context())
		if err != nil {
			return
		}
		_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"error","error":{"code":"usage_limit_reached","resets_in_seconds":1800}}`))
	}))
	defer wsUp.Close()

	cfg := config.DefaultConfig()
	cfg.Providers["rl"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: rlSrv.URL + "/v1"},
	}
	cfg.Providers["ban"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: banSrv.URL + "/v1"},
	}
	cfg.Providers["codexws"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Responses: wsUp.URL + "/v1"},
	}

	home := t.TempDir()
	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		Catalog:   catalog.NewService(home, nil),
		AuthToken: "tok",
		Getenv:    func(string) string { return "" },
	})
	defer func() { _ = h.Close() }()

	// Verify 1: long 429 blocks subsequent probe with X-Should-Retry: false + Retry-After.
	req1 := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"rl/m1","messages":[{"role":"user","content":"hi"}]}`))
	req1.Header.Set("Authorization", "Bearer tok")
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusTooManyRequests || rlHits.Load() != 1 {
		t.Fatalf("first long-429 = %d hits=%d", rec1.Code, rlHits.Load())
	}
	req2 := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"rl/m1","messages":[{"role":"user","content":"hi"}]}`))
	req2.Header.Set("Authorization", "Bearer tok")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusTooManyRequests || rlHits.Load() != 1 {
		t.Fatalf("second call probed long-429 account: code=%d hits=%d body=%s", rec2.Code, rlHits.Load(), rec2.Body.String())
	}
	if rec2.Header().Get("X-Should-Retry") != "false" || rec2.Header().Get("Retry-After") == "" {
		t.Fatalf("missing protective retry headers on blocked 429: headers=%+v", rec2.Header())
	}

	// Verify 2: post-commit SSE TOS_VIOLATION quarantines account and suppresses /v1/models probing.
	sseReq := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"ban/m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	sseReq.Header.Set("Authorization", "Bearer tok")
	sseRec := httptest.NewRecorder()
	h.ServeHTTP(sseRec, sseReq)
	if banChatHits.Load() != 1 {
		t.Fatalf("expected 1 SSE hit, got %d", banChatHits.Load())
	}
	afterBan := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"ban/m1","messages":[{"role":"user","content":"hi"}]}`))
	afterBan.Header.Set("Authorization", "Bearer tok")
	afterBanRec := httptest.NewRecorder()
	h.ServeHTTP(afterBanRec, afterBan)
	if afterBanRec.Code != http.StatusServiceUnavailable || banChatHits.Load() != 1 || afterBanRec.Header().Get("X-Should-Retry") != "false" {
		t.Fatalf("quarantined SSE ban was probed or missing headers: code=%d hits=%d hdr=%+v", afterBanRec.Code, banChatHits.Load(), afterBanRec.Header())
	}
	modReq := newLocalRequest(http.MethodGet, "/v1/models?refresh=1", nil)
	modReq.Header.Set("Authorization", "Bearer tok")
	modRec := httptest.NewRecorder()
	h.ServeHTTP(modRec, modReq)
	if modRec.Code != http.StatusOK || banModelsHits.Load() != 0 {
		t.Fatalf("/v1/models probed quarantined key: code=%d hits=%d", modRec.Code, banModelsHits.Load())
	}

	// Verify 3: WebSocket inline error frame triggers noProbe cooldown for subsequent WS connections.
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http") + "/v1/responses"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c1, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
	if err != nil {
		t.Fatalf("ws dial 1: %v", err)
	}
	_ = c1.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codexws/gpt-5","input":"hi"}`))
	_, errFrame, err := c1.Read(ctx)
	if err != nil || !strings.Contains(string(errFrame), "usage_limit_reached") {
		t.Fatalf("ws turn 1 error frame = %q err=%v", errFrame, err)
	}
	_ = c1.CloseNow()

	// Wait briefly for relay goroutine to settle cooldown, then dial a 2nd WS session.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.CooldownSnapshot()) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	c2, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
	if err != nil {
		t.Fatalf("ws dial 2: %v", err)
	}
	_ = c2.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codexws/gpt-5","input":"hi2"}`))
	_, blockedFrame, err := c2.Read(ctx)
	_ = c2.CloseNow()
	if err != nil || !strings.Contains(string(blockedFrame), "upstream_cooldown_active") {
		t.Fatalf("2nd WS session was not blocked by cooldown: %q err=%v", blockedFrame, err)
	}
	if wsDials.Load() != 1 {
		t.Fatalf("2nd WS session dialed quarantined upstream: dials=%d", wsDials.Load())
	}
}

func TestWSIncompleteNoCooldownTurn2SeqAfterResetAndAbruptSSEBan(t *testing.T) {
	// 1. WS Turn 1 returns response.incomplete (max_output_tokens) containing ban/billing text in
	//    model output -> MUST NOT cool down or quarantine.
	//    Then operator calls ResetCooldown (advancing recoveredSeq > dial seq), and Turn 2 returns
	//    a real TOS_VIOLATION error frame -> fresh per-turn seq MUST quarantine the account!
	var wsDials, wsTurns atomic.Int32
	wsUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/responses") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		wsDials.Add(1)
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			_, _, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			turn := wsTurns.Add(1)
			if turn == 1 {
				_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{
					"type": "response.incomplete",
					"response": {
						"status": "incomplete",
						"incomplete_details": {"reason": "max_output_tokens"},
						"output": [{"type":"message","content":[{"type":"output_text","text":"Handling TOS_VIOLATION and account_suspended and billing"}]}],
						"usage": {"input_tokens": 10, "output_tokens": 50}
					}
				}`))
				continue
			}
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"error","error":{"type":"permission_error","message":"account_suspended due to TOS_VIOLATION"}}`))
		}
	}))
	defer wsUp.Close()

	// 2. Post-commit SSE inline TOS_VIOLATION followed immediately by abrupt TCP close
	//    (hijack+close causing unexpected EOF) MUST still quarantine the key.
	var abruptHits atomic.Int32
	abruptSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		abruptHits.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("upstream ResponseWriter does not support Hijack")
			return
		}
		conn, bw, err := hj.Hijack()
		if err != nil {
			return
		}
		_, _ = bw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n")
		chunk1 := "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"
		chunk2 := "data: {\"error\":{\"message\":\"account_suspended due to TOS_VIOLATION\"}}\n\n"
		_, _ = fmt.Fprintf(bw, "%x\r\n%s\r\n%x\r\n%s\r\n", len(chunk1), chunk1, len(chunk2), chunk2)
		// Deliberately omit terminating 0\r\n\r\n chunk and sever TCP socket to trigger err != nil after commit.
		_ = bw.Flush()
		_ = conn.Close()
	}))
	defer abruptSrv.Close()

	cfg := config.DefaultConfig()
	cfg.Providers["codexws"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Responses: wsUp.URL + "/v1"},
	}
	cfg.Providers["abrupt"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: abruptSrv.URL + "/v1"},
	}
	h := gateway.NewHandler(gateway.Options{
		Snapshot:  config.NewSnapshot(cfg),
		AuthToken: "tok",
		Getenv:    func(string) string { return "" },
	})
	defer func() { _ = h.Close() }()

	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http") + "/v1/responses"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c1, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
	if err != nil {
		t.Fatalf("ws dial 1: %v", err)
	}
	_ = c1.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codexws/gpt-5","input":"hi"}`))
	_, incFrame, err := c1.Read(ctx)
	if err != nil || !strings.Contains(string(incFrame), `"response.incomplete"`) {
		t.Fatalf("turn 1 incomplete frame = %q err=%v", incFrame, err)
	}
	if snaps := h.CooldownSnapshot(); len(snaps) != 0 {
		t.Fatalf("response.incomplete falsely cooled down healthy account: %+v", snaps)
	}

	// Simulate an intervening cooldown reset while c1 stays open (bumps recoveredSeq past dial seq).
	h.ResetCooldown("codexws", "", "")

	// Turn 2 receives a genuine TOS_VIOLATION -> fresh per-turn seq MUST quarantine codexws.
	_ = c1.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codexws/gpt-5","input":"turn2"}`))
	_, errFrame, err := c1.Read(ctx)
	if err != nil || !strings.Contains(string(errFrame), "TOS_VIOLATION") {
		t.Fatalf("turn 2 error frame = %q err=%v", errFrame, err)
	}
	_ = c1.CloseNow()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.CooldownSnapshot()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if snaps := h.CooldownSnapshot(); len(snaps) == 0 || !snaps[0].Disabled {
		t.Fatalf("WS Turn 2 TOS_VIOLATION after ResetCooldown failed to quarantine account: %+v", snaps)
	}

	c2, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
	if err != nil {
		t.Fatalf("ws dial 2: %v", err)
	}
	_ = c2.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"codexws/gpt-5","input":"after"}`))
	_, blocked, err := c2.Read(ctx)
	_ = c2.CloseNow()
	if err != nil || !strings.Contains(string(blocked), "upstream_account_quarantined") || wsDials.Load() != 1 {
		t.Fatalf("2nd WS session after Turn 2 ban not quarantined: frame=%q err=%v dials=%d", blocked, err, wsDials.Load())
	}

	// Verify 2: abrupt TCP drop after post-commit inline TOS_VIOLATION still quarantines account.
	req1, _ := http.NewRequest(http.MethodPost, gwSrv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"abrupt/m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req1.Header.Set("Authorization", "Bearer tok")
	if resp1, err := gwSrv.Client().Do(req1); err == nil {
		_, _ = io.Copy(io.Discard, resp1.Body)
		_ = resp1.Body.Close()
	}
	req2 := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"abrupt/m1","messages":[{"role":"user","content":"hi2"}]}`))
	req2.Header.Set("Authorization", "Bearer tok")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusServiceUnavailable || abruptHits.Load() != 1 {
		t.Fatalf("abrupt SSE TOS_VIOLATION did not quarantine account: code=%d hits=%d body=%s", rec2.Code, abruptHits.Load(), rec2.Body.String())
	}
}

func TestUpstreamQuotaGuardFailoverRestartPersistenceWSAndUTLS(t *testing.T) {
	// 1. Multi-key pool with max_5h_requests=1 + SQLite persistence across Handler restart.
	var k1Hits, k2Hits atomic.Int32
	upSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer key-q1":
			k1Hits.Add(1)
		case "Bearer key-q2":
			k2Hits.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upstream-Proto", r.Proto)
		_, _ = io.WriteString(w, `{"id":"c1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	upSrv.EnableHTTP2 = true
	upSrv.StartTLS()
	defer upSrv.Close()

	// 2. WebSocket server verifying Turn 2 soft-quota blocking without touching upstream.
	var wsTurns atomic.Int32
	wsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		for {
			_, _, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			wsTurns.Add(1)
			_ = conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":10,"output_tokens":5}}}`))
		}
	}))
	defer wsSrv.Close()

	dbPath := filepath.Join(t.TempDir(), "usage.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	now := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	env := map[string]string{"KQ1": "key-q1", "KQ2": "key-q2"}
	cfg := config.DefaultConfig()
	cfg.Providers["sub"] = config.ProviderConfig{
		Max5hRequests:  1,
		TLSFingerprint: "chrome",
		Endpoints:      config.EndpointsConfig{Chat: upSrv.URL + "/v1"},
		Keys:           []config.KeyAccountConfig{{ID: "k1", APIKey: "${KQ1}"}, {ID: "k2", APIKey: "${KQ2}"}},
	}
	cfg.Providers["wsq"] = config.ProviderConfig{
		APIKey:    "none",
		MaxRPD:    1,
		Endpoints: config.EndpointsConfig{Responses: wsSrv.URL + "/v1"},
	}

	newH := func() *gateway.Handler {
		return gateway.NewHandler(gateway.Options{
			Snapshot:   config.NewSnapshot(cfg),
			Store:      st,
			AuthToken:  "tok",
			Getenv:     func(k string) string { return env[k] },
			HTTPClient: upSrv.Client(),
			Now:        nowFn,
		})
	}
	h1 := newH()

	postSub := func(h *gateway.Handler) *httptest.ResponseRecorder {
		req := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"sub/gpt-5","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer tok")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Request 1 hits k1 over uTLS HTTP/2; Request 2 seamlessly shifts to k2; Request 3 hits 429 upstream_quota_guard.
	r1 := postSub(h1)
	if r1.Code != http.StatusOK || r1.Header().Get("X-Upstream-Proto") != "HTTP/2.0" || k1Hits.Load() != 1 {
		t.Fatalf("req1 = code=%d proto=%q k1=%d", r1.Code, r1.Header().Get("X-Upstream-Proto"), k1Hits.Load())
	}
	r2 := postSub(h1)
	if r2.Code != http.StatusOK || k2Hits.Load() != 1 {
		t.Fatalf("req2 did not shift to k2: code=%d k1=%d k2=%d", r2.Code, k1Hits.Load(), k2Hits.Load())
	}
	r3 := postSub(h1)
	if r3.Code != http.StatusTooManyRequests || !strings.Contains(r3.Body.String(), "upstream_quota_guard") || r3.Header().Get("X-Should-Retry") != "false" || r3.Header().Get("Retry-After") == "" {
		t.Fatalf("req3 expected 429 upstream_quota_guard: code=%d hdr=%+v body=%s", r3.Code, r3.Header(), r3.Body.String())
	}
	if len(h1.CooldownSnapshot()) != 0 {
		t.Fatalf("local quota guard polluted upstream failure cooldowns: %+v", h1.CooldownSnapshot())
	}

	// WebSocket Turn 1 consumes MaxRPD=1; Turn 2 is blocked locally as upstream_quota_guard with 0 upstream hits.
	gwSrv := httptest.NewServer(h1)
	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http") + "/v1/responses"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"wsq/gpt-5","input":"t1"}`))
	_, t1Resp, err := c.Read(ctx)
	if err != nil || !strings.Contains(string(t1Resp), `"response.completed"`) {
		t.Fatalf("ws turn1 = %q err=%v", t1Resp, err)
	}
	_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"wsq/gpt-5","input":"t2"}`))
	_, t2Resp, err := c.Read(ctx)
	_ = c.CloseNow()
	gwSrv.Close()
	if err != nil || !strings.Contains(string(t2Resp), `"upstream_quota_guard"`) || wsTurns.Load() != 1 {
		t.Fatalf("ws turn2 not blocked by MaxRPD=1: resp=%q err=%v turns=%d", t2Resp, err, wsTurns.Load())
	}
	_ = h1.Close()

	// Simulated daemon restart: fresh Handler backed by same SQLite usage.db MUST keep sub blocked with 0 upstream hits.
	h2 := newH()
	defer func() { _ = h2.Close() }()
	r4 := postSub(h2)
	if r4.Code != http.StatusTooManyRequests || !strings.Contains(r4.Body.String(), "upstream_quota_guard") || k1Hits.Load() != 1 || k2Hits.Load() != 1 {
		t.Fatalf("restarted handler did not restore SQLite 5h quota: code=%d k1=%d k2=%d body=%s", r4.Code, k1Hits.Load(), k2Hits.Load(), r4.Body.String())
	}
}

func TestQuotaGuardLastSlotRaceCountTokensExclusionAndWSFailoverError(t *testing.T) {
	// 1. P0-2: Concurrent HTTP & WS last-slot ReserveOne race on single key MUST return 429 / upstream_quota_guard (NEVER silent 200 OK).
	gate := make(chan struct{})
	var httpHits atomic.Int32
	slowUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"input_tokens":5}`)
			return
		}
		httpHits.Add(1)
		<-gate
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"ok","choices":[{"message":{"content":"won"}}],"usage":{"prompt_tokens":5,"completion_tokens":5}}`)
	}))
	defer slowUp.Close()

	// 2. P2-3: WS k1 handshake fails 502 while k2 is already quota-exhausted -> client sees upstream_error (NOT upstream_quota_guard).
	wsUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer ws-k1" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		for {
			_, _, err := c.Read(r.Context())
			if err != nil {
				return
			}
			_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":5,"output_tokens":5}}}`))
		}
	}))
	defer wsUp.Close()

	st, err := store.Open(filepath.Join(t.TempDir(), "race.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	env := map[string]string{"WSK1": "ws-k1", "WSK2": "ws-k2"}
	cfg := config.DefaultConfig()
	cfg.Providers["single"] = config.ProviderConfig{
		APIKey:        "none",
		Max5hRequests: 1,
		Endpoints:     config.EndpointsConfig{Chat: slowUp.URL + "/v1", Anthropic: slowUp.URL},
	}
	k1RPD, k2RPD := 5, 1
	cfg.Providers["wsfail"] = config.ProviderConfig{
		Endpoints: config.EndpointsConfig{Responses: wsUp.URL + "/v1"},
		Keys: []config.KeyAccountConfig{
			{ID: "k1", APIKey: "${WSK1}", MaxRPD: &k1RPD},
			{ID: "k2", APIKey: "${WSK2}", MaxRPD: &k2RPD},
		},
	}
	wsRaceGate := make(chan struct{})
	wsRaceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		_, _, err = c.Read(r.Context())
		if err != nil {
			return
		}
		<-wsRaceGate
		_ = c.Write(r.Context(), websocket.MessageText, []byte(`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":5,"output_tokens":5}}}`))
	}))
	defer wsRaceSrv.Close()
	cfg.Providers["wsrace"] = config.ProviderConfig{
		APIKey:    "none",
		MaxRPD:    1,
		Endpoints: config.EndpointsConfig{Responses: wsRaceSrv.URL + "/v1"},
	}
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	newH := func() *gateway.Handler {
		return gateway.NewHandler(gateway.Options{
			Snapshot:  config.NewSnapshot(cfg),
			Store:     st,
			AuthToken: "tok",
			Getenv:    func(k string) string { return env[k] },
			Now:       func() time.Time { return now },
		})
	}
	h := newH()

	// P1-3: 3 count_tokens calls MUST NOT consume single's Max5hRequests=1 across restart!
	for range 3 {
		ctReq := newLocalRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(`{"model":"single/m1","messages":[{"role":"user","content":"hi"}]}`))
		ctReq.Header.Set("Authorization", "Bearer tok")
		ctRec := httptest.NewRecorder()
		h.ServeHTTP(ctRec, ctReq)
		if ctRec.Code != http.StatusOK {
			t.Fatalf("count_tokens status = %d, want 200", ctRec.Code)
		}
	}
	_ = h.Close()

	// Restart handler from same SQLite DB -> single MUST still have its 1 generation slot available!
	h = newH()
	defer func() { _ = h.Close() }()

	// Launch 8 concurrent HTTP requests for the single remaining slot: 1 wins 200 OK, ALL 7 others MUST get 429 upstream_quota_guard!
	const nConc = 8
	recs := make([]*httptest.ResponseRecorder, nConc)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range nConc {
		recs[i] = httptest.NewRecorder()
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			req := newLocalRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"single/m1","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer tok")
			h.ServeHTTP(recs[idx], req)
		}(i)
	}
	close(start)
	time.Sleep(60 * time.Millisecond)
	close(gate)
	wg.Wait()

	okCount, quota429Count := 0, 0
	for i, rec := range recs {
		switch rec.Code {
		case http.StatusOK:
			if !strings.Contains(rec.Body.String(), "won") {
				t.Fatalf("req %d returned silent empty 200 OK: body=%q", i, rec.Body.String())
			}
			okCount++
		case http.StatusTooManyRequests:
			if !strings.Contains(rec.Body.String(), "upstream_quota_guard") || rec.Header().Get("X-Should-Retry") != "false" || rec.Header().Get("Retry-After") == "" {
				t.Fatalf("req %d 429 missing quota guard contract: hdr=%+v body=%s", i, rec.Header(), rec.Body.String())
			}
			quota429Count++
		default:
			t.Fatalf("req %d unexpected status %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if okCount != 1 || quota429Count != nConc-1 || httpHits.Load() != 1 {
		t.Fatalf("concurrent last-slot race = ok:%d quota429:%d hits:%d, want 1,%d,1", okCount, quota429Count, httpHits.Load(), nConc-1)
	}

	// Verify P2-3: exhaust wsfail#k2 first, then reset cooldown so wsfail tries k1 (502) -> MUST report upstream_error (not upstream_quota_guard).
	gwSrv := httptest.NewServer(h)
	defer gwSrv.Close()
	wsURL := "ws" + strings.TrimPrefix(gwSrv.URL, "http") + "/v1/responses"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Session 1: k1 fails 502, fails over to k2 which succeeds and consumes k2's MaxRPD=1.
	c1, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = c1.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"wsfail/gpt-5","input":"t1"}`))
	_, f1, err := c1.Read(ctx)
	_ = c1.CloseNow()
	if err != nil || !strings.Contains(string(f1), `"response.completed"`) {
		t.Fatalf("ws session 1 failed: frame=%q err=%v", f1, err)
	}

	// Reset cooldown on k1 so Session 2 tries k1 (502) while k2 is quota-exhausted.
	h.ResetCooldown("wsfail", "k1", "")
	c2, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
	if err != nil {
		t.Fatal(err)
	}
	_ = c2.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"wsfail/gpt-5","input":"t2"}`))
	_, f2, err := c2.Read(ctx)
	_ = c2.CloseNow()
	if err != nil || !strings.Contains(string(f2), `"upstream_error"`) || strings.Contains(string(f2), `"upstream_quota_guard"`) {
		t.Fatalf("ws session 2 masked k1 handshake failure: frame=%q err=%v", f2, err)
	}

	// Verify P0-2 on WebSocket: concurrent last-slot WS race returns 1 response.completed and N-1 upstream_quota_guard (NEVER upstream_error).
	const wsConc = 4
	wsFrames := make([]string, wsConc)
	var wsWG sync.WaitGroup
	wsStart := make(chan struct{})
	for i := range wsConc {
		wsWG.Add(1)
		go func(idx int) {
			defer wsWG.Done()
			c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer tok"}}})
			if err != nil {
				wsFrames[idx] = "dial_err:" + err.Error()
				return
			}
			defer func() { _ = c.CloseNow() }()
			<-wsStart
			_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"response.create","model":"wsrace/gpt-5","input":"race"}`))
			_, frame, err := c.Read(ctx)
			if err != nil {
				wsFrames[idx] = "read_err:" + err.Error()
				return
			}
			wsFrames[idx] = string(frame)
		}(i)
	}
	close(wsStart)
	time.Sleep(60 * time.Millisecond)
	close(wsRaceGate)
	wsWG.Wait()

	wsOK, wsQuota := 0, 0
	for i, f := range wsFrames {
		switch {
		case strings.Contains(f, `"response.completed"`):
			wsOK++
		case strings.Contains(f, `"upstream_quota_guard"`):
			wsQuota++
		default:
			t.Fatalf("ws concurrent race[%d] unexpected frame: %q", i, f)
		}
	}
	if wsOK != 1 || wsQuota != wsConc-1 {
		t.Fatalf("ws concurrent last-slot race = ok:%d quota:%d, want 1,%d", wsOK, wsQuota, wsConc-1)
	}
}

func TestGatewayAuthHintsAndRejectCallback(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	roKey, roSecret, err := st.CreateClientKey(store.CreateKeyInput{Name: "ro", Role: "readonly"})
	if err != nil {
		t.Fatal(err)
	}
	userKey, userSecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name:          "scoped",
		Role:          "user",
		AllowedModels: []string{"openai/*"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var rejects []gateway.AuthRejectEvent
	onReject := func(ev gateway.AuthRejectEvent) {
		mu.Lock()
		rejects = append(rejects, ev)
		mu.Unlock()
	}

	localCfg := config.DefaultConfig()
	localHandler := gateway.NewHandler(gateway.Options{
		Snapshot:     config.NewSnapshot(localCfg),
		Store:        st,
		AuthToken:    "local-secret-tok",
		OnAuthReject: onReject,
	})
	defer func() { _ = localHandler.Close() }()

	// 1. Local loopback 401 includes CLI setup hint and emits OnAuthReject without query secrets.
	req401 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions?key=bad-query-secret-123", strings.NewReader(`{}`))
	req401.RemoteAddr = "127.0.0.1:54321"
	req401 = req401.WithContext(foundation.WithRequestID(req401.Context(), "req-local-401"))
	rec401 := httptest.NewRecorder()
	localHandler.ServeHTTP(rec401, req401)
	if rec401.Code != http.StatusUnauthorized || !strings.Contains(rec401.Body.String(), "tea-ai key create") {
		t.Fatalf("local 401 = %d body=%s, want local hint", rec401.Code, rec401.Body.String())
	}

	// 2. Readonly key 403 on generation, user key 403 on model_not_allowed & status.
	reqRO := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-5"}`))
	reqRO.Header.Set("Authorization", "Bearer "+roSecret)
	reqRO = reqRO.WithContext(foundation.WithRequestID(reqRO.Context(), "req-ro-403"))
	recRO := httptest.NewRecorder()
	localHandler.ServeHTTP(recRO, reqRO)
	if recRO.Code != http.StatusForbidden {
		t.Fatalf("readonly generate = %d, want 403", recRO.Code)
	}

	reqModel := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-chat"}`))
	reqModel.Header.Set("Authorization", "Bearer "+userSecret)
	reqModel = reqModel.WithContext(foundation.WithRequestID(reqModel.Context(), "req-model-403"))
	recModel := httptest.NewRecorder()
	localHandler.ServeHTTP(recModel, reqModel)
	if recModel.Code != http.StatusForbidden {
		t.Fatalf("disallowed model = %d, want 403", recModel.Code)
	}

	reqStatus := httptest.NewRequest(http.MethodGet, "/v1/tea-ai/status", nil)
	reqStatus.Header.Set("Authorization", "Bearer "+userSecret)
	reqStatus = reqStatus.WithContext(foundation.WithRequestID(reqStatus.Context(), "req-status-403"))
	recStatus := httptest.NewRecorder()
	localHandler.ServeHTTP(recStatus, reqStatus)
	if recStatus.Code != http.StatusForbidden {
		t.Fatalf("user status = %d, want 403", recStatus.Code)
	}

	mu.Lock()
	got := append([]gateway.AuthRejectEvent(nil), rejects...)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("expected 4 reject events, got %+v", got)
	}
	if got[0].RequestID != "req-local-401" || got[0].Path != "/v1/chat/completions" || strings.Contains(got[0].Path, "bad-query-secret-123") {
		t.Fatalf("unexpected 401 reject event: %+v", got[0])
	}
	if got[1].ClientKeyID != roKey.ID || got[1].Reason != "readonly_generate_forbidden" {
		t.Fatalf("unexpected ro 403 event: %+v", got[1])
	}
	if got[2].ClientKeyID != userKey.ID || got[2].Reason != "model_not_allowed" {
		t.Fatalf("unexpected model 403 event: %+v", got[2])
	}
	if got[3].ClientKeyID != userKey.ID || got[3].Reason != "role_status_forbidden" {
		t.Fatalf("unexpected status 403 event: %+v", got[3])
	}

	// 3. Remote mode must NOT expose local CLI hint on 401 even for loopback peer (reverse proxy).
	remoteCfg := config.DefaultConfig()
	remoteCfg.Server.AllowRemote = true
	remoteHandler := gateway.NewHandler(gateway.Options{
		Snapshot: config.NewSnapshot(remoteCfg),
		Store:    st,
	})
	defer func() { _ = remoteHandler.Close() }()

	reqRemote := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{}`))
	reqRemote.RemoteAddr = "127.0.0.1:54321"
	recRemote := httptest.NewRecorder()
	remoteHandler.ServeHTTP(recRemote, reqRemote)
	if recRemote.Code != http.StatusUnauthorized || strings.Contains(recRemote.Body.String(), "tea-ai key create") {
		t.Fatalf("remote 401 leaked local hint: code=%d body=%s", recRemote.Code, recRemote.Body.String())
	}
}
