package catalog

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
)

// Preset defines built-in defaults for a well-known API key provider or Coding Plan.
type Preset struct {
	ID            string
	Name          string
	Endpoints     config.EndpointsConfig
	AuthHeader    string
	NoList        bool
	DefaultModels []string
}

var builtinPresets = []Preset{
	{
		ID:         "openai",
		Name:       "OpenAI",
		Endpoints:  config.EndpointsConfig{Chat: "https://api.openai.com/v1", Responses: "https://api.openai.com/v1"},
		AuthHeader: "bearer",
		DefaultModels: []string{
			"gpt-5", "gpt-5-mini", "gpt-4.1", "o3", "o4-mini",
		},
	},
	{
		ID:         "anthropic",
		Name:       "Anthropic",
		Endpoints:  config.EndpointsConfig{Anthropic: "https://api.anthropic.com"},
		AuthHeader: "x-api-key",
		DefaultModels: []string{
			"claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5",
		},
	},
	{
		ID:         "gemini",
		Name:       "Google Gemini",
		Endpoints:  config.EndpointsConfig{Gemini: "https://generativelanguage.googleapis.com/v1beta"},
		AuthHeader: "x-goog-api-key",
		DefaultModels: []string{
			"gemini-2.5-pro", "gemini-2.5-flash",
		},
	},
	{
		ID:   "deepseek",
		Name: "DeepSeek",
		Endpoints: config.EndpointsConfig{
			Chat:      "https://api.deepseek.com/v1",
			Responses: "https://api.deepseek.com/v1",
			Anthropic: "https://api.deepseek.com/anthropic",
		},
		AuthHeader:    "bearer",
		DefaultModels: []string{"deepseek-chat", "deepseek-reasoner"},
	},
	{
		ID:            "kimi",
		Name:          "Kimi (Moonshot)",
		Endpoints:     config.EndpointsConfig{Chat: "https://api.moonshot.cn/v1"},
		AuthHeader:    "bearer",
		DefaultModels: []string{"kimi-k2-0905-preview", "kimi-k2.5"},
	},
	{
		ID:   "kimi-code",
		Name: "Kimi Code Plan",
		Endpoints: config.EndpointsConfig{
			Chat:      "https://api.kimi.com/coding/v1",
			Anthropic: "https://api.kimi.com/coding",
		},
		AuthHeader:    "bearer",
		DefaultModels: []string{"kimi-for-coding"},
	},
	{
		ID:            "zhipu",
		Name:          "Zhipu GLM",
		Endpoints:     config.EndpointsConfig{Chat: "https://open.bigmodel.cn/api/paas/v4"},
		AuthHeader:    "bearer",
		DefaultModels: []string{"glm-5", "glm-4.5"},
	},
	{
		ID:   "zhipu-coding",
		Name: "Zhipu GLM Coding Plan",
		Endpoints: config.EndpointsConfig{
			Chat:      "https://open.bigmodel.cn/api/coding/paas/v4",
			Anthropic: "https://open.bigmodel.cn/api/anthropic",
		},
		AuthHeader:    "bearer",
		DefaultModels: []string{"glm-5", "glm-4.7"},
	},
	{
		ID:            "ark",
		Name:          "Volcengine Ark",
		Endpoints:     config.EndpointsConfig{Chat: "https://ark.cn-beijing.volces.com/api/v3"},
		AuthHeader:    "bearer",
		DefaultModels: []string{"doubao-seed-1-6-250615"},
	},
	{
		ID:            "ark-coding",
		Name:          "Volcengine Ark Coding Plan",
		Endpoints:     config.EndpointsConfig{Chat: "https://ark.cn-beijing.volces.com/api/coding/v3"},
		AuthHeader:    "bearer",
		NoList:        true,
		DefaultModels: []string{"ark-code-latest", "deepseek-v3-250324", "kimi-k2-250711"},
	},
	{
		ID:            "dashscope",
		Name:          "Alibaba DashScope",
		Endpoints:     config.EndpointsConfig{Chat: "https://dashscope.aliyuncs.com/compatible-mode/v1"},
		AuthHeader:    "bearer",
		DefaultModels: []string{"qwen3-coder-plus", "qwen-max"},
	},
	{
		ID:   "minimax",
		Name: "MiniMax",
		Endpoints: config.EndpointsConfig{
			Chat:      "https://api.minimaxi.com/v1",
			Anthropic: "https://api.minimaxi.com/anthropic",
		},
		AuthHeader:    "bearer",
		DefaultModels: []string{"MiniMax-M2", "MiniMax-M1"},
	},
	{
		ID:            "openrouter",
		Name:          "OpenRouter",
		Endpoints:     config.EndpointsConfig{Chat: "https://openrouter.ai/api/v1"},
		AuthHeader:    "bearer",
		DefaultModels: []string{},
	},
	{
		ID:            "ollama",
		Name:          "Ollama (Local)",
		Endpoints:     config.EndpointsConfig{Chat: "http://127.0.0.1:11434/v1"},
		AuthHeader:    "bearer",
		DefaultModels: []string{},
	},
}

