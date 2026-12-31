package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
)

const providerHelpUsage = `tea-ai provider <add|list|presets|remove|test|key> [flags]

Subcommands:
  add <id>      Add or update a provider and its primary API key reference
  list          List configured providers, endpoints, and key references
  presets       List built-in provider presets and default guardrails
  remove <id>   Remove a provider and clean up unused vault secrets
  test <id>     Probe provider connectivity and model discovery
  key           Manage multi-key pools (add, list, remove)`

func runProvider(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider <add|list|presets|remove|test|key> [flags]").
			WithHint("Run `tea-ai provider --help` for subcommand details.")
	}
	if isHelpArg(args[0]) {
		return printSubcommandHelp(ioCfg.Stdout, providerHelpUsage, nil, "  tea-ai provider presets\n  tea-ai provider add deepseek --api-key-stdin\n  tea-ai provider list")
	}
	switch args[0] {
	case "add":
		return runProviderAdd(ctx, args[1:], jsonMode, ioCfg)
	case "list":
		return runProviderList(args[1:], jsonMode, ioCfg)
	case "presets":
		return runProviderPresets(args[1:], jsonMode, ioCfg)
	case "remove", "rm":
		return runProviderRemove(ctx, args[1:], jsonMode, ioCfg)
	case "test":
		return runProviderTest(ctx, args[1:], jsonMode, ioCfg)
	case "key":
		return runProviderKey(ctx, args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown provider subcommand %q", args[0])).
			WithHint("Run `tea-ai provider --help` to see available subcommands.")
	}
}

type providerAddOpts struct {
	id                         string
	preset                     string
	apiKeyStdin                bool
	apiKeyEnv                  string
	apiKeyEnvSet               bool
	noAuth                     bool
	allowUnauthenticatedRemote bool
	passthroughSet             bool
	passthroughOnly            bool
	disableCooling             bool
	proxyURL                   string
	tlsFingerprint             string
	maxConcurrency             int
	maxRPM                     int
	accountsAtOnce             int
	minIntervalMs              int
	max5hRequests              int
	maxRPD                     int
	maxDayTokens               int64
	authHeader                 string
	chatURL                    string
	responsesURL               string
	anthropicURL               string
	geminiURL                  string
}

