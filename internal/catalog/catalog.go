package catalog

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	defaultFetchTimeout  = 8 * time.Second
	maxCatalogBodyBytes  = 4 << 20
	defaultContextWindow = 128000
	defaultMaxOutput     = 16384
)

type OpenRouterPricing struct {
	Prompt          string `json:"prompt,omitempty"`
	Completion      string `json:"completion,omitempty"`
	InputCacheRead  string `json:"input_cache_read,omitempty"`
	InputCacheWrite string `json:"input_cache_write,omitempty"`
}

type Modalities struct {
	Input  []string `json:"input,omitempty"`
	Output []string `json:"output,omitempty"`
}

type ReasoningEffort struct {
	Effort string `json:"effort"`
}

type ModelEntry struct {
	ID                       string             `json:"id"`
	Object                   string             `json:"object"`
	OwnedBy                  string             `json:"owned_by"`
	DisplayName              string             `json:"display_name,omitempty"`
	ContextLength            int                `json:"context_length,omitempty"`
	ContextWindow            int                `json:"context_window,omitempty"`
	MaxInputTokens           int                `json:"max_input_tokens,omitempty"`
	MaxOutputTokens          int                `json:"max_output_tokens,omitempty"`
	Reasoning                bool               `json:"reasoning,omitempty"`
	ReasoningLevels          []string           `json:"reasoning_levels,omitempty"`
	SupportedReasoningLevels []ReasoningEffort  `json:"supported_reasoning_levels,omitempty"`
	Modalities               *Modalities        `json:"modalities,omitempty"`
	NativeEndpoints          []string           `json:"native_endpoints,omitempty"`
	Pricing                  *OpenRouterPricing `json:"pricing,omitempty"`
}

type upstreamModel struct {
	ID                       string             `json:"id"`
	OwnedBy                  string             `json:"owned_by,omitempty"`
	DisplayName              string             `json:"display_name,omitempty"`
	ContextLength            int                `json:"context_length,omitempty"`
	ContextWindow            int                `json:"context_window,omitempty"`
	MaxInputTokens           int                `json:"max_input_tokens,omitempty"`
	MaxOutputTokens          int                `json:"max_output_tokens,omitempty"`
	Reasoning                *bool              `json:"reasoning,omitempty"`
	ReasoningLevels          []string           `json:"reasoning_levels,omitempty"`
	SupportedReasoningLevels []ReasoningEffort  `json:"supported_reasoning_levels,omitempty"`
	Modalities               *Modalities        `json:"modalities,omitempty"`
	NativeEndpoints          []string           `json:"native_endpoints,omitempty"`
	Pricing                  *OpenRouterPricing `json:"pricing,omitempty"`
}

type cacheFile struct {
	FetchedAt time.Time       `json:"fetched_at"`
	Models    []upstreamModel `json:"models"`
}

type Service struct {
	homeDir    string
	clientPool *foundation.OutboundClientPool
	cacheTTL   time.Duration
}

type KeyResolver func(providerID string, p config.ProviderConfig) (string, error)

func NewService(homeDir string, client *http.Client) *Service {
	if client == nil {
		client = foundation.DefaultOutboundHTTPClient(defaultFetchTimeout)
	}
	timeout := defaultFetchTimeout
	if client.Timeout > 0 {
		timeout = client.Timeout
	}
	pool := foundation.NewOutboundClientPool(client, func(proxyKey string) foundation.HTTPClientOptions {
		return foundation.HTTPClientOptions{
			Timeout:  timeout,
			ProxyURL: proxyKey,
		}
	})
	return &Service{
		homeDir:    homeDir,
		clientPool: pool,
		cacheTTL:   15 * time.Minute,
	}
}

// ProbeProvider tests live upstream connectivity for a single provider without
// swallowing errors or falling back to cached/preset lists. For NoList presets
// it reports skipped=true alongside the preset's static model count.
func (s *Service) ProbeProvider(ctx context.Context, id string, raw config.ProviderConfig, resolveKey KeyResolver) (int, bool, error) {
	if err := config.ValidateProvider(id, raw); err != nil {
		return 0, false, err
	}
	p := raw.Effective()
	if !p.IsEnabled() {
		return 0, false, nil
	}
	preset, hasPreset := LookupPreset(p.Preset)
	if hasPreset && preset.NoList {
		return len(preset.DefaultModels), true, nil
	}
	fetched, err := s.fetchUpstreamModels(ctx, id, p, resolveKey)
	if err != nil {
		return 0, false, err
	}
	s.writeCache(id, fetched)
	return len(fetched), false, nil
}

