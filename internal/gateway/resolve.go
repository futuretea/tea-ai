package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
)

type resolvedRoute struct {
	Scope            string
	Strategy         string
	Affinity         config.AffinityConfig
	BootstrapTimeout time.Duration
	Candidates       []Candidate
}

func (h *Handler) resolveRoute(
	cfg *config.Config,
	proto protocol.Protocol,
	rawModel string,
	suffix string,
	rawQuery string,
) (resolvedRoute, int, error) {
	if cfg == nil {
		return resolvedRoute{}, http.StatusServiceUnavailable, fmt.Errorf("gateway config is not loaded")
	}
	prefix, rest, ok := splitModelRef(rawModel)
	if !ok {
		return resolvedRoute{}, http.StatusBadRequest, fmt.Errorf("model %q must use <provider>/<model> or group/<id> format", rawModel)
	}
	if prefix == "group" {
		return resolveGroupRoute(cfg, proto, rest, suffix, rawQuery)
	}
	return resolvePhysicalRoute(cfg, proto, prefix, rest, suffix, rawQuery)
}

func resolvePhysicalRoute(
	cfg *config.Config,
	proto protocol.Protocol,
	providerID, modelID, suffix, rawQuery string,
) (resolvedRoute, int, error) {
	rawProvider, exists := cfg.Providers[providerID]
	if !exists {
		return resolvedRoute{}, http.StatusNotFound, fmt.Errorf("unknown provider %q", providerID)
	}
	p := catalog.ApplyPresetDefaults(rawProvider)
	if !p.IsEnabled() {
		return resolvedRoute{}, http.StatusForbidden, fmt.Errorf("provider %q is disabled", providerID)
	}
	if _, err := buildUpstreamURL(proto, p.Endpoints, modelID, suffix, rawQuery); err != nil {
		return resolvedRoute{}, http.StatusBadRequest, err
	}
	cands := expandProviderCandidates(providerID, modelID, "", p)
	if len(cands) == 0 {
		return resolvedRoute{}, http.StatusServiceUnavailable, fmt.Errorf("provider %q has no enabled api keys", providerID)
	}
	return resolvedRoute{
		Scope:      "provider/" + providerID + "/" + modelID,
		Strategy:   "order",
		Affinity:   config.AffinityConfig{Mode: "auto", RebindOn: "quota"},
		Candidates: cands,
	}, http.StatusOK, nil
}

func resolveGroupRoute(
	cfg *config.Config,
	proto protocol.Protocol,
	groupID, suffix, rawQuery string,
) (resolvedRoute, int, error) {
	grp, exists := cfg.Groups[groupID]
	if !exists {
		return resolvedRoute{}, http.StatusNotFound, fmt.Errorf("unknown route group %q", groupID)
	}
	cands := expandGroupCandidates(cfg, grp.Members, proto, suffix, rawQuery)
	if len(cands) == 0 {
		return resolvedRoute{}, http.StatusBadRequest, fmt.Errorf("group %q has no enabled candidates supporting %s", groupID, proto)
	}
	var bootTimeout time.Duration
	if grp.BootstrapTimeoutSeconds > 0 {
		bootTimeout = time.Duration(grp.BootstrapTimeoutSeconds) * time.Second
	}
	return resolvedRoute{
		Scope:            "group/" + groupID,
		Strategy:         grp.Strategy,
		Affinity:         grp.Affinity,
		BootstrapTimeout: bootTimeout,
		Candidates:       cands,
	}, http.StatusOK, nil
}

func expandGroupCandidates(cfg *config.Config, members []string, proto protocol.Protocol, suffix, rawQuery string) []Candidate {
	var cands []Candidate
	seen := make(map[string]struct{})
	for _, member := range members {
		for _, c := range expandSingleGroupMember(cfg, member, proto, suffix, rawQuery) {
			if _, dup := seen[c.ID]; dup {
				continue
			}
			seen[c.ID] = struct{}{}
			cands = append(cands, c)
		}
	}
	return cands
}

func expandSingleGroupMember(cfg *config.Config, member string, proto protocol.Protocol, suffix, rawQuery string) []Candidate {
	base, keyFilter, _ := strings.Cut(strings.TrimSpace(member), "#")
	provID, modelID, ok := splitModelRef(base)
	if !ok {
		return nil
	}
	rawProv, ok := cfg.Providers[provID]
	if !ok {
		return nil
	}
	p := catalog.ApplyPresetDefaults(rawProv)
	if !p.IsEnabled() {
		return nil
	}
	if _, err := buildUpstreamURL(proto, p.Endpoints, modelID, suffix, rawQuery); err != nil {
		return nil
	}
	return expandProviderCandidates(provID, modelID, keyFilter, p)
}

func expandProviderCandidates(providerID, modelID, keyFilter string, p config.ProviderConfig) []Candidate {
	keys := p.EffectiveKeys()
	cost := estimateBlendedCost(modelID, p.Models[modelID])
	var out []Candidate
	for _, k := range keys {
		if keyFilter != "" && k.ID != keyFilter {
			continue
		}
		out = append(out, Candidate{
			ID:             providerID + "/" + modelID + "#" + k.ID,
			ProviderID:     providerID,
			KeyID:          k.ID,
			ModelID:        modelID,
			APIKeyRef:      k.APIKey,
			Weight:         k.Weight,
			Priority:       k.Priority,
			ProxyURL:       k.ProxyURL,
			DisableCooling: k.DisableCooling,
			CostPerMTok:    cost,
			Provider:       p,
		})
	}
	return out
}

func estimateBlendedCost(modelID string, ov config.ModelOverride) float64 {
	var inCost, outCost float64
	hasPrice := false
	if meta, ok := catalog.LookupMetadata(modelID); ok && meta.Pricing != nil {
		inCost = meta.Pricing.Input
		outCost = meta.Pricing.Output
		hasPrice = true
	}
	if ov.Pricing != nil {
		if ov.Pricing.Input != nil {
			inCost = *ov.Pricing.Input
			hasPrice = true
		}
		if ov.Pricing.Output != nil {
			outCost = *ov.Pricing.Output
			hasPrice = true
		}
	}
	if !hasPrice {
		return 1e9
	}
	return (inCost + 3*outCost) / 4
}

func (h *Handler) buildTargetSpec(
	cand Candidate,
	proto protocol.Protocol,
	suffix string,
	rawQuery string,
	rewriteBody bool,
) (protocol.TargetSpec, error) {
	upstreamURL, err := buildUpstreamURL(proto, cand.Provider.Endpoints, cand.ModelID, suffix, rawQuery)
	if err != nil {
		return protocol.TargetSpec{}, err
	}
	apiKey, err := config.ResolveKeyRef(cand.APIKeyRef, h.opts.Getenv, h.opts.VaultGet)
	if err != nil {
		return protocol.TargetSpec{}, err
	}
	authName, authVal := resolveAuthHeader(proto, cand.Provider.AuthHeader, apiKey)
	return protocol.TargetSpec{
		Protocol:        proto,
		UpstreamURL:     upstreamURL,
		UpstreamModel:   cand.ModelID,
		AuthHeaderName:  authName,
		AuthHeaderValue: authVal,
		ExtraHeaders:    cand.Provider.Headers,
		RewriteBody:     rewriteBody,
	}, nil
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
