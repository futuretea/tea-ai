package catalog_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
)

func TestFormatPerTokenDecimalAvoidsScientificNotation(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{0.3, "0.0000003"},
		{3.0, "0.000003"},
		{15.0, "0.000015"},
		{0.125, "0.000000125"},
		{0, ""},
		{-1, ""},
	}
	for _, tc := range cases {
		got := catalog.FormatPerTokenDecimal(tc.in)
		if got != tc.want {
			t.Fatalf("FormatPerTokenDecimal(%v) = %q, want %q", tc.in, got, tc.want)
		}
		if strings.ContainsAny(got, "eE") {
			t.Fatalf("FormatPerTokenDecimal(%v) emitted scientific notation: %q", tc.in, got)
		}
	}
}

func TestListModelsDecoratesUpstreamWithMetadataOverridesAndNativeEndpoints(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-6"}]}`))
	}))
	defer srv.Close()

	customOut := 20.0
	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"anthropic": {
			Preset: "anthropic",
			APIKey: "none",
			Endpoints: config.EndpointsConfig{
				Anthropic: srv.URL,
			},
			Models: map[string]config.ModelOverride{
				"claude-sonnet-4-6": {
					Pricing: &config.ModelPricingOverride{Output: &customOut},
				},
			},
		},
	}

	svc := catalog.NewService(t.TempDir(), srv.Client())
	models := svc.ListModels(context.Background(), cfg, nil, true)
	if len(models) != 1 {
		t.Fatalf("got %d models, want 1", len(models))
	}
	m := models[0]
	if m.ID != "anthropic/claude-sonnet-4-6" || m.OwnedBy != "anthropic" {
		t.Fatalf("unexpected model identity: %+v", m)
	}
	if !slices.Equal(m.NativeEndpoints, []string{"/v1/messages"}) {
		t.Fatalf("native_endpoints = %v, want [/v1/messages]", m.NativeEndpoints)
	}
	if m.ContextLength != 200000 || !m.Reasoning || len(m.ReasoningLevels) == 0 {
		t.Fatalf("metadata decoration missing: %+v", m)
	}
	if m.Pricing == nil || m.Pricing.Prompt != "0.000003" || m.Pricing.Completion != "0.00002" {
		t.Fatalf("pricing = %+v, want prompt=0.000003 completion=0.00002", m.Pricing)
	}
}

func TestCatalogFetchFailurePreservesLastGoodCache(t *testing.T) {
	var failMode atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failMode.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"},{"id":"gpt-5-mini"}]}`))
	}))
	defer srv.Close()

	home := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"openai": {
			Preset: "openai",
			APIKey: "none",
			Endpoints: config.EndpointsConfig{
				Chat:      srv.URL + "/v1",
				Responses: srv.URL + "/v1",
			},
		},
	}

	svc := catalog.NewService(home, srv.Client())
	first := svc.ListModels(context.Background(), cfg, nil, true)
	if len(first) != 2 {
		t.Fatalf("initial fetch = %d models, want 2", len(first))
	}

	// Upstream starts returning 500 -> force refresh must preserve cached 2 models.
	failMode.Store(true)
	second := svc.ListModels(context.Background(), cfg, nil, true)
	if len(second) != 2 {
		t.Fatalf("fallback after 500 = %d models, want preserved 2", len(second))
	}
}

