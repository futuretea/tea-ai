package catalog

import (
	"slices"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
)

// Preset defines built-in defaults and catalog metadata for a well-known API
// key provider or Coding Plan.
type Preset struct {
	ID            string
	Name          string
	Endpoints     config.EndpointsConfig
	AuthHeader    string
	NoList        bool
	DefaultModels []string
}

type catalogPresetExtra struct {
	NoList        bool
	DefaultModels []string
}

var catalogPresetExtras = map[string]catalogPresetExtra{
	"openai":       {DefaultModels: []string{"gpt-5", "gpt-5-mini", "gpt-4.1", "o3", "o4-mini"}},
	"anthropic":    {DefaultModels: []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5"}},
	"gemini":       {DefaultModels: []string{"gemini-2.5-pro", "gemini-2.5-flash"}},
	"deepseek":     {DefaultModels: []string{"deepseek-chat", "deepseek-reasoner"}},
	"kimi":         {DefaultModels: []string{"kimi-k2-0905-preview", "kimi-k2.5"}},
	"kimi-code":    {DefaultModels: []string{"kimi-for-coding"}},
	"zhipu":        {DefaultModels: []string{"glm-5", "glm-4.5"}},
	"zhipu-coding": {DefaultModels: []string{"glm-5", "glm-4.7"}},
	"ark":          {DefaultModels: []string{"doubao-seed-1-6-250615"}},
	"ark-coding":   {NoList: true, DefaultModels: []string{"ark-code-latest", "deepseek-v3-250324", "kimi-k2-250711"}},
	"dashscope":    {DefaultModels: []string{"qwen3-coder-plus", "qwen-max"}},
	"minimax":      {DefaultModels: []string{"MiniMax-M2", "MiniMax-M1"}},
	"openrouter":   {DefaultModels: []string{}},
	"ollama":       {DefaultModels: []string{}},
}

func presetFromConfig(cp config.ProviderPreset) Preset {
	extra := catalogPresetExtras[cp.ID]
	return Preset{
		ID:            cp.ID,
		Name:          cp.Name,
		Endpoints:     cp.Endpoints,
		AuthHeader:    cp.AuthHeader,
		NoList:        extra.NoList,
		DefaultModels: append([]string(nil), extra.DefaultModels...),
	}
}

// ListPresets returns a copy of all built-in provider presets with catalog metadata.
func ListPresets() []Preset {
	base := config.ListPresets()
	out := make([]Preset, 0, len(base))
	for _, cp := range base {
		out = append(out, presetFromConfig(cp))
	}
	return out
}

// LookupPreset resolves a preset by ID (case-insensitive).
func LookupPreset(id string) (Preset, bool) {
	cp, ok := config.LookupPreset(id)
	if !ok {
		return Preset{}, false
	}
	return presetFromConfig(cp), true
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

// isMultiVendorAggregator reports whether p may serve models from multiple
// model families over heterogeneous endpoints (custom proxies like CPA/magpie
// or OpenRouter), unlike single-vendor built-in presets where every configured
// endpoint is native for the vendor's models.
func isMultiVendorAggregator(p config.ProviderConfig) bool {
	preset := strings.ToLower(strings.TrimSpace(p.Preset))
	return preset == "" || preset == "openrouter"
}

// resolveModelNativeEndpoints preserves per-model native_endpoints advertised
// by aggregator upstreams (intersected with configured provider endpoints) and
// narrows multi-endpoint aggregators by model family when omitted upstream.
func resolveModelNativeEndpoints(modelID string, rawNative, providerNative []string, narrowByFamily bool) []string {
	if len(providerNative) <= 1 {
		return append([]string(nil), providerNative...)
	}
	if matched, hadExplicit := filterRecognizedEndpoints(rawNative, providerNative); hadExplicit {
		return matched
	}
	if !narrowByFamily {
		return append([]string(nil), providerNative...)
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
	case hasAnyPrefix(seg, "claude-", "opus-", "sonnet-", "haiku-", "mythos-", "fable-"):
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
	case isChatNativeFamily(seg):
		if slices.Contains(providerNative, "/v1/chat/completions") {
			return []string{"/v1/chat/completions"}, true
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
	if leaf == "grok" || hasAnyPrefix(leaf, "gpt-", "chatgpt-", "codex", "grok-") {
		return true
	}
	for _, p := range []string{"o1", "o3", "o4"} {
		if leaf == p || strings.HasPrefix(leaf, p+"-") || strings.HasPrefix(leaf, p+".") {
			return true
		}
	}
	return false
}

func isChatNativeFamily(leaf string) bool {
	return hasAnyPrefix(leaf, "deepseek-", "qwen", "glm-", "kimi-", "moonshot-", "minimax-", "doubao-", "llama-", "mistral-", "devstral-")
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
