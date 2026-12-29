package gateway_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/gateway"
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
