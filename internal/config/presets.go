package config

import (
	"fmt"
	"strings"
)

// ProviderPreset defines built-in endpoint and auth header defaults for a
// well-known API key provider or Coding Plan.
type ProviderPreset struct {
	ID         string
	Name       string
	AuthHeader string
	Endpoints  EndpointsConfig
}

var builtinPresets = []ProviderPreset{
	{
		ID:         "openai",
		Name:       "OpenAI",
		Endpoints:  EndpointsConfig{Chat: "https://api.openai.com/v1", Responses: "https://api.openai.com/v1"},
		AuthHeader: "bearer",
	},
	{
		ID:         "anthropic",
		Name:       "Anthropic",
		Endpoints:  EndpointsConfig{Anthropic: "https://api.anthropic.com"},
		AuthHeader: "x-api-key",
	},
	{
		ID:         "gemini",
		Name:       "Google Gemini",
		Endpoints:  EndpointsConfig{Gemini: "https://generativelanguage.googleapis.com/v1beta"},
		AuthHeader: "x-goog-api-key",
	},
	{
		ID:   "deepseek",
		Name: "DeepSeek",
		Endpoints: EndpointsConfig{
			Chat:      "https://api.deepseek.com/v1",
			Responses: "https://api.deepseek.com/v1",
			Anthropic: "https://api.deepseek.com/anthropic",
		},
		AuthHeader: "bearer",
	},
	{
		ID:         "kimi",
		Name:       "Kimi (Moonshot)",
		Endpoints:  EndpointsConfig{Chat: "https://api.moonshot.cn/v1"},
		AuthHeader: "bearer",
	},
	{
		ID:   "kimi-code",
		Name: "Kimi Code Plan",
		Endpoints: EndpointsConfig{
			Chat:      "https://api.kimi.com/coding/v1",
			Anthropic: "https://api.kimi.com/coding",
		},
		AuthHeader: "bearer",
	},
	{
		ID:         "zhipu",
		Name:       "Zhipu GLM",
		Endpoints:  EndpointsConfig{Chat: "https://open.bigmodel.cn/api/paas/v4"},
		AuthHeader: "bearer",
	},
	{
		ID:   "zhipu-coding",
		Name: "Zhipu GLM Coding Plan",
		Endpoints: EndpointsConfig{
			Chat:      "https://open.bigmodel.cn/api/coding/paas/v4",
			Anthropic: "https://open.bigmodel.cn/api/anthropic",
		},
		AuthHeader: "bearer",
	},
	{
		ID:         "ark",
		Name:       "Volcengine Ark",
		Endpoints:  EndpointsConfig{Chat: "https://ark.cn-beijing.volces.com/api/v3"},
		AuthHeader: "bearer",
	},
	{
		ID:         "ark-coding",
		Name:       "Volcengine Ark Coding Plan",
		Endpoints:  EndpointsConfig{Chat: "https://ark.cn-beijing.volces.com/api/coding/v3"},
		AuthHeader: "bearer",
	},
	{
		ID:         "dashscope",
		Name:       "Alibaba DashScope",
		Endpoints:  EndpointsConfig{Chat: "https://dashscope.aliyuncs.com/compatible-mode/v1"},
		AuthHeader: "bearer",
	},
	{
		ID:   "minimax",
		Name: "MiniMax",
		Endpoints: EndpointsConfig{
			Chat:      "https://api.minimaxi.com/v1",
			Anthropic: "https://api.minimaxi.com/anthropic",
		},
		AuthHeader: "bearer",
	},
	{
		ID:         "openrouter",
		Name:       "OpenRouter",
		Endpoints:  EndpointsConfig{Chat: "https://openrouter.ai/api/v1"},
		AuthHeader: "bearer",
	},
	{
		ID:         "ollama",
		Name:       "Ollama (Local)",
		Endpoints:  EndpointsConfig{Chat: "http://127.0.0.1:11434/v1"},
		AuthHeader: "bearer",
	},
}

// ListPresets returns a copy of all built-in provider presets.
func ListPresets() []ProviderPreset {
	out := make([]ProviderPreset, len(builtinPresets))
	copy(out, builtinPresets)
	return out
}

// LookupPreset resolves a built-in provider preset by ID (case-insensitive).
func LookupPreset(id string) (ProviderPreset, bool) {
	needle := strings.ToLower(strings.TrimSpace(id))
	for _, p := range builtinPresets {
		if p.ID == needle {
			return p, true
		}
	}
	return ProviderPreset{}, false
}

// Effective fills unset auth_header and empty endpoints from the provider's
// declared preset without overwriting explicit user settings. Unknown preset
// IDs are tolerated unchanged.
func (p ProviderConfig) Effective() ProviderConfig {
	preset, ok := LookupPreset(p.Preset)
	if !ok {
		return p
	}
	out := p
	if strings.TrimSpace(out.AuthHeader) == "" {
		out.AuthHeader = preset.AuthHeader
	}
	if !out.Endpoints.HasAny() {
		out.Endpoints = preset.Endpoints
	}
	return out
}

