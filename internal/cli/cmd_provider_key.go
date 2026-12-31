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

const providerKeyHelpUsage = `tea-ai provider key <add|list|remove> <provider> [flags]

Subcommands:
  add <provider> <key_id>     Add or update a key slot in a provider pool
  list <provider>             List effective key slots for a provider
  remove <provider> <key_id>  Remove a key slot and clean up unused vault secret`

func runProviderKey(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider key <add|list|remove> <provider> ...").
			WithHint("Run `tea-ai provider key --help` for subcommand details.")
	}
	if isHelpArg(args[0]) {
		return printSubcommandHelp(ioCfg.Stdout, providerKeyHelpUsage, nil, "  printf '%s\\n' \"$BACKUP_KEY\" | tea-ai provider key add deepseek backup --api-key-stdin --weight 2\n  tea-ai provider key list deepseek")
	}
	switch args[0] {
	case "add":
		return runProviderKeyAdd(ctx, args[1:], jsonMode, ioCfg)
	case "list":
		return runProviderKeyList(args[1:], jsonMode, ioCfg)
	case "remove", "rm":
		return runProviderKeyRemove(ctx, args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown provider key subcommand %q", args[0])).
			WithHint("Run `tea-ai provider key --help` to see available subcommands.")
	}
}

type providerKeyAddOpts struct {
	providerID     string
	keyID          string
	apiKeyStdin    bool
	apiKeyEnv      string
	apiKeyEnvSet   bool
	noAuth         bool
	weight         int
	prioritySet    bool
	priority       int
	proxySet       bool
	proxyURL       string
	disableSet     bool
	disableCooling bool
	maxConcSet     bool
	maxConcurrency int
	maxRPMSet      bool
	maxRPM         int
	minIntervalSet bool
	minIntervalMs  int
	max5hSet       bool
	max5hRequests  int
	maxRPDSet      bool
	maxRPD         int
	maxDayTokSet   bool
	maxDayTokens   int64
	tlsFPSet       bool
	tlsFingerprint string
}

func newProviderKeyAddFlagSet(opts *providerKeyAddOpts) *flag.FlagSet {
	fs := flag.NewFlagSet("provider key add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.BoolVar(&opts.apiKeyStdin, "api-key-stdin", false, "read API key from stdin and store encrypted in vault")
	fs.StringVar(&opts.apiKeyEnv, "api-key-env", "", "environment variable name without '$' (stores ${ENV_NAME})")
	fs.BoolVar(&opts.noAuth, "no-auth", false, "configure api_key: none")
	fs.IntVar(&opts.weight, "weight", 0, "smooth WRR weight (default 1; used by strategy=weight)")
	fs.IntVar(&opts.priority, "priority", 0, "override provider priority tier")
	fs.StringVar(&opts.proxyURL, "proxy-url", "", "override provider proxy_url (or 'direct')")
	fs.StringVar(&opts.tlsFingerprint, "tls-fingerprint", "", "override provider tls_fingerprint (chrome|firefox|safari|ios|edge|random|none)")
	fs.BoolVar(&opts.disableCooling, "disable-cooling", false, "override provider disable_cooling")
	fs.IntVar(&opts.maxConcurrency, "max-concurrency", 0, "override provider max_concurrency (0 disables)")
	fs.IntVar(&opts.maxRPM, "max-rpm", 0, "override provider max_rpm (0 disables)")
	fs.IntVar(&opts.minIntervalMs, "min-interval-ms", 0, "override provider min_interval_ms (0 disables)")
	fs.IntVar(&opts.max5hRequests, "max-5h-requests", 0, "override provider max_5h_requests (0 disables)")
	fs.IntVar(&opts.maxRPD, "max-rpd", 0, "override provider max_rpd (0 disables)")
	fs.Int64Var(&opts.maxDayTokens, "max-day-tokens", 0, "override provider max_day_tokens (0 disables)")
	return fs
}

func parseProviderKeyAddArgs(args []string, out io.Writer) (providerKeyAddOpts, bool, error) {
	const usage = "tea-ai provider key add <provider> <key_id> [--api-key-stdin|--api-key-env <ENV_NAME>|--no-auth] [flags]"
	const examples = "  printf '%s\\n' \"$BACKUP_KEY\" | tea-ai provider key add deepseek backup --api-key-stdin --weight 2\n  tea-ai provider key add deepseek backup --api-key-env DEEPSEEK_BACKUP_KEY"
	var opts providerKeyAddOpts
	fs := newProviderKeyAddFlagSet(&opts)
	if hasLeadingHelpFlag(args, 2) {
		return opts, true, printSubcommandHelp(out, usage, fs, examples)
	}
	if len(args) < 2 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[1], "-") {
		return opts, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: "+usage)
	}
	opts.providerID = strings.ToLower(strings.TrimSpace(args[0]))
	opts.keyID = strings.ToLower(strings.TrimSpace(args[1]))
	if shown, err := parseFlagSet(fs, args[2:], usage, examples, out); err != nil || shown {
		return opts, shown, err
	}
	if fs.NArg() > 0 {
		return opts, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected trailing arguments: %s", strings.Join(fs.Args(), " ")))
	}
	fs.Visit(func(f *flag.Flag) { markVisitedProviderKeyFlag(&opts, f.Name) })
	envName, err := validateKeySourceFlags(opts.apiKeyStdin, opts.apiKeyEnvSet, opts.apiKeyEnv, opts.noAuth)
	if err != nil {
		return opts, false, err
	}
	opts.apiKeyEnv = envName
	return opts, false, nil
}

