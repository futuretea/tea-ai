package gateway

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
)

const maxLCPSampleBytes = 4096

var (
	isoTimestampRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)
	uuidMaskRe     = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	epochMaskRe    = regexp.MustCompile(`\b1[6789]\d{8}(?:\d{3})?\b`)
)

type resolvedRoute struct {
	Scope                   string
	Strategy                string
	Affinity                config.AffinityConfig
	BootstrapTimeout        time.Duration
	DisableBootstrapTimeout bool
	ThinkingOverride        *protocol.ThinkingSpec
	Candidates              []Candidate
}

func (h *Handler) resolveRoute(
	cfg *config.Config,
	proto protocol.Protocol,
	modelRef protocol.ModelRef,
	suffix string,
) (resolvedRoute, int, error) {
	return h.resolveRouteWithCross(cfg, proto, modelRef, suffix, protocol.IsCrossProtocolEligible(proto, suffix))
}

func (h *Handler) resolveNativeOnlyRoute(
	cfg *config.Config,
	proto protocol.Protocol,
	modelRef protocol.ModelRef,
	suffix string,
) (resolvedRoute, int, error) {
	return h.resolveRouteWithCross(cfg, proto, modelRef, suffix, false)
}

func (h *Handler) resolveRouteWithCross(
	cfg *config.Config,
	proto protocol.Protocol,
	modelRef protocol.ModelRef,
	suffix string,
	allowCross bool,
) (resolvedRoute, int, error) {
	if cfg == nil {
		return resolvedRoute{}, http.StatusServiceUnavailable, fmt.Errorf("gateway config is not loaded")
	}
	prefix, rest, ok := splitModelRef(modelRef.Base)
	if !ok {
		return resolvedRoute{}, http.StatusBadRequest, fmt.Errorf("model %q must use <provider>/<model> or group/<id> format", modelRef.Base+modelRef.RawSuffix)
	}
	if prefix == "group" {
		route, code, err := resolveGroupRoute(cfg, proto, rest, allowCross)
		route.ThinkingOverride = modelRef.Thinking
		return route, code, err
	}
	route, code, err := resolvePhysicalRoute(cfg, proto, prefix, rest, allowCross)
	route.ThinkingOverride = modelRef.Thinking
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
	p := rawProvider.Effective()
	if !p.IsEnabled() {
		return resolvedRoute{}, http.StatusForbidden, fmt.Errorf("provider %q is disabled", providerID)
	}
	upProto, err := protocol.SelectUpstreamProtocol(proto, p.Endpoints, allowCross && !p.PassthroughOnly)
	if err != nil {
		if p.PassthroughOnly {
			return resolvedRoute{}, http.StatusBadRequest, fmt.Errorf("provider %q is passthrough_only and does not configure a native %s endpoint", providerID, proto)
		}
		return resolvedRoute{}, http.StatusBadRequest, err
	}
	if err := protocol.ValidateUpstreamModel(upProto, modelID); err != nil {
		return resolvedRoute{}, http.StatusBadRequest, err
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
	gm, err := config.ParseGroupMember(member)
	if err != nil {
		return nil
	}
	rawProv, ok := cfg.Providers[gm.ProviderID]
	if !ok {
		return nil
	}
	p := rawProv.Effective()
	if !p.IsEnabled() {
		return nil
	}
	upProto, err := protocol.SelectUpstreamProtocol(proto, p.Endpoints, allowCross && !p.PassthroughOnly)
	if err != nil || protocol.ValidateUpstreamModel(upProto, gm.ModelID) != nil {
		return nil
	}
	return expandProviderCandidates(gm.ProviderID, gm.ModelID, gm.KeyID, upProto, p)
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
			MaxConcurrency:   k.MaxConcurrency,
			MaxRPM:           k.MaxRPM,
			AccountsAtOnce:   p.AccountsAtOnce,
			MinIntervalMs:    k.MinIntervalMs,
			Max5hRequests:    k.Max5hRequests,
			MaxRPD:           k.MaxRPD,
			MaxDayTokens:     k.MaxDayTokens,
			TLSFingerprint:   k.TLSFingerprint,
			CostPerMTok:      cost,
			UpstreamProtocol: upProto,
			Provider:         p,
		})
	}
	return out
}