func newProviderAddFlagSet(opts *providerAddOpts) *flag.FlagSet {
	fs := flag.NewFlagSet("provider add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.preset, "preset", "", "built-in preset ID (defaults to provider id if known; see 'tea-ai provider presets')")
	fs.BoolVar(&opts.apiKeyStdin, "api-key-stdin", false, "read API key from stdin and store encrypted in vault")
	fs.StringVar(&opts.apiKeyEnv, "api-key-env", "", "environment variable name without '$' (stores ${ENV_NAME})")
	fs.BoolVar(&opts.noAuth, "no-auth", false, "configure api_key: none (for local loopback or explicitly authorized remote endpoints)")
	fs.BoolVar(&opts.allowUnauthenticatedRemote, "allow-unauthenticated-remote", false, "explicitly allow api_key: none with non-loopback endpoint")
	fs.BoolVar(&opts.passthroughOnly, "passthrough-only", false, "enforce native passthrough only (auto-enabled for local aggregator proxies)")
	fs.BoolVar(&opts.disableCooling, "disable-cooling", false, "disable tea-ai-side failure cooldowns for this provider")
	fs.StringVar(&opts.proxyURL, "proxy-url", "", "outbound proxy URL (http/https/socks5/socks5h or 'direct')")
	fs.StringVar(&opts.tlsFingerprint, "tls-fingerprint", "", "outbound uTLS profile (chrome|firefox|safari|ios|edge|random|none)")
	fs.IntVar(&opts.maxConcurrency, "max-concurrency", 0, "max concurrent upstream requests per key")
	fs.IntVar(&opts.maxRPM, "max-rpm", 0, "max requests per minute per key")
	fs.IntVar(&opts.accountsAtOnce, "accounts-at-once", 0, "max concurrent active keys sharing the same egress/proxy")
	fs.IntVar(&opts.minIntervalMs, "min-interval-ms", 0, "minimum interval in milliseconds between requests per key")
	fs.IntVar(&opts.max5hRequests, "max-5h-requests", 0, "max upstream requests per key in a rolling 5h window (0=unlimited)")
	fs.IntVar(&opts.maxRPD, "max-rpd", 0, "max upstream requests per key per UTC day (0=unlimited)")
	fs.Int64Var(&opts.maxDayTokens, "max-day-tokens", 0, "max upstream tokens per key per UTC day (0=unlimited)")
	fs.StringVar(&opts.authHeader, "auth-header", "", "override auth header mode (bearer|x-api-key|x-goog-api-key)")
	fs.StringVar(&opts.chatURL, "chat-url", "", "OpenAI Chat Completions base URL (e.g. https://host/v1, without /chat/completions)")
	fs.StringVar(&opts.responsesURL, "responses-url", "", "OpenAI Responses base URL (e.g. https://host/v1, without /responses)")
	fs.StringVar(&opts.anthropicURL, "anthropic-url", "", "Anthropic Messages base URL (e.g. https://host, without /messages)")
	fs.StringVar(&opts.geminiURL, "gemini-url", "", "Gemini base URL (e.g. https://host/v1beta)")
	return fs
}

func parseProviderAddArgs(args []string, out io.Writer) (providerAddOpts, bool, error) {
	const usage = "tea-ai provider add <id> [--preset <p>] [--api-key-stdin|--api-key-env <ENV_NAME>|--no-auth] [flags]"
	const examples = "  printf '%s\\n' \"$DEEPSEEK_API_KEY\" | tea-ai provider add deepseek --api-key-stdin\n  tea-ai provider add deepseek --api-key-env DEEPSEEK_API_KEY\n  tea-ai provider add relay --chat-url https://relay.example.com/v1 --api-key-stdin"
	var opts providerAddOpts
	fs := newProviderAddFlagSet(&opts)
	if hasLeadingHelpFlag(args, 1) {
		return opts, true, printSubcommandHelp(out, usage, fs, examples)
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return opts, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: "+usage)
	}
	opts.id = strings.ToLower(strings.TrimSpace(args[0]))
	if shown, err := parseNoArgFlagSet(fs, args[1:], usage, examples, out); err != nil || shown {
		return opts, shown, err
	}
	return finalizeProviderAddOpts(fs, opts)
}

func finalizeProviderAddOpts(fs *flag.FlagSet, opts providerAddOpts) (providerAddOpts, bool, error) {
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "passthrough-only" {
			opts.passthroughSet = true
		}
		if f.Name == "api-key-env" {
			opts.apiKeyEnvSet = true
		}
	})
	envName, err := validateKeySourceFlags(opts.apiKeyStdin, opts.apiKeyEnvSet, opts.apiKeyEnv, opts.noAuth)
	if err != nil {
		return opts, false, err
	}
	opts.apiKeyEnv = envName
	if opts.preset == "" {
		if _, ok := config.LookupPreset(opts.id); ok {
			opts.preset = opts.id
		}
	}
	return opts, false, nil
}

func runProviderAdd(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	opts, shown, err := parseProviderAddArgs(args, ioCfg.Stdout)
	if err != nil || shown {
		return err
	}
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	keySrc := keyRefSource{
		noAuth:      opts.noAuth,
		apiKeyEnv:   opts.apiKeyEnv,
		apiKeyStdin: opts.apiKeyStdin,
		secretID:    opts.id + "/default",
	}
	p, autoPassthrough := buildProviderConfig(opts, planKeyRef(keySrc))
	// Validate provider and readable existing config BEFORE mutating vault so invalid options leave no orphan secrets.
	if err := config.ValidateProvider(opts.id, p); err != nil {
		return err
	}
	if _, err := loadOrDefaultConfig(cfgPath); err != nil {
		return err
	}
	if _, err := storeKeyRefSecret(ctx, home, keySrc, ioCfg); err != nil {
		return err
	}
	if _, err := config.UpdateFile(cfgPath, func(cfg *config.Config) error {
		cfg.Providers[opts.id] = p
		return nil
	}); err != nil {
		return err
	}
	return emitProviderAddResult(ioCfg, jsonMode, opts.id, opts.apiKeyEnv, cfgPath, p, autoPassthrough)
}