// HasAny reports whether at least one protocol endpoint URL is configured.
func (ep EndpointsConfig) HasAny() bool {
	return strings.TrimSpace(ep.Chat) != "" ||
		strings.TrimSpace(ep.Responses) != "" ||
		strings.TrimSpace(ep.Anthropic) != "" ||
		strings.TrimSpace(ep.Gemini) != ""
}

// All returns all non-empty, trimmed endpoint URLs in canonical protocol order.
func (ep EndpointsConfig) All() []string {
	var out []string
	for _, raw := range []string{ep.Chat, ep.Responses, ep.Anthropic, ep.Gemini} {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// BaseURL returns the trimmed endpoint base URL (without trailing '/') for the
// given protocol name ("openai-chat"|"chat", "openai-responses"|"responses",
// "anthropic-messages"|"anthropic", "gemini").
func (ep EndpointsConfig) BaseURL(proto string) (string, error) {
	var raw string
	switch strings.ToLower(strings.TrimSpace(proto)) {
	case "openai-chat", "chat":
		raw = ep.Chat
	case "openai-responses", "responses":
		raw = ep.Responses
	case "anthropic-messages", "anthropic":
		raw = ep.Anthropic
	case "gemini":
		raw = ep.Gemini
	default:
		return "", fmt.Errorf("unsupported protocol %q", proto)
	}
	clean := strings.TrimRight(strings.TrimSpace(raw), "/")
	if clean == "" {
		return "", fmt.Errorf("provider does not configure a native %s endpoint", proto)
	}
	return clean, nil
}

// NormalizeAnthropicBaseURL trims trailing slashes and ensures a /v1 suffix.
func NormalizeAnthropicBaseURL(base string) string {
	clean := strings.TrimRight(strings.TrimSpace(base), "/")
	if clean == "" || strings.HasSuffix(clean, "/v1") {
		return clean
	}
	return clean + "/v1"
}

// ResolveAuthHeader resolves the outbound authentication header name and value
// for proto, authMode ("", "auto", "bearer", "x-api-key", "x-goog-api-key"),
// and apiKey. Returns ("", "") when apiKey is empty.
func ResolveAuthHeader(proto, authMode, apiKey string) (string, string) {
	if apiKey == "" {
		return "", ""
	}
	switch strings.ToLower(strings.TrimSpace(authMode)) {
	case "x-api-key":
		return "x-api-key", apiKey
	case "x-goog-api-key":
		return "x-goog-api-key", apiKey
	case "bearer":
		return "Authorization", "Bearer " + apiKey
	default:
		switch strings.ToLower(strings.TrimSpace(proto)) {
		case "anthropic-messages", "anthropic":
			return "x-api-key", apiKey
		case "gemini":
			return "x-goog-api-key", apiKey
		default:
			return "Authorization", "Bearer " + apiKey
		}
	}
}

// EffectiveKeys expands a provider into its enabled key slots (inheriting
// provider defaults when slot-level tri-state pointers are nil).
func (p ProviderConfig) EffectiveKeys() []EffectiveKey {
	if !p.IsEnabled() {
		return nil
	}
	var out []EffectiveKey
	defaultDisableCooling := p.DisableCooling || p.PassthroughOnly
	if strings.TrimSpace(p.APIKey) != "" {
		out = append(out, EffectiveKey{
			ID:             "default",
			APIKey:         p.APIKey,
			Weight:         1,
			Priority:       p.Priority,
			ProxyURL:       p.ProxyURL,
			DisableCooling: defaultDisableCooling,
			MaxConcurrency: p.MaxConcurrency,
			MaxRPM:         p.MaxRPM,
		})
	}
	for _, k := range p.Keys {
		if !k.IsEnabled() {
			continue
		}
		out = append(out, resolveEffectiveKeySlot(p, k, defaultDisableCooling))
	}
	return out
}

func resolveEffectiveKeySlot(p ProviderConfig, k KeyAccountConfig, defaultDisableCooling bool) EffectiveKey {
	weight := k.Weight
	if weight <= 0 {
		weight = 1
	}
	proxyURL := p.ProxyURL
	if k.ProxyURL != nil {
		proxyURL = *k.ProxyURL
	}
	disableCooling := defaultDisableCooling
	if k.DisableCooling != nil {
		disableCooling = *k.DisableCooling
	}
	return EffectiveKey{
		ID:             k.ID,
		APIKey:         k.APIKey,
		Weight:         weight,
		Priority:       resolveOptInt(k.Priority, p.Priority),
		ProxyURL:       proxyURL,
		DisableCooling: disableCooling,
		MaxConcurrency: resolveOptInt(k.MaxConcurrency, p.MaxConcurrency),
		MaxRPM:         resolveOptInt(k.MaxRPM, p.MaxRPM),
	}
}

func resolveOptInt(override *int, fallback int) int {
	if override != nil {
		return *override
	}
	return fallback
}