// ListModels aggregates decorated models across all enabled providers and route groups.
func (s *Service) ListModels(ctx context.Context, cfg *config.Config, resolveKey KeyResolver, forceRefresh bool) []ModelEntry {
	if cfg == nil {
		return []ModelEntry{}
	}
	ids := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var all []ModelEntry
	byID := make(map[string]ModelEntry)
	for _, id := range ids {
		rawProv := cfg.Providers[id]
		if config.ValidateProvider(id, rawProv) != nil {
			continue
		}
		p := rawProv.Effective()
		if !p.IsEnabled() {
			continue
		}
		for _, m := range s.providerModels(ctx, id, p, resolveKey, forceRefresh) {
			all = append(all, m)
			byID[strings.ToLower(m.ID)] = m
		}
	}
	all = append(all, buildGroupModelEntries(cfg, byID)...)
	return all
}

func (s *Service) providerModels(ctx context.Context, id string, p config.ProviderConfig, resolveKey KeyResolver, forceRefresh bool) []ModelEntry {
	rawList := appendOverrideModels(s.loadOrFetchUpstream(ctx, id, p, resolveKey, forceRefresh), p.Models)
	native := NativeEndpointsFor(p.Endpoints)

	out := make([]ModelEntry, 0, len(rawList))
	seen := make(map[string]struct{}, len(rawList))
	for _, raw := range rawList {
		modelID := strings.TrimSpace(raw.ID)
		if modelID == "" {
			continue
		}
		key := strings.ToLower(modelID)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		ov, _ := config.LookupModelOverride(p.Models, modelID)
		out = append(out, decorateModel(id, raw, native, isMultiVendorAggregator(p), ov))
	}
	return out
}

