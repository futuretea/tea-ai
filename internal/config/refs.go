package config

import "sort"

// VaultSecretIDs returns the deduplicated, sorted vault:<id> secret IDs
// referenced by c. When enabledOnly is true, only server.management_secret and
// enabled providers' enabled key slots are scanned; when false, all declared
// providers and key slots are included (e.g. for delete-time GC).
func (c *Config) VaultSecretIDs(enabledOnly bool) []string {
	if c == nil {
		return nil
	}
	seen := make(map[string]struct{})
	addIfVault := func(raw string) {
		if ref, err := ParseKeyRef(raw); err == nil && ref.Kind == KeyRefVault {
			seen[ref.Name] = struct{}{}
		}
	}
	addIfVault(c.Server.ManagementSecret)
	for _, p := range c.Providers {
		scanProviderKeyRefs(p, enabledOnly, addIfVault)
	}
	return sortedKeySet(seen)
}

// EnvRefNames returns the deduplicated, sorted environment variable names
// referenced via ${VAR} in server.management_secret and all provider keys.
func (c *Config) EnvRefNames() []string {
	if c == nil {
		return nil
	}
	seen := make(map[string]struct{})
	addIfEnv := func(raw string) {
		if ref, err := ParseKeyRef(raw); err == nil && ref.Kind == KeyRefEnv {
			seen[ref.Name] = struct{}{}
		}
	}
	addIfEnv(c.Server.ManagementSecret)
	for _, p := range c.Providers {
		scanProviderKeyRefs(p, false, addIfEnv)
	}
	return sortedKeySet(seen)
}

func scanProviderKeyRefs(p ProviderConfig, enabledOnly bool, visit func(string)) {
	if enabledOnly {
		if !p.IsEnabled() {
			return
		}
		for _, k := range p.EffectiveKeys() {
			visit(k.APIKey)
		}
		return
	}
	visit(p.APIKey)
	for _, k := range p.Keys {
		visit(k.APIKey)
	}
}

func sortedKeySet(m map[string]struct{}) []string {
	if len(m) == 0 {
		return nil
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