func TestListModelsEmitsRouteGroupsAndAuthOverridesHeaders(t *testing.T) {
	var seenP1Auth, seenP1Custom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/p1/v1/models" {
			seenP1Auth = r.Header.Get("Authorization")
			seenP1Custom = r.Header.Get("X-Custom")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5"}]}`))
	}))
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"p1": {
			APIKey: "${K1}",
			Endpoints: config.EndpointsConfig{
				Chat:      srv.URL + "/p1/v1",
				Responses: srv.URL + "/p1/v1",
			},
			Headers: map[string]string{"X-Custom": "yes"},
		},
		"p2": {
			APIKey: "${K2}",
			Endpoints: config.EndpointsConfig{
				Chat: srv.URL + "/p2/v1",
			},
		},
	}
	cfg.Groups["daily"] = config.RouteGroupConfig{
		Name:     "Daily",
		Strategy: "rotate",
		Members:  []string{"p1/gpt-5", "p2/gpt-5"},
	}

	svc := catalog.NewService(t.TempDir(), srv.Client())
	models := svc.ListModels(context.Background(), cfg, func(string, config.ProviderConfig) (string, error) {
		return "resolved-token", nil
	}, true)

	if seenP1Auth != "Bearer resolved-token" || seenP1Custom != "yes" {
		t.Fatalf("headers mismatch: auth=%q custom=%q", seenP1Auth, seenP1Custom)
	}

	var found *catalog.ModelEntry
	for i := range models {
		if models[i].ID == "group/daily" {
			found = &models[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("expected group/daily in ListModels, got %+v", models)
	}
	if found.OwnedBy != "group" || found.DisplayName != "Daily" {
		t.Fatalf("unexpected group entry metadata: %+v", found)
	}
	if !slices.Equal(found.NativeEndpoints, []string{"/v1/chat/completions"}) {
		t.Fatalf("group native_endpoints = %v, want [/v1/chat/completions]", found.NativeEndpoints)
	}
}

func TestCatalogAggregatorPerModelNativeEndpointsMetadataAndProxyURL(t *testing.T) {
	// 1. Multi-endpoint aggregator omitting native_endpoints (cpa-like) narrows per model family;
	//    aggregator providing per-model native_endpoints & metadata (magpie-like) preserves & intersects them.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cpa/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-6"},{"id":"fable-5-1"},{"id":"anthropic/claude-sonnet-4-6:thinking"},{"id":"us.anthropic.claude-sonnet-4-6-v1:0"},{"id":"bedrock:claude-3-7-sonnet-v1:0"},{"id":"google/gemini-2.5-pro:free"},{"id":"gemini-2.5-pro"},{"id":"gpt-5.4"},{"id":"gpt-5:latest"},{"id":"chatgpt-4o-latest"},{"id":"grok-4"},{"id":"deepseek-v3"},{"id":"glm-5"},{"id":"qwen3-coder-plus"},{"id":"kimi-k2.5"},{"id":"minimax-m2"}]}`))
		case "/magpie/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"anthropic/claude-opus-4-6","context_window":1000000,"reasoning":true,"reasoning_levels":["low","high","max"],"modalities":{"input":["text","image"]},"native_endpoints":["/v1/messages","/v1/chat/completions"]},{"id":"claude-sonnet-4-6","reasoning":false,"native_endpoints":["/v1/chat/completions"]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"cpa": {
			APIKey: "none",
			Endpoints: config.EndpointsConfig{
				Chat:      srv.URL + "/cpa/v1",
				Responses: srv.URL + "/cpa/v1",
				Anthropic: srv.URL + "/cpa",
				Gemini:    srv.URL + "/cpa/v1beta",
			},
		},
		"magpie": {
			APIKey: "none",
			Endpoints: config.EndpointsConfig{
				Anthropic: srv.URL + "/magpie",
				Responses: srv.URL + "/magpie/v1",
			},
		},
	}
	cfg.Groups["claude-best"] = config.RouteGroupConfig{
		Strategy: "order",
		Members:  []string{"cpa/claude-sonnet-4-6", "magpie/anthropic/claude-opus-4-6"},
	}

	svc := catalog.NewService(t.TempDir(), srv.Client())
	models := svc.ListModels(context.Background(), cfg, nil, true)
	byID := make(map[string]catalog.ModelEntry, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}

	for _, claudeID := range []string{
		"cpa/claude-sonnet-4-6",
		"cpa/fable-5-1",
		"cpa/anthropic/claude-sonnet-4-6:thinking",
		"cpa/us.anthropic.claude-sonnet-4-6-v1:0",
		"cpa/bedrock:claude-3-7-sonnet-v1:0",
	} {
		if got := byID[claudeID].NativeEndpoints; !slices.Equal(got, []string{"/v1/messages"}) {
			t.Fatalf("%s native_endpoints = %v, want [/v1/messages]", claudeID, got)
		}
	}
	for _, gemID := range []string{"cpa/gemini-2.5-pro", "cpa/google/gemini-2.5-pro:free"} {
		if got := byID[gemID].NativeEndpoints; !slices.Equal(got, []string{"/v1beta/models"}) {
			t.Fatalf("%s native_endpoints = %v, want [/v1beta/models]", gemID, got)
		}
	}
	for _, oaID := range []string{"cpa/gpt-5.4", "cpa/gpt-5:latest", "cpa/chatgpt-4o-latest"} {
		if got := byID[oaID].NativeEndpoints; !slices.Equal(got, []string{"/v1/responses", "/v1/chat/completions"}) {
			t.Fatalf("%s native_endpoints = %v, want [/v1/responses /v1/chat/completions]", oaID, got)
		}
	}
	for _, chatID := range []string{"cpa/deepseek-v3", "cpa/glm-5", "cpa/qwen3-coder-plus", "cpa/kimi-k2.5", "cpa/minimax-m2"} {
		if got := byID[chatID].NativeEndpoints; !slices.Equal(got, []string{"/v1/chat/completions"}) {
			t.Fatalf("%s native_endpoints = %v, want [/v1/chat/completions]", chatID, got)
		}
	}
	if got := byID["cpa/grok-4"].NativeEndpoints; slices.Contains(got, "/v1/messages") || slices.Contains(got, "/v1beta/models") {
		t.Fatalf("cpa Grok native_endpoints leaked non-OpenAI protocols: %v", got)
	}

	mag := byID["magpie/anthropic/claude-opus-4-6"]
	// magpie advertised [/v1/messages, /v1/chat/completions], intersected with provider's [anthropic, responses] -> [/v1/messages].
	if !slices.Equal(mag.NativeEndpoints, []string{"/v1/messages"}) {
		t.Fatalf("magpie intersected native_endpoints = %v, want [/v1/messages]", mag.NativeEndpoints)
	}
	if mag.ContextLength != 1000000 || !mag.Reasoning || !slices.Equal(mag.ReasoningLevels, []string{"low", "high", "max"}) {
		t.Fatalf("magpie upstream metadata lost: %+v", mag)
	}
	if mag.Modalities == nil || !slices.Equal(mag.Modalities.Input, []string{"text", "image"}) {
		t.Fatalf("magpie modalities lost: %+v", mag.Modalities)
	}
	// Explicit reasoning=false must clear inherited ReasoningLevels; disjoint explicit native_endpoints must NOT fall back to /v1/messages.
	magDisjoint := byID["magpie/claude-sonnet-4-6"]
	if magDisjoint.Reasoning || len(magDisjoint.ReasoningLevels) != 0 || len(magDisjoint.SupportedReasoningLevels) != 0 {
		t.Fatalf("explicit reasoning=false kept inherited reasoning levels: %+v", magDisjoint)
	}
	if len(magDisjoint.NativeEndpoints) != 0 {
		t.Fatalf("disjoint explicit native_endpoints falsely fell back to family heuristic: %v", magDisjoint.NativeEndpoints)
	}
	if got := byID["group/claude-best"].NativeEndpoints; !slices.Equal(got, []string{"/v1/messages"}) {
		t.Fatalf("group/claude-best native_endpoints = %v, want [/v1/messages]", got)
	}

	// 2. provider.proxy_url is honored, keys[0] proxy_url overrides do not cross-contaminate with keys[1],
	//    and malformed proxy_url fails closed.
	var proxyHit atomic.Bool
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHit.Store(true)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"proxied-model"}]}`))
	}))
	defer proxySrv.Close()

	proxyCfg := config.DefaultConfig()
	proxyCfg.Providers["via-proxy"] = config.ProviderConfig{
		APIKey:                     "none",
		AllowUnauthenticatedRemote: true,
		ProxyURL:                   proxySrv.URL,
		Endpoints:                  config.EndpointsConfig{Chat: "http://upstream.example.invalid/v1"},
	}
	proxySvc := catalog.NewService(t.TempDir(), nil)
	defer proxySvc.CloseIdleConnections()
	proxied := proxySvc.ListModels(context.Background(), proxyCfg, nil, true)
	if !proxyHit.Load() || len(proxied) != 1 || proxied[0].ID != "via-proxy/proxied-model" {
		t.Fatalf("catalog did not route /models via proxy_url: hit=%v models=%+v", proxyHit.Load(), proxied)
	}

	// keys[0] has direct proxy override while keys[1] has proxySrv.URL -> ProbeProvider must use keys[0] (direct, NOT proxySrv).
	proxyHit.Store(false)
	directStr := "direct"
	otherProxy := proxySrv.URL
	directUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"direct-m"}]}`))
	}))
	defer directUp.Close()
	if n, _, err := proxySvc.ProbeProvider(context.Background(), "split", config.ProviderConfig{
		ProxyURL: proxySrv.URL,
		Keys: []config.KeyAccountConfig{
			{ID: "k1", APIKey: "none", ProxyURL: &directStr},
			{ID: "k2", APIKey: "none", ProxyURL: &otherProxy},
		},
		Endpoints: config.EndpointsConfig{Chat: directUp.URL + "/v1"},
	}, nil); err != nil || n != 1 || proxyHit.Load() {
		t.Fatalf("keys[0] direct proxy_url override leaked through proxy: n=%d err=%v proxyHit=%v", n, err, proxyHit.Load())
	}

	// Malformed proxy_url must fail closed instead of leaking direct traffic.
	if _, _, err := proxySvc.ProbeProvider(context.Background(), "badproxy", config.ProviderConfig{
		APIKey:    "none",
		ProxyURL:  "ftp://bad-proxy.invalid:21",
		Endpoints: config.EndpointsConfig{Chat: directUp.URL + "/v1"},
	}, nil); err == nil {
		t.Fatalf("invalid proxy_url scheme succeeded instead of failing closed")
	}
}