func (h *Handler) buildTargetSpec(
	cand Candidate,
	in inboundRequest,
	thinkingOverride *protocol.ThinkingSpec,
) (protocol.TargetSpec, error) {
	upProto := cand.UpstreamProtocol
	if upProto == "" {
		upProto = in.Proto
	}
	apiKey, err := config.ResolveKeyRef(cand.APIKeyRef, h.opts.Getenv, h.opts.VaultGet)
	if err != nil {
		return protocol.TargetSpec{}, err
	}
	if apiKey != "" && h.opts.Redactor != nil {
		h.opts.Redactor.Add(apiKey)
	}
	ep, err := protocol.BuildUpstreamEndpoint(protocol.EndpointOptions{
		ClientProtocol:   in.Proto,
		UpstreamProtocol: upProto,
		Endpoints:        cand.Provider.Endpoints,
		UpstreamModel:    cand.ModelID,
		Suffix:           in.Suffix,
		RawQuery:         in.RawQuery,
		AuthHeader:       cand.Provider.AuthHeader,
		APIKey:           apiKey,
		Stream:           in.Signals.Stream,
	})
	if err != nil {
		return protocol.TargetSpec{}, err
	}
	return protocol.TargetSpec{
		Protocol:         in.Proto,
		UpstreamProtocol: upProto,
		UpstreamURL:      ep.URL,
		UpstreamModel:    cand.ModelID,
		AuthHeaderName:   ep.AuthHeaderName,
		AuthHeaderValue:  ep.AuthHeaderValue,
		ExtraHeaders:     cand.Provider.Headers,
		RewriteBody:      in.RewriteBody,
		PassthroughOnly:  cand.Provider.PassthroughOnly,
		ThinkingOverride: thinkingOverride,
		PayloadRules: protocol.PayloadRules{
			Default:  cand.Provider.Payload.Default,
			Override: cand.Provider.Payload.Override,
			Filter:   cand.Provider.Payload.Filter,
		},
		GeminiStream: ep.GeminiStream,
	}, nil
}

func splitModelRef(raw string) (providerID, upstreamModel string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	prov, rest, found := strings.Cut(trimmed, "/")
	if !found || strings.TrimSpace(prov) == "" || strings.TrimSpace(rest) == "" {
		return "", "", false
	}
	return strings.TrimSpace(prov), strings.TrimSpace(rest), true
}

// ExtractSessionSignal derives a stable session identifier and whether the
// current request is a tool-result continuation inside an active turn.
func ExtractSessionSignal(r *http.Request, body []byte, proto protocol.Protocol) (sessionID string, withinTurn bool) {
	return sessionSignalFromSignals(protocol.InspectInboundRequest(proto, r, body, ""))
}

// SessionFingerprint computes a deterministic cross-protocol LCP hash over the
// masked system prompt and initial user message so changing timestamps/UUIDs
// never bust prompt-cache session affinity.
func SessionFingerprint(body []byte, proto protocol.Protocol) string {
	if len(body) == 0 {
		return ""
	}
	return fingerprintPrefixTexts(protocol.InspectInboundRequest(proto, nil, body, "").PrefixTexts)
}

func sessionSignalFromSignals(sig protocol.InboundSignals) (string, bool) {
	if sig.ExplicitSessionID != "" {
		return "sess:" + sig.ExplicitSessionID, sig.WithinTurn
	}
	if fp := fingerprintPrefixTexts(sig.PrefixTexts); fp != "" {
		return "lcp:" + fp, sig.WithinTurn
	}
	return "", sig.WithinTurn
}

