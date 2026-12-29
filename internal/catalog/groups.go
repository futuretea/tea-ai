package catalog

import (
	"sort"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
)

func buildGroupModelEntries(cfg *config.Config, byID map[string]ModelEntry) []ModelEntry {
	if len(cfg.Groups) == 0 {
		return nil
	}
	groupIDs := make([]string, 0, len(cfg.Groups))
	for id := range cfg.Groups {
		groupIDs = append(groupIDs, id)
	}
	sort.Strings(groupIDs)

	out := make([]ModelEntry, 0, len(groupIDs))
	for _, gid := range groupIDs {
		out = append(out, decorateGroupModel(gid, cfg.Groups[gid], cfg.Providers, byID))
	}
	return out
}

type groupMetaAcc struct {
	ctxLen        int
	maxOut        int
	reasoning     bool
	levels        []string
	native        []string
	hasNative     bool
	modalities    []string
	hasModalities bool
	pricing       *OpenRouterPricing
}

func (a *groupMetaAcc) mergeEndpoints(ep []string) {
	if !a.hasNative {
		a.native = append([]string(nil), ep...)
		a.hasNative = true
		return
	}
	a.native = intersectStrings(a.native, ep)
}

func (a *groupMetaAcc) mergeModalities(mods []string) {
	effective := mods
	if len(effective) == 0 {
		effective = []string{"text"}
	}
	if !a.hasModalities {
		a.modalities = append([]string(nil), effective...)
		a.hasModalities = true
		return
	}
	a.modalities = intersectStrings(a.modalities, effective)
}

func (a *groupMetaAcc) mergeEntry(m ModelEntry) {
	a.ctxLen = minPositive(a.ctxLen, m.ContextLength)
	a.maxOut = minPositive(a.maxOut, m.MaxOutputTokens)
	a.reasoning = a.reasoning || m.Reasoning
	if len(a.levels) == 0 && len(m.ReasoningLevels) > 0 {
		a.levels = append([]string(nil), m.ReasoningLevels...)
	}
	if m.Modalities != nil {
		a.mergeModalities(m.Modalities.Input)
	} else {
		a.mergeModalities(nil)
	}
	if a.pricing == nil && m.Pricing != nil {
		a.pricing = m.Pricing
	}
}

func (a *groupMetaAcc) mergeStatic(modelID string) {
	meta, ok := LookupMetadata(modelID)
	if !ok {
		a.mergeModalities(nil)
		return
	}
	a.ctxLen = minPositive(a.ctxLen, meta.ContextLength)
	a.maxOut = minPositive(a.maxOut, meta.MaxOutputTokens)
	a.reasoning = a.reasoning || meta.Reasoning
	if len(a.levels) == 0 && len(meta.ReasoningLevels) > 0 {
		a.levels = append([]string(nil), meta.ReasoningLevels...)
	}
	a.mergeModalities(meta.InputModalities)
	if a.pricing == nil && meta.Pricing != nil {
		a.pricing = buildOpenRouterPricing(nil, meta.Pricing, nil)
	}
}

func providerHasActiveKey(p config.ProviderConfig, keyFilter string) bool {
	keys := p.EffectiveKeys()
	if len(keys) == 0 {
		return false
	}
	if keyFilter == "" {
		return true
	}
	for _, k := range keys {
		if k.ID == keyFilter {
			return true
		}
	}
	return false
}

func decorateGroupModel(gid string, g config.RouteGroupConfig, providers map[string]config.ProviderConfig, byID map[string]ModelEntry) ModelEntry {
	var acc groupMetaAcc
	for _, member := range g.Members {
		gm, err := config.ParseGroupMember(member)
		if err != nil {
			continue
		}
		rawProv, exists := providers[gm.ProviderID]
		if !exists || config.ValidateProvider(gm.ProviderID, rawProv) != nil {
			continue
		}
		p := rawProv.Effective()
		if !p.IsEnabled() || !providerHasActiveKey(p, gm.KeyID) {
			continue
		}
		if m, ok := byID[strings.ToLower(gm.ProviderID+"/"+gm.ModelID)]; ok {
			acc.mergeEndpoints(m.NativeEndpoints)
			acc.mergeEntry(m)
		} else {
			acc.mergeEndpoints(resolveModelNativeEndpoints(gm.ModelID, nil, NativeEndpointsFor(p.Endpoints), isMultiVendorAggregator(p)))
			acc.mergeStatic(gm.ModelID)
		}
	}

	ctxLen := firstPositive(acc.ctxLen, defaultContextWindow)
	maxOut := firstPositive(acc.maxOut, defaultMaxOutput)
	inputMods := acc.modalities
	if len(inputMods) == 0 {
		inputMods = []string{"text"}
	}
	entry := ModelEntry{
		ID:              "group/" + gid,
		Object:          "model",
		OwnedBy:         "group",
		DisplayName:     firstNonEmpty(g.Name, "group/"+gid),
		ContextLength:   ctxLen,
		ContextWindow:   ctxLen,
		MaxInputTokens:  ctxLen,
		MaxOutputTokens: maxOut,
		Reasoning:       acc.reasoning,
		ReasoningLevels: acc.levels,
		Modalities:      &Modalities{Input: inputMods, Output: []string{"text"}},
		NativeEndpoints: acc.native,
		Pricing:         acc.pricing,
	}
	for _, level := range acc.levels {
		entry.SupportedReasoningLevels = append(entry.SupportedReasoningLevels, ReasoningEffort{Effort: level})
	}
	return entry
}

func minPositive(cur, candidate int) int {
	if candidate <= 0 {
		return cur
	}
	if cur <= 0 || candidate < cur {
		return candidate
	}
	return cur
}

func intersectStrings(a, b []string) []string {
	set := make(map[string]struct{}, len(b))
	for _, s := range b {
		set[s] = struct{}{}
	}
	var out []string
	for _, s := range a {
		if _, ok := set[s]; ok {
			out = append(out, s)
		}
	}
	return out
}