func TestValidateEffectiveProvidersRejectsRemotePresetNone(t *testing.T) {
	cfg := config.DefaultConfig()
	cfg.Providers["openai"] = config.ProviderConfig{
		Preset: "openai",
		APIKey: "none",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected preset=openai + api_key=none without allow_unauthenticated_remote to be rejected")
	}

	// Keys[] slot with api_key: none on a remote preset must also fail.
	cfg.Providers["openai"] = config.ProviderConfig{
		Preset: "openai",
		Keys:   []config.KeyAccountConfig{{ID: "k1", APIKey: "none"}},
	}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected preset=openai + keys[0]=none without allow_unauthenticated_remote to be rejected")
	}

	// NoList remote preset (ark-coding) + api_key: none must fail ProbeProvider AND be filtered from ListModels & groups.
	svc := catalog.NewService(t.TempDir(), nil)
	noListProv := config.ProviderConfig{Preset: "ark-coding", APIKey: "none"}
	if _, _, err := svc.ProbeProvider(context.Background(), "ark-coding", noListProv, nil); err == nil {
		t.Fatalf("ProbeProvider allowed NoList remote preset with api_key: none")
	}
	badCfg := config.DefaultConfig()
	badCfg.Providers["ark-coding"] = noListProv
	badCfg.Groups["g"] = config.RouteGroupConfig{Members: []string{"ark-coding/ark-code-latest"}}
	for _, m := range svc.ListModels(context.Background(), badCfg, nil, false) {
		if m.OwnedBy == "ark-coding" {
			t.Fatalf("ListModels advertised disallowed remote preset+none provider: %+v", m)
		}
		if m.ID == "group/g" && len(m.NativeEndpoints) > 0 {
			t.Fatalf("group/g inherited endpoints from disallowed provider: %+v", m)
		}
	}

	// Explicit opt-in is permitted, and loopback preset (ollama) is permitted without opt-in.
	cfg.Providers["openai"] = config.ProviderConfig{
		Preset:                     "openai",
		APIKey:                     "none",
		AllowUnauthenticatedRemote: true,
	}
	cfg.Providers["ollama"] = config.ProviderConfig{
		Preset: "ollama",
		APIKey: "none",
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected opt-in remote preset and loopback ollama preset to pass: %v", err)
	}
}