func emitProviderAddResult(ioCfg IO, jsonMode bool, id, envName, cfgPath string, p config.ProviderConfig, autoPassthrough bool) error {
	if jsonMode {
		return emitProviderAddJSON(ioCfg.Stdout, id, cfgPath, p, autoPassthrough)
	}
	return emitProviderAddText(ioCfg, id, envName, cfgPath, p, autoPassthrough)
}

func emitProviderAddJSON(w io.Writer, id, cfgPath string, p config.ProviderConfig, autoPassthrough bool) error {
	out := map[string]any{
		"id":               id,
		"preset":           p.Preset,
		"api_key":          p.APIKey,
		"config_path":      cfgPath,
		"passthrough_only": p.PassthroughOnly,
	}
	if autoPassthrough {
		out["auto_passthrough_only"] = true
	}
	for k, v := range map[string]int64{
		"max_concurrency": int64(p.MaxConcurrency), "max_rpm": int64(p.MaxRPM),
		"accounts_at_once": int64(p.AccountsAtOnce), "min_interval_ms": int64(p.MinIntervalMs),
		"max_5h_requests": int64(p.Max5hRequests), "max_rpd": int64(p.MaxRPD),
		"max_day_tokens": p.MaxDayTokens,
	} {
		if v > 0 {
			out[k] = v
		}
	}
	if p.TLSFingerprint != "" {
		out["tls_fingerprint"] = p.TLSFingerprint
	}
	return foundation.WriteJSON(w, out)
}

func emitProviderAddText(ioCfg IO, id, envName, cfgPath string, p config.ProviderConfig, autoPassthrough bool) error {
	presetInfo := ""
	if p.Preset != "" {
		presetInfo = fmt.Sprintf(", preset=%s", p.Preset)
	}
	if _, err := fmt.Fprintf(ioCfg.Stdout, "Added provider %s (%s%s) to %s\n", id, p.APIKey, presetInfo, cfgPath); err != nil {
		return err
	}
	if autoPassthrough {
		if _, err := fmt.Fprintln(ioCfg.Stdout, "  guardrail: auto-enabled passthrough_only: true for local aggregator proxy (override with --passthrough-only=false)"); err != nil {
			return err
		}
	}
	if summary := formatProviderGuardrails(p); summary != "" {
		if _, err := fmt.Fprintf(ioCfg.Stdout, "  guardrail: %s\n", summary); err != nil {
			return err
		}
	}
	if envName != "" && strings.TrimSpace(ioCfg.Getenv(envName)) == "" {
		_, err := fmt.Fprintf(ioCfg.Stdout, "  note: environment variable %s is not set in this shell; export it before starting or restarting the daemon\n", envName)
		return err
	}
	return nil
}

func buildProviderConfig(opts providerAddOpts, keyRef string) (config.ProviderConfig, bool) {
	p := config.ProviderConfig{
		Preset: opts.preset, APIKey: keyRef, AllowUnauthenticatedRemote: opts.allowUnauthenticatedRemote,
		PassthroughOnly: opts.passthroughOnly, DisableCooling: opts.disableCooling,
		ProxyURL: strings.TrimSpace(opts.proxyURL), TLSFingerprint: strings.TrimSpace(opts.tlsFingerprint),
		MaxConcurrency: opts.maxConcurrency, MaxRPM: opts.maxRPM, AccountsAtOnce: opts.accountsAtOnce,
		MinIntervalMs: opts.minIntervalMs, Max5hRequests: opts.max5hRequests, MaxRPD: opts.maxRPD,
		MaxDayTokens: opts.maxDayTokens, AuthHeader: opts.authHeader,
		Endpoints: config.EndpointsConfig{Chat: opts.chatURL, Responses: opts.responsesURL, Anthropic: opts.anthropicURL, Gemini: opts.geminiURL},
	}
	eff := p.Effective()
	autoPassthrough := false
	if !opts.passthroughSet && config.LooksLikeLocalAggregator(opts.id, eff) {
		eff.PassthroughOnly = true
		autoPassthrough = true
	}
	return eff, autoPassthrough
}

