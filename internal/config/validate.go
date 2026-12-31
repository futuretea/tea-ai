package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"

	"github.com/futuretea/tea-ai/internal/foundation"
)

var (
	providerIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	keySlotIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	envRefRe     = regexp.MustCompile(`^\$\{([A-Za-z_][A-Za-z0-9_]*)\}$`)
	vaultRefRe   = regexp.MustCompile(`^vault:([a-z0-9][a-z0-9._/-]{0,127})$`)
)

// ParseKeyRef strictly validates an api_key field using an allowlist syntax:
// ${ENV_VAR}, vault:<id>, or literal "none" (no leading/trailing whitespace).
// All plaintext literals are rejected.
func ParseKeyRef(raw string) (ParsedKeyRef, error) {
	if raw == "none" {
		return ParsedKeyRef{Kind: KeyRefNone}, nil
	}
	if m := envRefRe.FindStringSubmatch(raw); len(m) == 2 {
		return ParsedKeyRef{Kind: KeyRefEnv, Name: m[1]}, nil
	}
	if m := vaultRefRe.FindStringSubmatch(raw); len(m) == 2 {
		if strings.Contains(m[1], "..") {
			return ParsedKeyRef{}, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, "vault reference must not contain '..'")
		}
		return ParsedKeyRef{Kind: KeyRefVault, Name: m[1]}, nil
	}
	return ParsedKeyRef{}, foundation.NewError(
		foundation.ExitSecurity,
		foundation.CategorySecurity,
		"api_key must use ${ENV_VAR}, vault:<id>, or none (plaintext keys are forbidden in config.yaml)",
	).WithHint("Store the key via `tea-ai provider add` (vault) or reference an environment variable like `${OPENAI_API_KEY}`.")
}

// IsLoopbackEndpoint reports whether rawURL targets a loopback host.
func IsLoopbackEndpoint(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	return foundation.IsLoopbackHost(u.Hostname())
}

// IsLoopbackHost reports whether host is localhost or a loopback IP.
func IsLoopbackHost(host string) bool {
	return foundation.IsLoopbackHost(host)
}

// ParseTrustedProxyPrefix parses and canonicalizes a server.trusted_proxies
// entry (single IP or CIDR) into a masked netip.Prefix. Rejects empty entries,
// IPv6 zone qualifiers, wildcard /0 CIDRs, and broad IPv4-mapped IPv6 CIDRs (<= /96).
func ParseTrustedProxyPrefix(raw string) (netip.Prefix, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return netip.Prefix{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "server.trusted_proxies must not contain empty entries")
	}
	if strings.Contains(trimmed, "%") {
		return netip.Prefix{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("server.trusted_proxies entry %q must not include an IPv6 zone", raw))
	}
	if strings.Contains(trimmed, "/") {
		return parseTrustedCIDR(raw, trimmed)
	}
	addr, err := netip.ParseAddr(strings.Trim(trimmed, "[]"))
	if err != nil {
		return netip.Prefix{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("invalid server.trusted_proxies IP %q: %v", raw, err))
	}
	unmapped := addr.Unmap()
	return netip.PrefixFrom(unmapped, unmapped.BitLen()), nil
}

func parseTrustedCIDR(raw, trimmed string) (netip.Prefix, error) {
	prefix, err := netip.ParsePrefix(trimmed)
	if err != nil {
		return netip.Prefix{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("invalid server.trusted_proxies CIDR %q: %v", raw, err))
	}
	if prefix.Bits() == 0 {
		return netip.Prefix{}, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("server.trusted_proxies must not trust wildcard CIDR %q", raw))
	}
	if prefix.Addr().Is4In6() {
		if prefix.Bits() <= 96 {
			return netip.Prefix{}, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("server.trusted_proxies must not trust broad IPv4-mapped CIDR %q", raw))
		}
		return netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96).Masked(), nil
	}
	return prefix.Masked(), nil
}

func validateTrustedProxies(entries []string) error {
	for _, raw := range entries {
		if _, err := ParseTrustedProxyPrefix(raw); err != nil {
			return err
		}
	}
	return nil
}

// Validate checks schema version, server listen syntax, routing rules, providers, and groups.
func (c *Config) Validate() error {
	if c.Version != CurrentVersion {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("unsupported config version %d (expected %d)", c.Version, CurrentVersion))
	}
	if err := validateServerConfig(c.Server); err != nil {
		return err
	}
	if err := validateRoutingConfig(c.Routing); err != nil {
		return err
	}
	for id, p := range c.Providers {
		if err := ValidateProvider(id, p); err != nil {
			return err
		}
	}
	for id, g := range c.Groups {
		if err := validateRouteGroup(id, g, c.Providers); err != nil {
			return err
		}
	}
	return nil
}