// ListPresets returns a copy of all built-in provider presets.
func ListPresets() []Preset {
	out := make([]Preset, len(builtinPresets))
	copy(out, builtinPresets)
	return out
}

// LookupPreset resolves a preset by ID (case-insensitive).
func LookupPreset(id string) (Preset, bool) {
	needle := strings.ToLower(strings.TrimSpace(id))
	for _, p := range builtinPresets {
		if p.ID == needle {
			return p, true
		}
	}
	return Preset{}, false
}

// ApplyPresetDefaults fills unset endpoint URLs and auth_header from the
// provider's declared preset without overwriting explicit user settings.
func ApplyPresetDefaults(p config.ProviderConfig) config.ProviderConfig {
	preset, ok := LookupPreset(p.Preset)
	if !ok {
		return p
	}
	out := p
	if strings.TrimSpace(out.AuthHeader) == "" {
		out.AuthHeader = preset.AuthHeader
	}
	if !hasAnyEndpoint(out.Endpoints) {
		out.Endpoints = preset.Endpoints
	}
	return out
}

// ValidateEffectiveProvider expands preset defaults and refuses api_key: none
// against any non-loopback endpoint unless allow_unauthenticated_remote is true.
func ValidateEffectiveProvider(id string, raw config.ProviderConfig) error {
	if !providerHasNoneKey(raw) || raw.AllowUnauthenticatedRemote {
		return nil
	}
	eff := ApplyPresetDefaults(raw)
	for _, ep := range []string{eff.Endpoints.Chat, eff.Endpoints.Responses, eff.Endpoints.Anthropic, eff.Endpoints.Gemini} {
		trimmed := strings.TrimSpace(ep)
		if trimmed != "" && !config.IsLoopbackEndpoint(trimmed) {
			return foundation.NewError(
				foundation.ExitSecurity,
				foundation.CategorySecurity,
				fmt.Sprintf("provider %q uses api_key: none with non-loopback endpoint %q without allow_unauthenticated_remote: true", id, trimmed),
			)
		}
	}
	return nil
}

// ValidateEffectiveProviders validates every configured provider after expanding preset defaults.
func ValidateEffectiveProviders(cfg *config.Config) error {
	if cfg == nil {
		return nil
	}
	ids := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := ValidateEffectiveProvider(id, cfg.Providers[id]); err != nil {
			return err
		}
	}
	return nil
}

func providerHasNoneKey(p config.ProviderConfig) bool {
	if ref, err := config.ParseKeyRef(p.APIKey); err == nil && ref.Kind == config.KeyRefNone {
		return true
	}
	for _, k := range p.Keys {
		if ref, err := config.ParseKeyRef(k.APIKey); err == nil && ref.Kind == config.KeyRefNone {
			return true
		}
	}
	return false
}

func hasAnyEndpoint(ep config.EndpointsConfig) bool {
	return strings.TrimSpace(ep.Chat) != "" ||
		strings.TrimSpace(ep.Responses) != "" ||
		strings.TrimSpace(ep.Anthropic) != "" ||
		strings.TrimSpace(ep.Gemini) != ""
}

// NativeEndpointsFor computes the gateway paths that can relay natively
// without protocol translation for the given provider endpoints.
func NativeEndpointsFor(ep config.EndpointsConfig) []string {
	var paths []string
	if strings.TrimSpace(ep.Chat) != "" {
		paths = append(paths, "/v1/chat/completions")
	}
	if strings.TrimSpace(ep.Responses) != "" {
		paths = append(paths, "/v1/responses")
	}
	if strings.TrimSpace(ep.Anthropic) != "" {
		paths = append(paths, "/v1/messages")
	}
	if strings.TrimSpace(ep.Gemini) != "" {
		paths = append(paths, "/v1beta/models")
	}
	return slices.Clip(paths)
}