func runProviderList(args []string, jsonMode bool, ioCfg IO) error {
	if shown, err := handleNoArgHelp(args, "tea-ai provider list [--json]", "  tea-ai provider list\n  tea-ai provider list --json", ioCfg.Stdout); err != nil || shown {
		return err
	}
	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return err
	}
	return emitProviderList(ioCfg.Stdout, jsonMode, buildProviderListRows(cfg))
}

type providerListRow struct {
	ID        string                 `json:"id"`
	Preset    string                 `json:"preset,omitempty"`
	Enabled   bool                   `json:"enabled"`
	APIKeyRef string                 `json:"api_key"`
	Native    []string               `json:"native_endpoints"`
	Endpoints config.EndpointsConfig `json:"endpoints"`
}

func buildProviderListRows(cfg *config.Config) []providerListRow {
	ids := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rows := make([]providerListRow, 0, len(ids))
	for _, id := range ids {
		p := cfg.Providers[id].Effective()
		rows = append(rows, providerListRow{
			ID: id, Preset: p.Preset, Enabled: p.IsEnabled(), APIKeyRef: p.APIKey,
			Native: catalog.NativeEndpointsFor(p.Endpoints), Endpoints: p.Endpoints,
		})
	}
	return rows
}

func emitProviderList(w io.Writer, jsonMode bool, rows []providerListRow) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]any{"providers": rows})
	}
	if len(rows) == 0 {
		_, err := fmt.Fprintln(w, "No providers configured.")
		return err
	}
	for _, r := range rows {
		if _, err := fmt.Fprintf(w, "%-16s enabled=%-5v key=%-24s endpoints=%s%s\n", r.ID, r.Enabled, r.APIKeyRef, strings.Join(r.Native, ","), formatProviderListExtras(r.Preset, r.Endpoints)); err != nil {
			return err
		}
	}
	return nil
}

func runProviderRemove(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai provider remove <id> [--json]", nil, "  tea-ai provider remove deepseek")
	}
	if len(args) != 1 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider remove <id>")
	}
	id := strings.ToLower(strings.TrimSpace(args[0]))
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if err := requireConfigExists(cfgPath); err != nil {
		return err
	}
	var removed config.ProviderConfig
	cfg, err := config.UpdateFile(cfgPath, func(cur *config.Config) error {
		p, exists := cur.Providers[id]
		if !exists {
			return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("provider %q not found", id))
		}
		removed = p
		delete(cur.Providers, id)
		return nil
	})
	if err != nil {
		return err
	}
	if err := cleanupProviderVaultSecrets(ctx, home, cfg, removed, ioCfg); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"removed": id})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Removed provider %s\n", id)
	return err
}

func runProviderTest(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai provider test <id> [--json]", nil, "  tea-ai provider test deepseek")
	}
	if len(args) != 1 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider test <id>")
	}
	id := strings.ToLower(strings.TrimSpace(args[0]))
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		return err
	}
	p, exists := cfg.Providers[id]
	if !exists {
		return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("provider %q not found", id))
	}
	resolver := newSecretResolver(home, "", ioCfg)
	if _, err := resolver.ResolveProviderKey(ctx, p); err != nil {
		return err
	}
	svc := catalog.NewService(home, nil)
	defer svc.CloseIdleConnections()
	count, skipped, probeErr := svc.ProbeProvider(ctx, id, p, func(_ string, pc config.ProviderConfig) (string, error) {
		return resolver.ResolveProviderKey(ctx, pc)
	})
	if probeErr != nil {
		return foundation.NewError(foundation.ExitUpstream, foundation.CategoryUpstream, fmt.Sprintf("provider %s probe failed: %v", id, probeErr)).WithCause(probeErr)
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{
			"provider":            id,
			"ok":                  true,
			"models":              count,
			"skipped_remote_list": skipped,
		})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Provider %s ok (%d models available, skipped_remote_list=%v)\n", id, count, skipped)
	return err
}
