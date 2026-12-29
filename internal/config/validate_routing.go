package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/futuretea/tea-ai/internal/foundation"
)

func validateRoutingConfig(rc RoutingConfig) error {
	if rc.CooldownBaseSeconds < 0 || rc.TransientCooldownSeconds < 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "routing cooldown seconds must be non-negative")
	}
	for i, rule := range rc.RequestScopedErrors {
		if err := validateErrorActionRule(i, rule); err != nil {
			return err
		}
	}
	return nil
}

func validateErrorActionRule(idx int, rule ErrorActionRule) error {
	switch strings.ToLower(strings.TrimSpace(rule.Action)) {
	case "stop", "stop_and_cooldown", "continue", "continue_and_cooldown":
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("routing.request_scoped_errors[%d] has unsupported action %q", idx, rule.Action))
	}
	if rule.Status == 0 && strings.TrimSpace(rule.BodyContains) == "" && strings.TrimSpace(rule.BodyRegex) == "" {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("routing.request_scoped_errors[%d] must match status, body_contains, or body_regex", idx))
	}
	if rx := strings.TrimSpace(rule.BodyRegex); rx != "" {
		if _, err := regexp.Compile(rx); err != nil {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("routing.request_scoped_errors[%d] invalid body_regex: %v", idx, err))
		}
	}
	return nil
}

func validateProxyURL(scope, raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "direct") || strings.EqualFold(trimmed, "none") {
		return nil
	}
	if strings.Contains(trimmed, "@") {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("%q proxy_url must not embed credentials", scope))
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("%q has invalid proxy_url", scope))
	}
	if u.User != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("%q proxy_url must not embed credentials", scope))
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("%q proxy_url has unsupported scheme %q", scope, u.Scheme))
	}
	return nil
}

func validateRouteGroup(id string, g RouteGroupConfig, providers map[string]ProviderConfig) error {
	if !providerIDRe.MatchString(id) {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("invalid group id %q", id))
	}
	if err := validateGroupStrategy(id, g.Strategy); err != nil {
		return err
	}
	if err := validateGroupAffinity(id, g.Affinity); err != nil {
		return err
	}
	if g.BootstrapTimeoutSeconds < -1 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q bootstrap_timeout_seconds must be >= -1 (-1 disables bootstrap timeout)", id))
	}
	if len(g.Members) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q must declare at least one member", id))
	}
	for _, member := range g.Members {
		if err := validateGroupMember(id, member, providers); err != nil {
			return err
		}
	}
	return nil
}

func validateGroupStrategy(id, raw string) error {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "order", "rotate", "weight", "usage", "cheapest", "fastest", "drain":
		return nil
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q has unsupported strategy %q", id, raw))
	}
}

func validateGroupAffinity(id string, a AffinityConfig) error {
	switch strings.ToLower(strings.TrimSpace(a.Mode)) {
	case "", "auto", "session", "turn", "off":
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q has unsupported affinity.mode %q", id, a.Mode))
	}
	switch strings.ToLower(strings.TrimSpace(a.RebindOn)) {
	case "", "quota", "any", "never":
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q has unsupported affinity.rebind_on %q", id, a.RebindOn))
	}
	if a.TTLSeconds < 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q affinity.ttl_seconds must be non-negative", id))
	}
	return nil
}

func validateGroupMember(groupID, member string, providers map[string]ProviderConfig) error {
	base, keyID, hasKey := strings.Cut(strings.TrimSpace(member), "#")
	provID, modelID, ok := strings.Cut(base, "/")
	if !ok || provID == "" || modelID == "" {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q member %q must use <provider>/<model>[#<key_id>] format", groupID, member))
	}
	if provID == "group" {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q cannot nest another group %q in Slice 2", groupID, member))
	}
	prov, exists := providers[provID]
	if !exists {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q member %q references unknown provider %q", groupID, member, provID))
	}
	if hasKey {
		if !keySlotIDRe.MatchString(keyID) {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q member %q has invalid key selector %q", groupID, member, keyID))
		}
		if !providerHasKeyID(prov, keyID) {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("group %q member %q references unknown key %q on provider %q", groupID, member, keyID, provID))
		}
	}
	return nil
}

func providerHasKeyID(p ProviderConfig, keyID string) bool {
	if keyID == "default" && strings.TrimSpace(p.APIKey) != "" {
		return true
	}
	for _, k := range p.Keys {
		if k.ID == keyID {
			return true
		}
	}
	return false
}

func validatePayloadRules(providerID string, rules PayloadRulesConfig) error {
	if err := validatePayloadSectionMap(providerID, "payload.default", rules.Default); err != nil {
		return err
	}
	if err := validatePayloadSectionMap(providerID, "payload.override", rules.Override); err != nil {
		return err
	}
	for _, path := range rules.Filter {
		if err := validatePayloadDotPath(providerID, "payload.filter", path); err != nil {
			return err
		}
	}
	return nil
}

func validatePayloadSectionMap(providerID, section string, m map[string]any) error {
	for path, val := range m {
		if err := validatePayloadDotPath(providerID, section, path); err != nil {
			return err
		}
		if _, err := json.Marshal(val); err != nil {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q %s.%s value is not JSON-serializable: %v", providerID, section, path, err))
		}
	}
	return nil
}

func validatePayloadDotPath(providerID, section, path string) error {
	if path == "" || hasControlChars(path) || strings.TrimSpace(path) != path {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q has invalid %s path %q", providerID, section, path))
	}
	for _, seg := range strings.Split(path, ".") {
		if strings.TrimSpace(seg) == "" || strings.TrimSpace(seg) != seg {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("provider %q has invalid %s path %q", providerID, section, path))
		}
	}
	return nil
}
