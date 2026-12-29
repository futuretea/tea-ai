package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
)

func runProviderKey(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider key <add|list|remove> <provider> ...")
	}
	switch args[0] {
	case "add":
		return runProviderKeyAdd(ctx, args[1:], jsonMode, ioCfg)
	case "list":
		return runProviderKeyList(args[1:], jsonMode, ioCfg)
	case "remove", "rm":
		return runProviderKeyRemove(ctx, args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown provider key subcommand %q", args[0]))
	}
}

type providerKeyAddOpts struct {
	providerID     string
	keyID          string
	apiKeyStdin    bool
	apiKeyEnv      string
	noAuth         bool
	weight         int
	prioritySet    bool
	priority       int
	proxySet       bool
	proxyURL       string
	disableSet     bool
	disableCooling bool
}

func parseProviderKeyAddArgs(args []string) (providerKeyAddOpts, error) {
	if len(args) < 2 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[1], "-") {
		return providerKeyAddOpts{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider key add <provider> <key_id> [--api-key-stdin|--api-key-env VAR|--no-auth] [--weight N] [--priority N] [--proxy-url URL]")
	}
	opts := providerKeyAddOpts{
		providerID: strings.ToLower(strings.TrimSpace(args[0])),
		keyID:      strings.ToLower(strings.TrimSpace(args[1])),
	}
	fs := flag.NewFlagSet("provider key add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opts.apiKeyStdin, "api-key-stdin", false, "read API key from stdin and store encrypted in vault")
	fs.StringVar(&opts.apiKeyEnv, "api-key-env", "", "reference an environment variable name (stores ${VAR})")
	fs.BoolVar(&opts.noAuth, "no-auth", false, "configure api_key: none")
	fs.IntVar(&opts.weight, "weight", 0, "smooth WRR weight (default 1)")
	fs.IntVar(&opts.priority, "priority", 0, "override provider priority tier")
	fs.StringVar(&opts.proxyURL, "proxy-url", "", "override provider proxy_url (or 'direct')")
	fs.BoolVar(&opts.disableCooling, "disable-cooling", false, "override provider disable_cooling")
	if err := fs.Parse(args[2:]); err != nil {
		return providerKeyAddOpts{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "priority":
			opts.prioritySet = true
		case "proxy-url":
			opts.proxySet = true
		case "disable-cooling":
			opts.disableSet = true
		}
	})
	return opts, nil
}

func runProviderKeyAdd(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	opts, err := parseProviderKeyAddArgs(args)
	if err != nil {
		return err
	}
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		return err
	}
	prov, exists := cfg.Providers[opts.providerID]
	if !exists {
		return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("provider %q not found", opts.providerID))
	}

	planned := plannedSlotKeyRef(opts)
	slot := buildKeySlotConfig(opts, planned)
	prov.Keys = upsertKeySlot(prov.Keys, slot)
	cfg.Providers[opts.providerID] = prov
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := catalog.ValidateEffectiveProvider(opts.providerID, prov); err != nil {
		return err
	}
	if _, err := storeSlotSecret(ctx, home, opts, ioCfg); err != nil {
		return err
	}
	if err := config.SaveFile(cfgPath, cfg); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{
			"provider": opts.providerID,
			"key_id":   opts.keyID,
			"api_key":  slot.APIKey,
		})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Added key %s/%s (%s)\n", opts.providerID, opts.keyID, slot.APIKey)
	return err
}

func plannedSlotKeyRef(opts providerKeyAddOpts) string {
	if opts.noAuth {
		return "none"
	}
	if envName := strings.TrimSpace(opts.apiKeyEnv); envName != "" {
		return fmt.Sprintf("${%s}", envName)
	}
	return fmt.Sprintf("vault:%s/%s", opts.providerID, opts.keyID)
}

func buildKeySlotConfig(opts providerKeyAddOpts, keyRef string) config.KeyAccountConfig {
	slot := config.KeyAccountConfig{
		ID:     opts.keyID,
		APIKey: keyRef,
		Weight: opts.weight,
	}
	if opts.prioritySet {
		p := opts.priority
		slot.Priority = &p
	}
	if opts.proxySet {
		u := opts.proxyURL
		slot.ProxyURL = &u
	}
	if opts.disableSet {
		d := opts.disableCooling
		slot.DisableCooling = &d
	}
	return slot
}

func upsertKeySlot(slots []config.KeyAccountConfig, slot config.KeyAccountConfig) []config.KeyAccountConfig {
	for i := range slots {
		if slots[i].ID == slot.ID {
			slots[i] = slot
			return slots
		}
	}
	return append(slots, slot)
}

func storeSlotSecret(ctx context.Context, home string, opts providerKeyAddOpts, ioCfg IO) (string, error) {
	if opts.noAuth {
		return "none", nil
	}
	if envName := strings.TrimSpace(opts.apiKeyEnv); envName != "" {
		return fmt.Sprintf("${%s}", envName), nil
	}
	secret, err := readSecretKey(opts.apiKeyStdin, ioCfg)
	if err != nil {
		return "", err
	}
	ioCfg.Redactor.Add(secret)
	v, err := openVaultForCLI(ctx, home, "", ioCfg)
	if err != nil {
		return "", err
	}
	secretID := opts.providerID + "/" + opts.keyID
	if err := v.Set(ctx, secretID, secret); err != nil {
		return "", err
	}
	return "vault:" + secretID, nil
}

func runProviderKeyList(args []string, jsonMode bool, ioCfg IO) error {
	if len(args) != 1 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider key list <provider>")
	}
	provID := strings.ToLower(strings.TrimSpace(args[0]))
	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		return err
	}
	prov, exists := cfg.Providers[provID]
	if !exists {
		return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("provider %q not found", provID))
	}
	keys := prov.EffectiveKeys()
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"provider": provID, "keys": keys})
	}
	for _, k := range keys {
		_, err = fmt.Fprintf(ioCfg.Stdout, "%-16s ref=%-26s weight=%d priority=%d proxy=%s\n", k.ID, k.APIKey, k.Weight, k.Priority, k.ProxyURL)
		if err != nil {
			return err
		}
	}
	return nil
}

func runProviderKeyRemove(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) != 2 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider key remove <provider> <key_id>")
	}
	provID := strings.ToLower(strings.TrimSpace(args[0]))
	keyID := strings.ToLower(strings.TrimSpace(args[1]))
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		return err
	}
	prov, exists := cfg.Providers[provID]
	if !exists {
		return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("provider %q not found", provID))
	}
	kept, removedRef, found := removeKeySlot(prov.Keys, keyID)
	if !found {
		return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("key %q not found on provider %q", keyID, provID))
	}
	prov.Keys = kept
	cfg.Providers[provID] = prov
	if err := config.SaveFile(cfgPath, cfg); err != nil {
		return err
	}
	if err := cleanupUnusedVaultSecret(ctx, home, cfg, removedRef, ioCfg); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"provider": provID, "removed_key": keyID})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Removed key %s/%s\n", provID, keyID)
	return err
}

func removeKeySlot(slots []config.KeyAccountConfig, keyID string) ([]config.KeyAccountConfig, string, bool) {
	kept := make([]config.KeyAccountConfig, 0, len(slots))
	var removedRef string
	found := false
	for _, k := range slots {
		if k.ID == keyID {
			removedRef = k.APIKey
			found = true
			continue
		}
		kept = append(kept, k)
	}
	return kept, removedRef, found
}
