package gateway_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/gateway"
)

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

	// OpenAI Chat client invokes Anthropic-only provider with (high) thinking suffix!
	reqBody := `{"model":"anth/claude-sonnet-4-6(high)","top_p":0.9,"messages":[{"role":"user","content":"hello"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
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

	// Unknown field x_vendor_flag must survive byte-identically on native fast-path.
	reqBody := `{"model":"oa/gpt-5","x_vendor_flag":{"k":1},"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(reqBody))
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

	// Malformed JSON to Gemini endpoint targeting Anthropic-only provider -> 400 and 0 cooldowns.
	req := httptest.NewRequest(http.MethodPost, "/v1beta/models/anth/claude-sonnet-4-6:generateContent", strings.NewReader("{bad json"))
	req.Header.Set("Authorization", "Bearer tok")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed cross-protocol body status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if snaps := h.Cooldown().Snapshot(); len(snaps) != 0 {
		t.Fatalf("invalid client request improperly cooled upstream: %+v", snaps)
	}

	// Non-generation Gemini action (:countTokens) must NOT cross-translate onto Anthropic-only provider.
	ctReq := httptest.NewRequest(http.MethodPost, "/v1beta/models/anth/claude-sonnet-4-6:countTokens", strings.NewReader(`{"contents":[]}`))
	ctReq.Header.Set("Authorization", "Bearer tok")
	ctRec := httptest.NewRecorder()
	h.ServeHTTP(ctRec, ctReq)
	if ctRec.Code != http.StatusBadRequest {
		t.Fatalf("Gemini :countTokens on Anthropic-only provider status = %d, want 400", ctRec.Code)
	}
}
