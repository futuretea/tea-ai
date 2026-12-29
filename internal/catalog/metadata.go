package catalog

import (
	_ "embed"
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/futuretea/tea-ai/internal/config"
)

//go:embed data/models_snapshot.json
var embeddedSnapshotJSON []byte

type PricePerMillion struct {
	Input      float64 `json:"input,omitempty"`
	Output     float64 `json:"output,omitempty"`
	CacheRead  float64 `json:"cache_read,omitempty"`
	CacheWrite float64 `json:"cache_write,omitempty"`
}

type ModelMetadata struct {
	DisplayName     string           `json:"display_name,omitempty"`
	ContextLength   int              `json:"context_length,omitempty"`
	MaxOutputTokens int              `json:"max_output_tokens,omitempty"`
	Reasoning       bool             `json:"reasoning,omitempty"`
	ReasoningLevels []string         `json:"reasoning_levels,omitempty"`
	InputModalities []string         `json:"input_modalities,omitempty"`
	Pricing         *PricePerMillion `json:"pricing,omitempty"`
}

var (
	snapshotOnce  sync.Once
	snapshotIndex map[string]ModelMetadata
	digitDashRe   = regexp.MustCompile(`(\d)-(\d)`)
)

func loadEmbeddedSnapshot() map[string]ModelMetadata {
	snapshotOnce.Do(func() {
		raw := map[string]ModelMetadata{}
		_ = json.Unmarshal(embeddedSnapshotJSON, &raw)
		snapshotIndex = make(map[string]ModelMetadata, len(raw)*2)
		for k, v := range raw {
			snapshotIndex[strings.ToLower(k)] = v
			norm := normalizeModelAlias(k)
			if _, exists := snapshotIndex[norm]; !exists {
				snapshotIndex[norm] = v
			}
		}
	})
	return snapshotIndex
}

func normalizeModelAlias(id string) string {
	lower := strings.ToLower(strings.TrimSpace(id))
	if idx := strings.LastIndex(lower, "/"); idx >= 0 {
		lower = lower[idx+1:]
	}
	return digitDashRe.ReplaceAllString(lower, "$1.$2")
}

// LookupMetadata resolves embedded model metadata by exact or normalized ID.
func LookupMetadata(modelID string) (ModelMetadata, bool) {
	idx := loadEmbeddedSnapshot()
	lower := strings.ToLower(strings.TrimSpace(modelID))
	if m, ok := idx[lower]; ok {
		return m, true
	}
	if slash := strings.LastIndex(lower, "/"); slash >= 0 {
		if m, ok := idx[lower[slash+1:]]; ok {
			return m, true
		}
	}
	if m, ok := idx[normalizeModelAlias(lower)]; ok {
		return m, true
	}
	return ModelMetadata{}, false
}

// ResolvePricing merges embedded model pricing metadata with provider-level
// model overrides. known is true when either metadata or an explicit override
// supplies pricing (distinguishing an explicit $0 free model from unknown pricing).
func ResolvePricing(modelID string, overrides map[string]config.ModelOverride) (PricePerMillion, bool) {
	var out PricePerMillion
	known := false
	if meta, ok := LookupMetadata(modelID); ok && meta.Pricing != nil {
		out = *meta.Pricing
		known = true
	}
	if ov, ok := config.LookupModelOverride(overrides, modelID); ok && ov.Pricing != nil {
		if applyPricingOverride(&out, ov.Pricing) {
			known = true
		}
	}
	return out, known
}

func applyPricingOverride(dst *PricePerMillion, ov *config.ModelPricingOverride) bool {
	applied := false
	if ov.Input != nil {
		dst.Input = *ov.Input
		applied = true
	}
	if ov.Output != nil {
		dst.Output = *ov.Output
		applied = true
	}
	if ov.CacheRead != nil {
		dst.CacheRead = *ov.CacheRead
		applied = true
	}
	if ov.CacheWrite != nil {
		dst.CacheWrite = *ov.CacheWrite
		applied = true
	}
	return applied
}

// FormatPerTokenDecimal converts USD-per-1M-tokens into an exact plain decimal
// USD-per-token string (OpenRouter format) without scientific notation.
func FormatPerTokenDecimal(usdPerMillion float64) string {
	if math.IsNaN(usdPerMillion) || math.IsInf(usdPerMillion, 0) || usdPerMillion <= 0 {
		return ""
	}
	// Format fixed decimal then shift decimal point 6 places left.
	raw := strconv.FormatFloat(usdPerMillion, 'f', 6, 64)
	whole, frac, _ := strings.Cut(raw, ".")
	digits := strings.TrimLeft(whole, "0")
	if digits == "" {
		digits = "0"
	}
	all := digits + frac
	// Original decimal point is len(digits) from left; shift 6 places left.
	decPos := len(digits) - 6
	var out string
	if decPos <= 0 {
		out = "0." + strings.Repeat("0", -decPos) + all
	} else {
		out = all[:decPos] + "." + all[decPos:]
	}
	out = strings.TrimRight(out, "0")
	out = strings.TrimRight(out, ".")
	if out == "" || out == "0" {
		return ""
	}
	return out
}