// ValidateProvider validates a single provider configuration, expanding its
// declared preset defaults before validating endpoints and api_key: none rules.
func ValidateProvider(id string, p ProviderConfig) error {
	if !providerIDRe.MatchString(id) {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("invalid provider id %q", id))
	}
	hasNoneKey, err := validateProviderKeys(id, p)
	if err != nil {
		return err
	}
	if err := validateProviderLimits(id, p); err != nil {
		return err
	}
	if err := validateProxyURL(id, p.ProxyURL); err != nil {
		return err
	}
	if err := validateTLSFingerprint(id, p.TLSFingerprint); err != nil {
		return err
	}
	if err := validateAuthHeaderMode(id, p.AuthHeader); err != nil {
		return err
	}
	if err := validateProviderEndpoints(id, p.Effective(), hasNoneKey); err != nil {
		return err
	}
	if err := validateHeaders(id, p.Headers); err != nil {
		return err
	}
	if err := validatePayloadRules(id, p.Payload); err != nil {
		return err
	}
	return validateModelOverrides(id, p.Models)
}

func validateProviderKeys(id string, p ProviderConfig) (bool, error) {
	if p.APIKey == "" && len(p.Keys) == 0 {
		_, err := ParseKeyRef("")
		return false, err
	}
	hasNone := false
	seen := map[string]struct{}{}
	if p.APIKey != "" {
		ref, err := ParseKeyRef(p.APIKey)
		if err != nil {
			return false, err
		}
		if ref.Kind == KeyRefNone {
			hasNone = true
		}
		seen["default"] = struct{}{}
	}
	for _, k := range p.Keys {
		isNone, err := validateKeySlot(id, k, seen)
		if err != nil {
			return false, err
		}
		if isNone {
			hasNone = true
		}
	}
	return hasNone, nil
}

func validateKeySlot(providerID string, k KeyAccountConfig, seen map[string]struct{}) (bool, error) {
	if !keySlotIDRe.MatchString(k.ID) {
		return false, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q has invalid key id %q", providerID, k.ID))
	}
	if _, dup := seen[k.ID]; dup {
		return false, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q has duplicate key id %q", providerID, k.ID))
	}
	seen[k.ID] = struct{}{}
	ref, err := ParseKeyRef(k.APIKey)
	if err != nil {
		return false, err
	}
	if err := validateKeyLimits(providerID, k); err != nil {
		return false, err
	}
	if k.ProxyURL != nil {
		if err := validateProxyURL(providerID+"/"+k.ID, *k.ProxyURL); err != nil {
			return false, err
		}
	}
	if k.TLSFingerprint != nil {
		if err := validateTLSFingerprint(providerID+"/"+k.ID, *k.TLSFingerprint); err != nil {
			return false, err
		}
	}
	return ref.Kind == KeyRefNone, nil
}

func validateTLSFingerprint(scope, raw string) error {
	if _, err := foundation.ParseTLSFingerprint(raw); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("%q %s", scope, err.Error()))
	}
	return nil
}

func hasNegativeInt(vals ...int) bool {
	for _, v := range vals {
		if v < 0 {
			return true
		}
	}
	return false
}

func hasNegativeIntPtr(ptrs ...*int) bool {
	for _, p := range ptrs {
		if p != nil && *p < 0 {
			return true
		}
	}
	return false
}

func validateProviderLimits(id string, p ProviderConfig) error {
	if hasNegativeInt(p.MaxConcurrency, p.MaxRPM, p.AccountsAtOnce, p.MinIntervalMs, p.Max5hRequests, p.MaxRPD) || p.MaxDayTokens < 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q rate and quota limits must be non-negative", id))
	}
	return nil
}

func validateKeyLimits(providerID string, k KeyAccountConfig) error {
	if k.Weight < 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q key %q weight must be non-negative", providerID, k.ID))
	}
	if hasNegativeIntPtr(k.MaxConcurrency, k.MaxRPM, k.MinIntervalMs, k.Max5hRequests, k.MaxRPD) || (k.MaxDayTokens != nil && *k.MaxDayTokens < 0) {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q key %q rate and quota limits must be non-negative", providerID, k.ID))
	}
	return nil
}