func markVisitedProviderKeyFlag(opts *providerKeyAddOpts, name string) {
	visited := map[string]*bool{
		"api-key-env":     &opts.apiKeyEnvSet,
		"priority":        &opts.prioritySet,
		"proxy-url":       &opts.proxySet,
		"tls-fingerprint": &opts.tlsFPSet,
		"disable-cooling": &opts.disableSet,
		"max-concurrency": &opts.maxConcSet,
		"max-rpm":         &opts.maxRPMSet,
		"min-interval-ms": &opts.minIntervalSet,
		"max-5h-requests": &opts.max5hSet,
		"max-rpd":         &opts.maxRPDSet,
		"max-day-tokens":  &opts.maxDayTokSet,
	}
	if ptr := visited[name]; ptr != nil {
		*ptr = true
	}
}

func runProviderKeyAdd(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	opts, shown, err := parseProviderKeyAddArgs(args, ioCfg.Stdout)
	if err != nil || shown {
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

	keySrc := keyRefSource{
		noAuth:      opts.noAuth,
		apiKeyEnv:   opts.apiKeyEnv,
		apiKeyStdin: opts.apiKeyStdin,
		secretID:    opts.providerID + "/" + opts.keyID,
	}
	slot := buildKeySlotConfig(opts, planKeyRef(keySrc))
	prov.Keys = upsertKeySlot(append([]config.KeyAccountConfig(nil), prov.Keys...), slot)
	if err := config.ValidateProvider(opts.providerID, prov); err != nil {
		return err
	}
	if _, err := storeKeyRefSecret(ctx, home, keySrc, ioCfg); err != nil {
		return err
	}
	if _, err := config.UpdateFile(cfgPath, func(cur *config.Config) error {
		curProv, ok := cur.Providers[opts.providerID]
		if !ok {
			return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("provider %q not found", opts.providerID))
		}
		curProv.Keys = upsertKeySlot(curProv.Keys, slot)
		cur.Providers[opts.providerID] = curProv
		return nil
	}); err != nil {
		return err
	}
	return emitProviderKeyAddResult(ioCfg, jsonMode, opts, slot.APIKey)
}

func emitProviderKeyAddResult(ioCfg IO, jsonMode bool, opts providerKeyAddOpts, keyRef string) error {
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"provider": opts.providerID, "key_id": opts.keyID, "api_key": keyRef})
	}
	_, err := fmt.Fprintf(ioCfg.Stdout, "Added key %s/%s (%s)\n", opts.providerID, opts.keyID, keyRef)
	if err == nil && opts.apiKeyEnv != "" && strings.TrimSpace(ioCfg.Getenv(opts.apiKeyEnv)) == "" {
		_, err = fmt.Fprintf(ioCfg.Stdout, "  note: environment variable %s is not set in this shell; export it before starting or restarting the daemon\n", opts.apiKeyEnv)
	}
	return err
}

func buildKeySlotConfig(opts providerKeyAddOpts, keyRef string) config.KeyAccountConfig {
	slot := config.KeyAccountConfig{
		ID:             opts.keyID,
		APIKey:         keyRef,
		Weight:         opts.weight,
		Priority:       optIntPtr(opts.prioritySet, opts.priority),
		ProxyURL:       optStringPtr(opts.proxySet, opts.proxyURL),
		TLSFingerprint: optStringPtr(opts.tlsFPSet, strings.TrimSpace(opts.tlsFingerprint)),
		DisableCooling: optBoolPtr(opts.disableSet, opts.disableCooling),
		MaxConcurrency: optIntPtr(opts.maxConcSet, opts.maxConcurrency),
		MaxRPM:         optIntPtr(opts.maxRPMSet, opts.maxRPM),
		MinIntervalMs:  optIntPtr(opts.minIntervalSet, opts.minIntervalMs),
		Max5hRequests:  optIntPtr(opts.max5hSet, opts.max5hRequests),
		MaxRPD:         optIntPtr(opts.maxRPDSet, opts.maxRPD),
		MaxDayTokens:   optInt64Ptr(opts.maxDayTokSet, opts.maxDayTokens),
	}
	return slot
}