func fingerprintPrefixTexts(texts []string) string {
	if len(texts) == 0 {
		return ""
	}
	h := sha256.New()
	anyNonEmpty := false
	for i, text := range texts {
		if text != "" {
			anyNonEmpty = true
		}
		if i > 0 {
			_, _ = h.Write([]byte{0})
		}
		_, _ = h.Write([]byte(maskDynamicTokens(sampleBounded(text))))
	}
	if !anyNonEmpty {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

func maskDynamicTokens(s string) string {
	s = isoTimestampRe.ReplaceAllString(s, "<TS>")
	s = uuidMaskRe.ReplaceAllString(s, "<UUID>")
	s = epochMaskRe.ReplaceAllString(s, "<EPOCH>")
	return strings.TrimSpace(s)
}

func sampleBounded(s string) string {
	if len(s) <= maxLCPSampleBytes {
		return s
	}
	third := maxLCPSampleBytes / 3
	mid := len(s) / 2
	return s[:third] + "|" + s[mid-third/2:mid+third/2] + "|" + s[len(s)-third:]
}

func resolveWSTurnModelSpec(caller *CallerIdentity, cand Candidate, routeScope string, baseSpec protocol.TargetSpec, rawModel string, hasModel, isFirst bool) (protocol.TargetSpec, string, string) {
	spec := baseSpec
	if isFirst || !hasModel || strings.TrimSpace(rawModel) == "" {
		return spec, "", ""
	}
	modelRef, allowed := resolveModelRefForCaller(caller, rawModel)
	if !allowed {
		return spec, "model_not_allowed", "requested model is not permitted for this API key"
	}
	prefix, rest, ok := splitModelRef(modelRef.Base)
	if !ok {
		return spec, "invalid_request", `model must use <provider>/<model> or group/<id> format`
	}
	if prefix == cand.ProviderID {
		spec.UpstreamModel, spec.ThinkingOverride = rest, modelRef.Thinking
		return spec, "", ""
	}
	if prefix == "group" && "group/"+rest == routeScope {
		spec.ThinkingOverride = modelRef.Thinking
		return spec, "", ""
	}
	return spec, "model_switch_unsupported", "switching to a different provider mid-WebSocket is not supported; open a new WebSocket connection"
}

func (h *Handler) resolveInitialWSRoutePayload(r *http.Request, caller *CallerIdentity, cfg *config.Config, firstFrame []byte) (resolvedRoute, protocol.InboundSignals, string, string) {
	rawModel, ok := protocol.ExtractTopLevelModel(firstFrame)
	if !ok || strings.TrimSpace(rawModel) == "" {
		return resolvedRoute{}, protocol.InboundSignals{}, "invalid_request", `first WebSocket frame must include string field "model" in <provider>/<model> format`
	}
	modelRef, allowed := resolveModelRefForCaller(caller, rawModel)
	if !allowed {
		return resolvedRoute{}, protocol.InboundSignals{}, "model_not_allowed", "requested model is not permitted for this API key"
	}
	route, _, err := h.resolveNativeOnlyRoute(cfg, protocol.ProtoOpenAIResponses, modelRef, "/responses")
	if err != nil {
		return resolvedRoute{}, protocol.InboundSignals{}, "routing_error", h.cleanError(err)
	}
	return route, protocol.InspectInboundRequest(protocol.ProtoOpenAIResponses, r, firstFrame, "/responses"), "", ""
}

func isInlineClientError(rawBody, lowerBody string) bool {
	if containsAny(lowerBody, `"invalid_request_error"`, `"invalid_request"`) {
		return true
	}
	var obj map[string]any
	if json.Unmarshal([]byte(rawBody), &obj) != nil || obj == nil {
		return false
	}
	if st, ok := obj["status"].(float64); ok && int(st) == http.StatusBadRequest {
		return true
	}
	if inner, ok := obj["error"].(map[string]any); ok {
		if st, ok := inner["status"].(float64); ok && int(st) == http.StatusBadRequest {
			return true
		}
	}
	return false
}
