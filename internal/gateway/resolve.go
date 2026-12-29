package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/protocol/ir"
)

type resolvedRoute struct {
	Scope                   string
	Strategy                string
	Affinity                config.AffinityConfig
	BootstrapTimeout        time.Duration
	DisableBootstrapTimeout bool
	ThinkingOverride        *ir.ThinkingSpec
	Candidates              []Candidate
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
	cleanModel, thinkingOverride := ir.ParseModelThinkingSuffix(rawModel)
	prefix, rest, ok := splitModelRef(cleanModel)
	if !ok {
		return resolvedRoute{}, http.StatusBadRequest, fmt.Errorf("model %q must use <provider>/<model> or group/<id> format", rawModel)
	}
	allowCross := isCrossProtocolEligible(proto, suffix)
	if prefix == "group" {
		route, code, err := resolveGroupRoute(cfg, proto, rest, allowCross)
		route.ThinkingOverride = thinkingOverride
		return route, code, err
	}
	route, code, err := resolvePhysicalRoute(cfg, proto, prefix, rest, allowCross)
	route.ThinkingOverride = thinkingOverride
	return route, code, err
}

func resolvePhysicalRoute(
	cfg *config.Config,
	proto protocol.Protocol,
	providerID, modelID string,
	allowCross bool,
) (resolvedRoute, int, error) {
	rawProvider, exists := cfg.Providers[providerID]
	if !exists {
		return resolvedRoute{}, http.StatusNotFound, fmt.Errorf("unknown provider %q", providerID)
	}
	p := catalog.ApplyPresetDefaults(rawProvider)
	if !p.IsEnabled() {
		return resolvedRoute{}, http.StatusForbidden, fmt.Errorf("provider %q is disabled", providerID)
	}
	if err := catalog.ValidateEffectiveProvider(providerID, rawProvider); err != nil {
		return resolvedRoute{}, http.StatusForbidden, err
	}
	upProto, err := selectUpstreamProtocol(proto, p.Endpoints, allowCross && !p.PassthroughOnly)
	if err != nil {
		if p.PassthroughOnly {
			return resolvedRoute{}, http.StatusBadRequest, fmt.Errorf("provider %q is passthrough_only and does not configure a native %s endpoint", providerID, proto)
		}
		return resolvedRoute{}, http.StatusBadRequest, err
	}
	if upProto == protocol.ProtoGemini {
		if _, ok := protocol.EscapeModelPathSegments(modelID); !ok {
			return resolvedRoute{}, http.StatusBadRequest, fmt.Errorf("%w: invalid Gemini model identifier %q", protocol.ErrInvalidRequest, modelID)
		}
	}
	cands := expandProviderCandidates(providerID, modelID, "", upProto, p)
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
	groupID string,
	allowCross bool,
) (resolvedRoute, int, error) {
	grp, exists := cfg.Groups[groupID]
	if !exists {
		return resolvedRoute{}, http.StatusNotFound, fmt.Errorf("unknown route group %q", groupID)
	}
	cands := expandGroupCandidates(cfg, grp.Members, proto, allowCross)
	if len(cands) == 0 {
		return resolvedRoute{}, http.StatusBadRequest, fmt.Errorf("group %q has no enabled candidates supporting %s", groupID, proto)
	}
	var bootTimeout time.Duration
	disableBoot := grp.BootstrapTimeoutSeconds < 0
	if grp.BootstrapTimeoutSeconds > 0 {
		bootTimeout = time.Duration(grp.BootstrapTimeoutSeconds) * time.Second
	}
	return resolvedRoute{
		Scope:                   "group/" + groupID,
		Strategy:                grp.Strategy,
		Affinity:                grp.Affinity,
		BootstrapTimeout:        bootTimeout,
		DisableBootstrapTimeout: disableBoot,
		Candidates:              cands,
	}, http.StatusOK, nil
}

func expandGroupCandidates(cfg *config.Config, members []string, proto protocol.Protocol, allowCross bool) []Candidate {
	var cands []Candidate
	seen := make(map[string]struct{})
	for _, member := range members {
		for _, c := range expandSingleGroupMember(cfg, member, proto, allowCross) {
			if _, dup := seen[c.ID]; dup {
				continue
			}
			seen[c.ID] = struct{}{}
			cands = append(cands, c)
		}
	}
	return cands
}

func expandSingleGroupMember(cfg *config.Config, member string, proto protocol.Protocol, allowCross bool) []Candidate {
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
	if !p.IsEnabled() || catalog.ValidateEffectiveProvider(provID, rawProv) != nil {
		return nil
	}
	upProto, err := selectUpstreamProtocol(proto, p.Endpoints, allowCross && !p.PassthroughOnly)
	if err != nil {
		return nil
	}
	if upProto == protocol.ProtoGemini {
		if _, ok := protocol.EscapeModelPathSegments(modelID); !ok {
			return nil
		}
	}
	return expandProviderCandidates(provID, modelID, keyFilter, upProto, p)
}

