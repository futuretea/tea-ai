package daemon_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
	"github.com/futuretea/tea-ai/internal/store"
)

// TestScenarioAGoldenReverseProxyAndAntiBanTransparency locks the full Scenario A
// contract end-to-end:
//
//	tea (client) -> reverse proxy (loopback) -> tea-ai (allow_remote + trusted_proxies)
//	                                              -> cpa / magpie (passthrough_only: true)
func TestScenarioAGoldenReverseProxyAndAntiBanTransparency(t *testing.T) {
	baseline := runtime.NumGoroutine()
	var cpaHits, magpieHits atomic.Int32
	var capMu sync.Mutex
	var cpaSeenBody string
	var cpaSeenHeaders http.Header
	var cpaHadUA bool
	var cpaReturn429 atomic.Bool

	cpaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.4"},{"id":"grok-4"},{"id":"claude-sonnet-4-6:thinking"},{"id":"gemini-2.5-pro:free"}]}`))
			return
		}
		cpaHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		capMu.Lock()
		cpaSeenBody = string(raw)
		cpaSeenHeaders = r.Header.Clone()
		_, cpaHadUA = r.Header["User-Agent"]
		capMu.Unlock()
		if cpaReturn429.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "1800")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"codex quota reached"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"ok\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":10,\"output_tokens\":4}}}\n\n")
	}))
	defer cpaSrv.Close()

	magpieSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"anthropic/claude-opus-4-6","context_window":1000000,"reasoning":true,"reasoning_levels":["low","high","max"],"modalities":{"input":["text","image"]},"native_endpoints":["/v1/messages"]}]}`))
			return
		}
		magpieHits.Add(1)
		http.NotFound(w, r)
	}))
	defer magpieSrv.Close()

	home := t.TempDir()
	st, err := store.Open(filepath.Join(home, "usage.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	_, clientSecret, err := st.CreateClientKey(store.CreateKeyInput{Name: "local-tea", Role: "admin"})
	if err != nil {
		t.Fatal(err)
	}

	cfg := config.DefaultConfig()
	cfg.Server.AllowRemote = true
	cfg.Server.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	cfg.Providers["cpa"] = config.ProviderConfig{
		APIKey:          "none",
		PassthroughOnly: true,
		Endpoints: config.EndpointsConfig{
			Chat:      cpaSrv.URL + "/v1",
			Responses: cpaSrv.URL + "/v1",
			Anthropic: cpaSrv.URL,
			Gemini:    cpaSrv.URL + "/v1beta",
		},
	}
	cfg.Providers["magpie"] = config.ProviderConfig{
		APIKey:          "none",
		PassthroughOnly: true,
		Endpoints: config.EndpointsConfig{
			Anthropic: magpieSrv.URL,
			Responses: magpieSrv.URL + "/v1",
		},
	}

	catSvc := catalog.NewService(home, cpaSrv.Client())
	var gwRef *gateway.Handler
	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:          home,
		ListenAddr:       "127.0.0.1:0",
		AllowRemote:      true,
		ManagementSecret: "mgmt-golden-secret",
		TrustedProxies:   cfg.Server.TrustedProxies,
		Version:          "0.6.2-golden",
		OnReload: func(context.Context) (bool, error) { return true, nil },
		OnBeforeShutdown: func() {
			if gwRef != nil {
				gwRef.CloseEvents()
			}
		},
		OnShutdown: func() error {
			if gwRef != nil {
				return gwRef.Close()
			}
			return nil
		},
		BuildHandler: func(token string) http.Handler {
			gwRef = gateway.NewHandler(gateway.Options{
				Snapshot:  config.NewSnapshot(cfg),
				Catalog:   catSvc,
				Store:     st,
				AuthToken: token,
				Version:   "0.6.2-golden",
			})
			return gwRef
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	pubBase := "http://" + srv.ListenAddr()
	ctrlBase := "http://" + srv.Meta().Addr
	if pubBase == ctrlBase {
		t.Fatalf("allow_remote loopback failed to isolate control listener")
	}

	// 1. /v1/models via public reverse-proxied port with tea_sk_* preserves per-model native_endpoints & metadata.
	modelsReq, _ := http.NewRequest(http.MethodGet, pubBase+"/v1/models?refresh=1", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+clientSecret)
	modelsReq.Header.Set("X-Forwarded-For", "203.0.113.10")
	modelsResp, err := http.DefaultClient.Do(modelsReq)
	if err != nil {
		t.Fatal(err)
	}
	var modelsPayload struct {
		Data []catalog.ModelEntry `json:"data"`
	}
	if err := json.NewDecoder(modelsResp.Body).Decode(&modelsPayload); err != nil {
		_ = modelsResp.Body.Close()
		t.Fatal(err)
	}
	_ = modelsResp.Body.Close()
	byID := make(map[string]catalog.ModelEntry, len(modelsPayload.Data))
	for _, m := range modelsPayload.Data {
		byID[m.ID] = m
	}
	if !slices.Equal(byID["cpa/claude-sonnet-4-6:thinking"].NativeEndpoints, []string{"/v1/messages"}) {
		t.Fatalf("cpa Claude native_endpoints = %v", byID["cpa/claude-sonnet-4-6:thinking"].NativeEndpoints)
	}
	if !slices.Equal(byID["cpa/gemini-2.5-pro:free"].NativeEndpoints, []string{"/v1beta/models"}) {
		t.Fatalf("cpa Gemini native_endpoints = %v", byID["cpa/gemini-2.5-pro:free"].NativeEndpoints)
	}
	if !slices.Equal(byID["magpie/anthropic/claude-opus-4-6"].NativeEndpoints, []string{"/v1/messages"}) {
		t.Fatalf("magpie Claude native_endpoints = %v", byID["magpie/anthropic/claude-opus-4-6"].NativeEndpoints)
	}

	// 2. Native passthrough through simulated Nginx preserves request body bytes,
	//    strips reverse-proxy/CF/browser headers, suppresses Go-http-client/1.1,
	//    preserves Session_id, and sets X-Accel-Buffering: no on SSE.
	rawInBody := `{"model":"cpa/gpt-5.4","stream":true,"prompt_cache_key":"sess-abc","x_unknown":{"z":1,"a":2},"input":[{"role":"user","content":"hi"}]}`
	req, _ := http.NewRequest(http.MethodPost, pubBase+"/v1/responses", strings.NewReader(rawInBody))
	req.Header["User-Agent"] = []string{""} // simulate caller with no User-Agent
	req.Header.Set("Authorization", "Bearer "+clientSecret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-For", "203.0.113.10")
	req.Header.Set("X-Forwarded-Host", "proxy.example.com")
	req.Header.Set("CF-Access-Jwt-Assertion", "secret-jwt")
	req.Header.Set("Cookie", "sid=secret")
	req.Header.Set("Origin", "https://proxy.example.com")
	req.Header.Set("Session_id", "codex-sess-42")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("SSE response status=%d x-accel-buffering=%q", resp.StatusCode, resp.Header.Get("X-Accel-Buffering"))
	}
	wantBody := strings.Replace(rawInBody, `"cpa/gpt-5.4"`, `"gpt-5.4"`, 1)
	capMu.Lock()
	gotBody, gotHeaders, gotHadUA := cpaSeenBody, cpaSeenHeaders.Clone(), cpaHadUA
	capMu.Unlock()
	if cpaHits.Load() != 1 || gotBody != wantBody {
		t.Fatalf("native passthrough mismatch: hits=%d\ngot:  %s\nwant: %s", cpaHits.Load(), gotBody, wantBody)
	}
	if gotHadUA {
		t.Fatalf("Go fabricated User-Agent upstream: %v", gotHeaders["User-Agent"])
	}
	if gotHeaders.Get("Session_id") != "codex-sess-42" {
		t.Fatalf("Session_id lost: %+v", gotHeaders)
	}
	for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "CF-Access-Jwt-Assertion", "Cookie", "Origin", "Authorization"} {
		if got := gotHeaders.Get(h); got != "" {
			t.Fatalf("header %s leaked to cpa: %q", h, got)
		}
	}

	// 3. Cross-protocol request to passthrough_only magpie (no /v1/chat/completions) returns 400 with 0 upstream hits.
	crossReq, _ := http.NewRequest(http.MethodPost, pubBase+"/v1/chat/completions", strings.NewReader(`{"model":"magpie/anthropic/claude-opus-4-6","messages":[{"role":"user","content":"hi"}]}`))
	crossReq.Header.Set("Authorization", "Bearer "+clientSecret)
	crossResp, err := http.DefaultClient.Do(crossReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusBadRequest || magpieHits.Load() != 0 {
		t.Fatalf("cross-protocol on passthrough_only magpie = %d hits=%d, want 400 and 0 hits", crossResp.StatusCode, magpieHits.Load())
	}

	// 4. 429 from passthrough_only cpa preserves Retry-After: 1800, sets X-Should-Retry: false, and creates 0 cooldowns.
	cpaReturn429.Store(true)
	rlReq, _ := http.NewRequest(http.MethodPost, pubBase+"/v1/responses", strings.NewReader(`{"model":"cpa/gpt-5.4","input":"hi"}`))
	rlReq.Header.Set("Authorization", "Bearer "+clientSecret)
	rlResp, err := http.DefaultClient.Do(rlReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = rlResp.Body.Close()
	if cpaHits.Load() != 2 || rlResp.StatusCode != http.StatusTooManyRequests || rlResp.Header.Get("Retry-After") != "1800" || rlResp.Header.Get("X-Should-Retry") != "false" {
		t.Fatalf("passthrough_only 429 mismatch: hits=%d status=%d retry-after=%q x-should-retry=%q",
			cpaHits.Load(), rlResp.StatusCode, rlResp.Header.Get("Retry-After"), rlResp.Header.Get("X-Should-Retry"))
	}
	if len(gwRef.Cooldown().Snapshot()) != 0 {
		t.Fatalf("passthrough_only provider unexpectedly cooled down: %+v", gwRef.Cooldown().Snapshot())
	}

	// 5. Public listener rejects daemon.json token; external IP ban never locks out local CLI on ctrlListener.
	leakReq, _ := http.NewRequest(http.MethodGet, pubBase+"/v1/models", nil)
	leakReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	leakResp, err := http.DefaultClient.Do(leakReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = leakResp.Body.Close()
	if leakResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("public reverse-proxied listener accepted daemon.json token: %d", leakResp.StatusCode)
	}
	for i := range 5 {
		bad, _ := http.NewRequest(http.MethodGet, pubBase+"/_internal/health", nil)
		bad.Header.Set("Authorization", "Bearer wrong")
		bad.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.99")
		r, err := http.DefaultClient.Do(bad)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if i == 4 && r.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("attacker IP not banned on 5th attempt: %d", r.StatusCode)
		}
	}
	if ok, err := daemon.ReloadRunning(context.Background(), home); err != nil || !ok {
		t.Fatalf("local CLI blocked by public IP ban: ok=%v err=%v", ok, err)
	}

	// 6. Clean shutdown leaves zero leaked goroutines.
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	_ = st.Close()
	cpaSrv.Close()
	magpieSrv.Close()
	http.DefaultClient.CloseIdleConnections()
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}
