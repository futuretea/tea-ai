package catalog_test

import (
	"context"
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