func optIntPtr(set bool, v int) *int          { if !set { return nil }; return &v }
func optInt64Ptr(set bool, v int64) *int64    { if !set { return nil }; return &v }
func optBoolPtr(set bool, v bool) *bool       { if !set { return nil }; return &v }
func optStringPtr(set bool, v string) *string { if !set { return nil }; return &v }

func upsertKeySlot(slots []config.KeyAccountConfig, slot config.KeyAccountConfig) []config.KeyAccountConfig {
	for i := range slots {
		if slots[i].ID == slot.ID {
			slots[i] = slot
			return slots
		}
	}
	return append(slots, slot)
}

func runProviderKeyList(args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai provider key list <provider> [--json]", nil, "  tea-ai provider key list deepseek")
	}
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
	keys := prov.Effective().EffectiveKeys()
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
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai provider key remove <provider> <key_id> [--json]", nil, "  tea-ai provider key remove deepseek backup")
	}
	if len(args) != 2 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider key remove <provider> <key_id>")
	}
	provID := strings.ToLower(strings.TrimSpace(args[0]))
	keyID := strings.ToLower(strings.TrimSpace(args[1]))
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if err := requireConfigExists(cfgPath); err != nil {
		return err
	}
	var removedRef string
	cfg, err := config.UpdateFile(cfgPath, func(cur *config.Config) error {
		prov, exists := cur.Providers[provID]
		if !exists {
			return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("provider %q not found", provID))
		}
		kept, ref, found := removeKeySlot(prov.Keys, keyID)
		if !found {
			return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("key %q not found on provider %q", keyID, provID))
		}
		removedRef = ref
		prov.Keys = kept
		cur.Providers[provID] = prov
		return nil
	})
	if err != nil {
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

func runProviderPresets(args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai provider presets [--json]", nil, "  tea-ai provider presets\n  tea-ai provider presets --json")
	}
	if len(args) > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(args, " ")))
	}
	presets := config.ListPresets()
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"presets": presets})
	}
	for _, p := range presets {
		native := strings.Join(catalog.NativeEndpointsFor(p.Endpoints), ",")
		extra := ""
		if p.MaxConcurrency > 0 || p.AccountsAtOnce > 0 || p.MinIntervalMs > 0 {
			extra = fmt.Sprintf(" defaults(max_concurrency=%d,accounts_at_once=%d,min_interval_ms=%d)", p.MaxConcurrency, p.AccountsAtOnce, p.MinIntervalMs)
		}
		if _, err := fmt.Fprintf(ioCfg.Stdout, "%-14s %-28s endpoints=%-24s url=%s%s\n", p.ID, p.Name, native, primaryEndpointURL(p.Endpoints), extra); err != nil {
			return err
		}
	}
	return nil
}

func formatProviderGuardrails(p config.ProviderConfig) string {
	var parts []string
	if p.MaxConcurrency > 0 {
		parts = append(parts, fmt.Sprintf("max_concurrency=%d", p.MaxConcurrency))
	}
	if p.MaxRPM > 0 {
		parts = append(parts, fmt.Sprintf("max_rpm=%d", p.MaxRPM))
	}
	if p.AccountsAtOnce > 0 {
		parts = append(parts, fmt.Sprintf("accounts_at_once=%d", p.AccountsAtOnce))
	}
	if p.MinIntervalMs > 0 {
		parts = append(parts, fmt.Sprintf("min_interval_ms=%d", p.MinIntervalMs))
	}
	if p.Max5hRequests > 0 {
		parts = append(parts, fmt.Sprintf("max_5h_requests=%d", p.Max5hRequests))
	}
	if p.MaxRPD > 0 {
		parts = append(parts, fmt.Sprintf("max_rpd=%d", p.MaxRPD))
	}
	if p.MaxDayTokens > 0 {
		parts = append(parts, fmt.Sprintf("max_day_tokens=%d", p.MaxDayTokens))
	}
	if p.TLSFingerprint != "" {
		parts = append(parts, "tls_fingerprint="+p.TLSFingerprint)
	}
	return strings.Join(parts, " ")
}

func formatProviderListExtras(preset string, ep config.EndpointsConfig) string {
	var parts []string
	if preset != "" {
		parts = append(parts, "preset="+preset)
	}
	if u := primaryEndpointURL(ep); u != "" {
		parts = append(parts, "url="+u)
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, " ")
}

func primaryEndpointURL(ep config.EndpointsConfig) string {
	for _, u := range []string{ep.Chat, ep.Responses, ep.Anthropic, ep.Gemini} {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