func TestCatalogGroupPrecisionAndAnthropicFetchHeadersAndKeyError(t *testing.T) {
	// P1-21 + P2-17: buildModelsRequest sends anthropic-version under bearer/none, suppresses Go-http-client/1.1,
	// and propagates resolveKey errors instead of sending an unauthenticated request.
	var gotUA, gotAnthVer string
	var hitCount atomic.Int32
	anthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		gotUA = r.Header.Get("User-Agent")
		gotAnthVer = r.Header.Get("anthropic-version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"claude-sonnet-4-6","modalities":{"input":["text","image"],"output":["text"]},"native_endpoints":["/v1/responses"]}]}`))
	}))
	defer anthSrv.Close()

	svc := catalog.NewService(t.TempDir(), nil)
	defer svc.CloseIdleConnections()

	// resolveKey error must fail fast without hitting upstream.
	if _, _, err := svc.ProbeProvider(context.Background(), "anth", config.ProviderConfig{
		APIKey:     "${MISSING_KEY}",
		AuthHeader: "bearer",
		Endpoints:  config.EndpointsConfig{Anthropic: anthSrv.URL},
	}, func(string, config.ProviderConfig) (string, error) {
		return "", errors.New("vault locked")
	}); err == nil || hitCount.Load() != 0 {
		t.Fatalf("resolveKey error should abort without HTTP call: err=%v hits=%d", err, hitCount.Load())
	}

	// Valid probe with AuthHeader=bearer against Anthropic endpoint must still send anthropic-version and empty User-Agent.
	if n, _, err := svc.ProbeProvider(context.Background(), "anth", config.ProviderConfig{
		APIKey:     "none",
		AuthHeader: "bearer",
		Endpoints:  config.EndpointsConfig{Anthropic: anthSrv.URL},
	}, nil); err != nil || n != 1 {
		t.Fatalf("anth probe failed: n=%d err=%v", n, err)
	}
	if gotAnthVer != "2023-06-01" {
		t.Fatalf("Anthropic /models anthropic-version = %q, want 2023-06-01", gotAnthVer)
	}
	if strings.Contains(gotUA, "Go-http-client") {
		t.Fatalf("catalog /models leaked Go default User-Agent: %q", gotUA)
	}

	// P1-20 + P2-21: Disjoint empty native_endpoints preserved on group, disabled #key_id skipped,
	// vision input modalities intersected, and case-insensitive p.Models override matched.
	falseVal := false
	visionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"Claude-Sonnet-4-6","modalities":{"input":["text","image"],"output":["text"]}}]}`))
	}))
	defer visionSrv.Close()

	cfg := config.DefaultConfig()
	cfg.Providers["disjoint"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Anthropic: anthSrv.URL, Chat: anthSrv.URL + "/v1"},
	}
	cfg.Providers["vision"] = config.ProviderConfig{
		Endpoints: config.EndpointsConfig{Anthropic: visionSrv.URL},
		Keys: []config.KeyAccountConfig{
			{ID: "disabled", APIKey: "none", Enabled: &falseVal},
			{ID: "active", APIKey: "none"},
		},
		Models: map[string]config.ModelOverride{
			"claude-sonnet-4-6": {ContextLength: 555000},
		},
	}
	cfg.Groups["disjoint-g"] = config.RouteGroupConfig{Members: []string{"disjoint/claude-sonnet-4-6"}}
	cfg.Groups["disabled-key-g"] = config.RouteGroupConfig{Members: []string{"vision/Claude-Sonnet-4-6#disabled"}}
	cfg.Groups["vision-g"] = config.RouteGroupConfig{Members: []string{"vision/Claude-Sonnet-4-6#active"}}

	models := svc.ListModels(context.Background(), cfg, nil, true)
	byID := make(map[string]catalog.ModelEntry, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}
	if got := byID["group/disjoint-g"].NativeEndpoints; len(got) != 0 {
		t.Fatalf("group/disjoint-g falsely fell back to heuristic instead of empty disjoint native_endpoints: %v", got)
	}
	if got := byID["group/disabled-key-g"].NativeEndpoints; len(got) != 0 {
		t.Fatalf("group/disabled-key-g included disabled #key_id member: %v", got)
	}
	if vm := byID["vision/Claude-Sonnet-4-6"]; vm.ContextLength != 555000 {
		t.Fatalf("case-insensitive p.Models override missed: ctx=%d, want 555000", vm.ContextLength)
	}
	if vg := byID["group/vision-g"]; vg.Modalities == nil || !slices.Equal(vg.Modalities.Input, []string{"text", "image"}) {
		t.Fatalf("group/vision-g lost image modality: %+v", vg.Modalities)
	}
}

func TestResolvePricingDistinguishesExplicitFreeFromUnknown(t *testing.T) {
	if p, known := catalog.ResolvePricing("unknown-custom-model-xyz", nil); known || p != (catalog.PricePerMillion{}) {
		t.Fatalf("ResolvePricing(unknown) = (%+v, %v), want zero and known=false", p, known)
	}

	zero := 0.0
	freeOverrides := map[string]config.ModelOverride{
		"unknown-custom-model-xyz": {
			Pricing: &config.ModelPricingOverride{Input: &zero, Output: &zero},
		},
	}
	if p, known := catalog.ResolvePricing("unknown-custom-model-xyz", freeOverrides); !known || p.Input != 0 || p.Output != 0 {
		t.Fatalf("ResolvePricing(explicit $0) = (%+v, %v), want $0 and known=true", p, known)
	}

	emptyOverrides := map[string]config.ModelOverride{
		"unknown-custom-model-xyz": {Pricing: &config.ModelPricingOverride{}},
	}
	if _, known := catalog.ResolvePricing("unknown-custom-model-xyz", emptyOverrides); known {
		t.Fatalf("ResolvePricing(empty override struct) reported known=true, want false")
	}

	customOut := 20.0
	merged, known := catalog.ResolvePricing("claude-sonnet-4-6", map[string]config.ModelOverride{
		"Claude-Sonnet-4-6": {Pricing: &config.ModelPricingOverride{Output: &customOut}},
	})
	if !known || merged.Input != 3.0 || merged.Output != 20.0 {
		t.Fatalf("ResolvePricing(merged) = (%+v, %v), want Input=3.0 Output=20.0 known=true", merged, known)
	}
}

func TestBuiltinMultiEndpointPresetsPreserveAllNativeEndpoints(t *testing.T) {
	// P1-4: Single-vendor built-in presets (kimi-code, zhipu-coding, minimax, deepseek)
	// MUST preserve all configured native endpoints (including /v1/messages) and NOT be
	// narrowed away by aggregator family heuristics.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/kimi/"):
			_, _ = w.Write([]byte(`{"data":[{"id":"kimi-for-coding"}]}`))
		case strings.HasPrefix(r.URL.Path, "/zhipu/"):
			_, _ = w.Write([]byte(`{"data":[{"id":"glm-5"}]}`))
		case strings.HasPrefix(r.URL.Path, "/minimax/"):
			_, _ = w.Write([]byte(`{"data":[{"id":"MiniMax-M2"}]}`))
		case strings.HasPrefix(r.URL.Path, "/deepseek/"):
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"kimi-code": {
			Preset: "kimi-code", APIKey: "none",
			Endpoints: config.EndpointsConfig{Chat: srv.URL + "/kimi/v1", Anthropic: srv.URL + "/kimi"},
		},
		"zhipu-coding": {
			Preset: "zhipu-coding", APIKey: "none",
			Endpoints: config.EndpointsConfig{Chat: srv.URL + "/zhipu/v1", Anthropic: srv.URL + "/zhipu"},
		},
		"minimax": {
			Preset: "minimax", APIKey: "none",
			Endpoints: config.EndpointsConfig{Chat: srv.URL + "/minimax/v1", Anthropic: srv.URL + "/minimax"},
		},
		"deepseek": {
			Preset: "deepseek", APIKey: "none",
			Endpoints: config.EndpointsConfig{Chat: srv.URL + "/deepseek/v1", Responses: srv.URL + "/deepseek/v1", Anthropic: srv.URL + "/deepseek"},
		},
	}

	svc := catalog.NewService(t.TempDir(), srv.Client())
	defer svc.Reset()
	models := svc.ListModels(context.Background(), cfg, nil, true)
	byID := make(map[string]catalog.ModelEntry, len(models))
	for _, m := range models {
		byID[m.ID] = m
	}

	for _, tc := range []struct {
		id   string
		want []string
	}{
		{"kimi-code/kimi-for-coding", []string{"/v1/chat/completions", "/v1/messages"}},
		{"zhipu-coding/glm-5", []string{"/v1/chat/completions", "/v1/messages"}},
		{"minimax/MiniMax-M2", []string{"/v1/chat/completions", "/v1/messages"}},
		{"deepseek/deepseek-chat", []string{"/v1/chat/completions", "/v1/responses", "/v1/messages"}},
	} {
		if got := byID[tc.id].NativeEndpoints; !slices.Equal(got, tc.want) {
			t.Fatalf("%s native_endpoints = %v, want %v", tc.id, got, tc.want)
		}
	}
}