func appendOverrideModels(base []upstreamModel, overrides map[string]config.ModelOverride) []upstreamModel {
	if len(overrides) == 0 {
		return base
	}
	existing := make(map[string]struct{}, len(base))
	for _, m := range base {
		existing[strings.ToLower(m.ID)] = struct{}{}
	}
	extra := make([]string, 0, len(overrides))
	for id := range overrides {
		if _, ok := existing[strings.ToLower(id)]; !ok {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	for _, id := range extra {
		base = append(base, upstreamModel{ID: id})
	}
	return base
}

func (s *Service) loadOrFetchUpstream(ctx context.Context, id string, p config.ProviderConfig, resolveKey KeyResolver, forceRefresh bool) []upstreamModel {
	cached, cacheFresh := s.readCache(id)
	if !forceRefresh && cacheFresh && len(cached) > 0 {
		return cached
	}
	preset, hasPreset := LookupPreset(p.Preset)
	if !hasPreset || !preset.NoList {
		if fetched, err := s.fetchUpstreamModels(ctx, id, p, resolveKey); err == nil && len(fetched) > 0 {
			s.writeCache(id, fetched)
			return fetched
		}
	}
	if len(cached) > 0 {
		return cached
	}
	return presetDefaultModels(preset)
}

func presetDefaultModels(preset Preset) []upstreamModel {
	out := make([]upstreamModel, 0, len(preset.DefaultModels))
	for _, id := range preset.DefaultModels {
		out = append(out, upstreamModel{ID: id})
	}
	return out
}

func (s *Service) cachePath(providerID string) string {
	return filepath.Join(s.homeDir, "models", providerID+".json")
}

func (s *Service) readCache(providerID string) ([]upstreamModel, bool) {
	if s.homeDir == "" {
		return nil, false
	}
	path := s.cachePath(providerID)
	if err := paths.RefuseSymlink(path); err != nil {
		return nil, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var cf cacheFile
	if err := json.Unmarshal(raw, &cf); err != nil || len(cf.Models) == 0 {
		return nil, false
	}
	return cf.Models, time.Since(cf.FetchedAt) < s.cacheTTL
}

func (s *Service) writeCache(providerID string, models []upstreamModel) {
	if s.homeDir == "" || len(models) == 0 {
		return
	}
	if err := paths.EnsurePrivateDir(filepath.Join(s.homeDir, "models")); err != nil {
		return
	}
	payload, err := json.MarshalIndent(cacheFile{FetchedAt: time.Now().UTC(), Models: models}, "", "  ")
	if err != nil {
		return
	}
	_ = paths.AtomicWriteFile(s.cachePath(providerID), append(payload, '\n'), 0o600)
}

func decorateModel(providerID string, raw upstreamModel, native []string, narrowByFamily bool, ov config.ModelOverride) ModelEntry {
	meta, _ := LookupMetadata(raw.ID)
	rawLevels := extractUpstreamReasoningLevels(raw)
	reasoning := meta.Reasoning
	if raw.Reasoning != nil {
		reasoning = *raw.Reasoning
	}
	levels := meta.ReasoningLevels
	if len(rawLevels) > 0 {
		levels = rawLevels
		if raw.Reasoning == nil {
			reasoning = true
		}
	} else if raw.Reasoning != nil && !*raw.Reasoning {
		levels = nil
	}
	entry := ModelEntry{
		ID:              providerID + "/" + raw.ID,
		Object:          "model",
		OwnedBy:         providerID,
		DisplayName:     firstNonEmpty(ov.DisplayName, raw.DisplayName, meta.DisplayName, raw.ID),
		ContextLength:   firstPositive(ov.ContextLength, raw.ContextLength, raw.ContextWindow, raw.MaxInputTokens, meta.ContextLength, defaultContextWindow),
		MaxOutputTokens: firstPositive(ov.MaxOutputTokens, raw.MaxOutputTokens, meta.MaxOutputTokens, defaultMaxOutput),
		Reasoning:       reasoning,
		ReasoningLevels: append([]string(nil), levels...),
		NativeEndpoints: resolveModelNativeEndpoints(raw.ID, raw.NativeEndpoints, native, narrowByFamily),
	}
	entry.ContextWindow = entry.ContextLength
	entry.MaxInputTokens = entry.ContextLength
	applyReasoningOverride(&entry, ov)
	var rawInputs []string
	if raw.Modalities != nil {
		rawInputs = raw.Modalities.Input
	}
	applyModalities(&entry, meta.InputModalities, rawInputs, ov.InputModalities)
	entry.Pricing = buildOpenRouterPricing(raw.Pricing, meta.Pricing, ov.Pricing)
	return entry
}

func applyReasoningOverride(entry *ModelEntry, ov config.ModelOverride) {
	if ov.Reasoning != nil {
		entry.Reasoning = *ov.Reasoning
		if !*ov.Reasoning && len(ov.ReasoningLevels) == 0 {
			entry.ReasoningLevels = nil
		}
	}
	if len(ov.ReasoningLevels) > 0 {
		entry.ReasoningLevels = append([]string(nil), ov.ReasoningLevels...)
		entry.Reasoning = true
	}
	for _, level := range entry.ReasoningLevels {
		entry.SupportedReasoningLevels = append(entry.SupportedReasoningLevels, ReasoningEffort{Effort: level})
	}
}

func applyModalities(entry *ModelEntry, metaInputs, rawInputs, overrideInputs []string) {
	inputs := metaInputs
	if len(rawInputs) > 0 {
		inputs = rawInputs
	}
	if len(overrideInputs) > 0 {
		inputs = overrideInputs
	}
	if len(inputs) == 0 {
		inputs = []string{"text"}
	}
	entry.Modalities = &Modalities{Input: append([]string(nil), inputs...), Output: []string{"text"}}
}

func buildOpenRouterPricing(upstream *OpenRouterPricing, meta *PricePerMillion, ov *config.ModelPricingOverride) *OpenRouterPricing {
	out := &OpenRouterPricing{}
	applyMetaPricing(out, meta)
	applyUpstreamPricing(out, upstream)
	applyOverridePricing(out, ov)
	if out.Prompt == "" && out.Completion == "" && out.InputCacheRead == "" && out.InputCacheWrite == "" {
		return nil
	}
	return out
}

func applyMetaPricing(out *OpenRouterPricing, meta *PricePerMillion) {
	if meta == nil {
		return
	}
	out.Prompt = FormatPerTokenDecimal(meta.Input)
	out.Completion = FormatPerTokenDecimal(meta.Output)
	out.InputCacheRead = FormatPerTokenDecimal(meta.CacheRead)
	out.InputCacheWrite = FormatPerTokenDecimal(meta.CacheWrite)
}

func applyUpstreamPricing(out, upstream *OpenRouterPricing) {
	if upstream == nil {
		return
	}
	out.Prompt = firstNonEmpty(upstream.Prompt, out.Prompt)
	out.Completion = firstNonEmpty(upstream.Completion, out.Completion)
	out.InputCacheRead = firstNonEmpty(upstream.InputCacheRead, out.InputCacheRead)
	out.InputCacheWrite = firstNonEmpty(upstream.InputCacheWrite, out.InputCacheWrite)
}

func applyOverridePricing(out *OpenRouterPricing, ov *config.ModelPricingOverride) {
	if ov == nil {
		return
	}
	applyPricePtr(&out.Prompt, ov.Input)
	applyPricePtr(&out.Completion, ov.Output)
	applyPricePtr(&out.InputCacheRead, ov.CacheRead)
	applyPricePtr(&out.InputCacheWrite, ov.CacheWrite)
}

func applyPricePtr(dst *string, src *float64) {
	if src != nil {
		*dst = FormatPerTokenDecimal(*src)
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func firstPositive(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}