func validateAuthHeaderMode(id, mode string) error {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "auto", "bearer", "x-api-key", "x-goog-api-key":
		return nil
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q has unsupported auth_header %q", id, mode))
	}
}

func validateProviderEndpoints(id string, p ProviderConfig, hasNoneKey bool) error {
	ep := p.Endpoints
	entries := []struct {
		field    string
		raw      string
		suffixes []string
	}{
		{field: "chat", raw: ep.Chat, suffixes: []string{"/chat/completions"}},
		{field: "responses", raw: ep.Responses, suffixes: []string{"/responses"}},
		{field: "anthropic", raw: ep.Anthropic, suffixes: []string{"/messages", "/messages/count_tokens"}},
		{field: "gemini", raw: ep.Gemini},
	}
	for _, entry := range entries {
		trimmed := strings.TrimSpace(entry.raw)
		if trimmed == "" {
			continue
		}
		u, err := validateEndpointURL(id, trimmed)
		if err != nil {
			return err
		}
		if err := validateEndpointBasePath(id, entry.field, u, entry.suffixes); err != nil {
			return err
		}
		if hasNoneKey && !IsLoopbackEndpoint(trimmed) && !p.AllowUnauthenticatedRemote {
			return foundation.NewError(
				foundation.ExitSecurity,
				foundation.CategorySecurity,
				fmt.Sprintf("provider %q uses api_key: none with non-loopback endpoint %q without allow_unauthenticated_remote: true", id, trimmed),
			)
		}
	}
	return nil
}

func validateEndpointBasePath(id, field string, u *url.URL, forbiddenSuffixes []string) error {
	cleanPath := strings.TrimRight(strings.ToLower(u.Path), "/")
	for _, suffix := range forbiddenSuffixes {
		if strings.HasSuffix(cleanPath, suffix) {
			return foundation.NewError(
				foundation.ExitUsage,
				foundation.CategoryConfig,
				fmt.Sprintf("provider %q endpoints.%s must be a base URL without trailing %q", id, field, suffix),
			).WithHint(fmt.Sprintf("Pass the base URL (e.g. ending in /v1); tea-ai appends %s automatically.", suffix))
		}
	}
	return nil
}

func validateEndpointURL(id, raw string) (*url.URL, error) {
	if strings.Contains(raw, "@") {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("provider %q endpoint URL must not embed credentials", id))
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q has invalid endpoint URL", id))
	}
	if u.User != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("provider %q endpoint URL must not embed credentials", id))
	}
	for qk := range u.Query() {
		if strings.EqualFold(qk, "key") {
			return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("provider %q endpoint URL must not embed query credential ?key=", id))
		}
	}
	return u, nil
}

var forbiddenConfigHeaders = map[string]struct{}{
	"authorization":       {},
	"x-api-key":           {},
	"x-goog-api-key":      {},
	"proxy-authorization": {},
	"host":                {},
	"content-length":      {},
	"transfer-encoding":   {},
	"connection":          {},
	"accept-encoding":     {},
	"content-encoding":    {},
}

func validateHeaders(id string, headers map[string]string) error {
	for k, v := range headers {
		trimmed := strings.TrimSpace(k)
		if trimmed == "" || hasControlChars(k) || hasControlChars(v) {
			return foundation.NewError(foundation.ExitSecurity, foundation.CategoryConfig, fmt.Sprintf("provider %q contains invalid header key or control characters", id))
		}
		if _, banned := forbiddenConfigHeaders[strings.ToLower(trimmed)]; banned {
			return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("provider %q header %q is forbidden in config.yaml (use api_key reference instead)", id, k))
		}
	}
	return nil
}

func validateModelOverrides(id string, models map[string]ModelOverride) error {
	for modelID, ov := range models {
		if strings.TrimSpace(modelID) == "" || hasControlChars(modelID) {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q has invalid model override id %q", id, modelID))
		}
		if ov.ContextLength < 0 || ov.MaxOutputTokens < 0 {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q model %q has negative token limits", id, modelID))
		}
		if ov.Pricing != nil && hasNegativePricing(ov.Pricing) {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q model %q has negative pricing", id, modelID))
		}
	}
	return nil
}

func hasNegativePricing(p *ModelPricingOverride) bool {
	for _, ptr := range []*float64{p.Input, p.Output, p.CacheRead, p.CacheWrite} {
		if ptr != nil && *ptr < 0 {
			return true
		}
	}
	return false
}

func hasControlChars(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
