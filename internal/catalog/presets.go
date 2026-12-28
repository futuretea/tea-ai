package catalog

import (
	"slices"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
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