func isCrossProtocolEligible(proto protocol.Protocol, suffix string) bool {
	if suffix == "/messages/count_tokens" {
		return false
	}
	if proto == protocol.ProtoGemini {
		return suffix == ":generateContent" || suffix == ":streamGenerateContent"
	}
	return true
}

func selectUpstreamProtocol(clientProto protocol.Protocol, ep config.EndpointsConfig, allowCross bool) (protocol.Protocol, error) {
	if _, err := selectProtocolBaseURL(clientProto, ep); err == nil {
		return clientProto, nil
	}
	if !allowCross {
		return "", fmt.Errorf("provider does not configure a native %s endpoint", clientProto)
	}
	for _, fallback := range []protocol.Protocol{
		protocol.ProtoAnthropicMessages,
		protocol.ProtoOpenAIResponses,
		protocol.ProtoOpenAIChat,
		protocol.ProtoGemini,
	} {
		if _, err := selectProtocolBaseURL(fallback, ep); err == nil {
			return fallback, nil
		}
	}
	return "", fmt.Errorf("provider has no configured upstream protocol endpoints")
}

func expandProviderCandidates(providerID, modelID, keyFilter string, upProto protocol.Protocol, p config.ProviderConfig) []Candidate {
	keys := p.EffectiveKeys()
	cost := estimateBlendedCost(modelID, p)
	var out []Candidate
	for _, k := range keys {
		if keyFilter != "" && k.ID != keyFilter {
			continue
		}
		out = append(out, Candidate{
			ID:               providerID + "/" + modelID + "#" + k.ID,
			ProviderID:       providerID,
			KeyID:            k.ID,
			ModelID:          modelID,
			APIKeyRef:        k.APIKey,
			Weight:           k.Weight,
			Priority:         k.Priority,
			ProxyURL:         k.ProxyURL,
			DisableCooling:   k.DisableCooling,
			CostPerMTok:      cost,
			UpstreamProtocol: upProto,
			Provider:         p,
		})
	}
	return out
}

func (h *Handler) buildTargetSpec(
	cand Candidate,
	clientProto protocol.Protocol,
	body []byte,
	suffix string,
	rawQuery string,
	rewriteBody bool,
	thinkingOverride *ir.ThinkingSpec,
) (protocol.TargetSpec, error) {
	upProto := cand.UpstreamProtocol
	if upProto == "" {
		upProto = clientProto
	}
	streamReq := detectStreamRequest(clientProto, body, suffix)
	upSuffix, upQuery := resolveUpstreamSuffixAndQuery(clientProto, upProto, suffix, rawQuery, streamReq)
	upstreamURL, err := buildUpstreamURL(upProto, cand.Provider.Endpoints, cand.ModelID, upSuffix, upQuery)
	if err != nil {
		return protocol.TargetSpec{}, err
	}
	apiKey, err := config.ResolveKeyRef(cand.APIKeyRef, h.opts.Getenv, h.opts.VaultGet)
	if err != nil {
		return protocol.TargetSpec{}, err
	}
	if apiKey != "" && h.opts.Redactor != nil {
		h.opts.Redactor.Add(apiKey)
	}
	authName, authVal := resolveAuthHeader(upProto, cand.Provider.AuthHeader, apiKey)
	return protocol.TargetSpec{
		Protocol:         clientProto,
		UpstreamProtocol: upProto,
		UpstreamURL:      upstreamURL,
		UpstreamModel:    cand.ModelID,
		AuthHeaderName:   authName,
		AuthHeaderValue:  authVal,
		ExtraHeaders:     cand.Provider.Headers,
		RewriteBody:      rewriteBody,
		PassthroughOnly:  cand.Provider.PassthroughOnly,
		ThinkingOverride: thinkingOverride,
		PayloadRules: protocol.PayloadRules{
			Default:  cand.Provider.Payload.Default,
			Override: cand.Provider.Payload.Override,
			Filter:   cand.Provider.Payload.Filter,
		},
		GeminiStream: clientProto == protocol.ProtoGemini && strings.Contains(strings.ToLower(suffix), "stream"),
	}, nil
}

func detectStreamRequest(proto protocol.Protocol, body []byte, suffix string) bool {
	if proto == protocol.ProtoGemini {
		return strings.Contains(strings.ToLower(suffix), "stream")
	}
	var top struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &top)
	return top.Stream
}

func resolveUpstreamSuffixAndQuery(clientProto, upProto protocol.Protocol, suffix, rawQuery string, streamReq bool) (string, string) {
	if clientProto == upProto {
		return suffix, rawQuery
	}
	switch upProto {
	case protocol.ProtoOpenAIChat:
		return "/chat/completions", ""
	case protocol.ProtoOpenAIResponses:
		return "/responses", ""
	case protocol.ProtoAnthropicMessages:
		return "/messages", ""
	case protocol.ProtoGemini:
		if streamReq {
			return ":streamGenerateContent", "alt=sse"
		}
		return ":generateContent", ""
	default:
		return suffix, rawQuery
	}
}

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
			return "", fmt.Errorf("%w: invalid Gemini model identifier %q", protocol.ErrInvalidRequest, upstreamModel)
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
