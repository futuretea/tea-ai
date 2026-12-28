package gateway

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
)

func (h *Handler) resolveTarget(
	proto protocol.Protocol,
	rawModel string,
	suffix string,
	rawQuery string,
	rewriteBody bool,
) (protocol.TargetSpec, string, int, error) {
	providerID, upstreamModel, ok := splitModelRef(rawModel)
	if !ok {
		return protocol.TargetSpec{}, "", http.StatusBadRequest, fmt.Errorf("model %q must use <provider>/<model> format", rawModel)
	}
	cfg := h.currentConfig()
	if cfg == nil {
		return protocol.TargetSpec{}, "", http.StatusServiceUnavailable, fmt.Errorf("gateway config is not loaded")
	}
	rawProvider, exists := cfg.Providers[providerID]
	if !exists {
		return protocol.TargetSpec{}, "", http.StatusNotFound, fmt.Errorf("unknown provider %q", providerID)
	}
	p := catalog.ApplyPresetDefaults(rawProvider)
	if !p.IsEnabled() {
		return protocol.TargetSpec{}, "", http.StatusForbidden, fmt.Errorf("provider %q is disabled", providerID)
	}
	upstreamURL, err := buildUpstreamURL(proto, p.Endpoints, upstreamModel, suffix, rawQuery)
	if err != nil {
		return protocol.TargetSpec{}, "", http.StatusBadRequest, err
	}
	apiKey, err := config.ResolveProviderKey(p, h.opts.Getenv, h.opts.VaultGet)
	if err != nil {
		return protocol.TargetSpec{}, "", http.StatusBadGateway, err
	}
	authName, authVal := resolveAuthHeader(proto, p.AuthHeader, apiKey)
	return protocol.TargetSpec{
		Protocol:        proto,
		UpstreamURL:     upstreamURL,
		UpstreamModel:   upstreamModel,
		AuthHeaderName:  authName,
		AuthHeaderValue: authVal,
		ExtraHeaders:    p.Headers,
		RewriteBody:     rewriteBody,
	}, providerID, http.StatusOK, nil
}

// splitModelRef splits "<provider>/<upstream_model>" on the first slash so
// multi-segment upstream model IDs (e.g. "openrouter/anthropic/claude-sonnet-4")
// stay intact.
func splitModelRef(raw string) (providerID, upstreamModel string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	prov, rest, found := strings.Cut(trimmed, "/")
	if !found || strings.TrimSpace(prov) == "" || strings.TrimSpace(rest) == "" {
		return "", "", false
	}
	return strings.TrimSpace(prov), strings.TrimSpace(rest), true
}

func buildUpstreamURL(proto protocol.Protocol, ep config.EndpointsConfig, upstreamModel, suffix, rawQuery string) (string, error) {
	base, err := selectProtocolBaseURL(proto, ep)
	if err != nil {
		return "", err
	}
	var target string
	switch proto {
	case protocol.ProtoOpenAIChat, protocol.ProtoOpenAIResponses:
		target = base + suffix
	case protocol.ProtoAnthropicMessages:
		if strings.HasSuffix(base, "/v1") {
			target = base + suffix
		} else {
			target = base + "/v1" + suffix
		}
	case protocol.ProtoGemini:
		escaped, ok := protocol.EscapeModelPathSegments(upstreamModel)
		if !ok {
			return "", fmt.Errorf("invalid Gemini model identifier %q", upstreamModel)
		}
		target = base + "/models/" + escaped + suffix
	default:
		return "", fmt.Errorf("unsupported protocol %q", proto)
	}
	if cleanQuery := protocol.StripQueryAuth(rawQuery); cleanQuery != "" {
		target += "?" + cleanQuery
	}
	return target, nil
}

func selectProtocolBaseURL(proto protocol.Protocol, ep config.EndpointsConfig) (string, error) {
	var raw string
	switch proto {
	case protocol.ProtoOpenAIChat:
		raw = ep.Chat
	case protocol.ProtoOpenAIResponses:
		raw = ep.Responses
	case protocol.ProtoAnthropicMessages:
		raw = ep.Anthropic
	case protocol.ProtoGemini:
		raw = ep.Gemini
	}
	clean := strings.TrimRight(strings.TrimSpace(raw), "/")
	if clean == "" {
		return "", fmt.Errorf("provider does not configure a native %s endpoint", proto)
	}
	return clean, nil
}

func resolveAuthHeader(proto protocol.Protocol, mode, apiKey string) (string, string) {
	if apiKey == "" {
		return "", ""
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "x-api-key":
		return "x-api-key", apiKey
	case "x-goog-api-key":
		return "x-goog-api-key", apiKey
	case "bearer":
		return "Authorization", "Bearer " + apiKey
	default:
		return defaultAuthHeaderForProtocol(proto, apiKey)
	}
}

func defaultAuthHeaderForProtocol(proto protocol.Protocol, apiKey string) (string, string) {
	switch proto {
	case protocol.ProtoAnthropicMessages:
		return "x-api-key", apiKey
	case protocol.ProtoGemini:
		return "x-goog-api-key", apiKey
	case protocol.ProtoOpenAIChat, protocol.ProtoOpenAIResponses:
		return "Authorization", "Bearer " + apiKey
	default:
		return "Authorization", "Bearer " + apiKey
	}
}