var knownNativeEndpointPaths = map[string]struct{}{
	"/v1/chat/completions": {},
	"/v1/responses":        {},
	"/v1/messages":         {},
	"/v1beta/models":       {},
}

// resolveModelNativeEndpoints preserves per-model native_endpoints advertised
// by aggregator upstreams (intersected with configured provider endpoints) and
// narrows multi-endpoint aggregators by model family when omitted upstream.
func resolveModelNativeEndpoints(modelID string, rawNative, providerNative []string) []string {
	if len(providerNative) <= 1 {
		return append([]string(nil), providerNative...)
	}
	if matched, hadExplicit := filterRecognizedEndpoints(rawNative, providerNative); hadExplicit {
		return matched
	}
	return narrowNativeEndpointsByFamily(modelID, providerNative)
}

func filterRecognizedEndpoints(rawNative, providerNative []string) ([]string, bool) {
	if len(rawNative) == 0 {
		return nil, false
	}
	allowed := make(map[string]struct{}, len(providerNative))
	for _, ep := range providerNative {
		allowed[ep] = struct{}{}
	}
	seen := make(map[string]struct{}, len(rawNative))
	out := make([]string, 0, len(rawNative))
	hadRecognized := false
	for _, raw := range rawNative {
		norm := strings.ToLower(strings.TrimRight(strings.TrimSpace(raw), "/"))
		if _, known := knownNativeEndpointPaths[norm]; known {
			hadRecognized = true
		}
		if _, ok := allowed[norm]; !ok {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	return slices.Clip(out), hadRecognized
}

func normalizeFamilySegment(seg string) string {
	s := strings.TrimSpace(seg)
	if idx := strings.IndexByte(s, '('); idx > 0 {
		s = s[:idx]
	}
	for _, marker := range []string{".claude-", ".gemini-", ".gpt-", ".codex", ".grok-"} {
		if idx := strings.Index(s, marker); idx >= 0 {
			return s[idx+1:]
		}
	}
	return s
}

func matchFamilyEndpoints(seg string, providerNative []string) ([]string, bool) {
	switch {
	case hasAnyPrefix(seg, "claude-", "opus-", "sonnet-", "haiku-", "mythos-"):
		if slices.Contains(providerNative, "/v1/messages") {
			return []string{"/v1/messages"}, true
		}
	case strings.HasPrefix(seg, "gemini-"):
		if slices.Contains(providerNative, "/v1beta/models") {
			return []string{"/v1beta/models"}, true
		}
	case isOpenAINativeFamily(seg):
		if out := pickOpenAIEndpoints(providerNative); len(out) > 0 {
			return out, true
		}
	}
	return nil, false
}

func narrowNativeEndpointsByFamily(modelID string, providerNative []string) []string {
	leaf := strings.ToLower(strings.TrimSpace(modelID))
	if idx := strings.LastIndex(leaf, "/"); idx >= 0 {
		leaf = leaf[idx+1:]
	}
	for _, part := range strings.Split(leaf, ":") {
		if matched, ok := matchFamilyEndpoints(normalizeFamilySegment(part), providerNative); ok {
			return matched
		}
	}
	return append([]string(nil), providerNative...)
}

func isOpenAINativeFamily(leaf string) bool {
	if leaf == "grok" || hasAnyPrefix(leaf, "gpt-", "codex", "grok-") {
		return true
	}
	for _, p := range []string{"o1", "o3", "o4"} {
		if leaf == p || strings.HasPrefix(leaf, p+"-") || strings.HasPrefix(leaf, p+".") {
			return true
		}
	}
	return false
}

func pickOpenAIEndpoints(providerNative []string) []string {
	var out []string
	if slices.Contains(providerNative, "/v1/responses") {
		out = append(out, "/v1/responses")
	}
	if slices.Contains(providerNative, "/v1/chat/completions") {
		out = append(out, "/v1/chat/completions")
	}
	return slices.Clip(out)
}

func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}
