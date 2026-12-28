package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"golang.org/x/term"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/vault"
)

func runProvider(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider <add|list|remove|test> [flags]")
	}
	switch args[0] {
	case "add":
		return runProviderAdd(ctx, args[1:], jsonMode, ioCfg)
	case "list":
		return runProviderList(jsonMode, ioCfg)
	case "remove", "rm":
		return runProviderRemove(ctx, args[1:], jsonMode, ioCfg)
	case "test":
		return runProviderTest(ctx, args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown provider subcommand %q", args[0]))
	}
}

type providerAddOpts struct {
	id                         string
	preset                     string
	apiKeyStdin                bool
	apiKeyEnv                  string
	noAuth                     bool
	allowUnauthenticatedRemote bool
	authHeader                 string
	chatURL                    string
	responsesURL               string
	anthropicURL               string
	geminiURL                  string
}

func parseProviderAddArgs(args []string) (providerAddOpts, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return providerAddOpts{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider add <id> [--preset <p>] [--api-key-stdin|--api-key-env VAR|--no-auth]")
	}
	opts := providerAddOpts{id: strings.ToLower(strings.TrimSpace(args[0]))}
	fs := flag.NewFlagSet("provider add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&opts.preset, "preset", "", "built-in preset ID (defaults to provider id if known)")
	fs.BoolVar(&opts.apiKeyStdin, "api-key-stdin", false, "read API key from stdin and store encrypted in vault")
	fs.StringVar(&opts.apiKeyEnv, "api-key-env", "", "reference an environment variable name (stores ${VAR})")
	fs.BoolVar(&opts.noAuth, "no-auth", false, "configure api_key: none (for local loopback or explicitly authorized remote endpoints)")
	fs.BoolVar(&opts.allowUnauthenticatedRemote, "allow-unauthenticated-remote", false, "explicitly allow api_key: none with non-loopback endpoint")
	fs.StringVar(&opts.authHeader, "auth-header", "", "override auth header mode (bearer|x-api-key|x-goog-api-key)")
	fs.StringVar(&opts.chatURL, "chat-url", "", "OpenAI Chat Completions base URL")
	fs.StringVar(&opts.responsesURL, "responses-url", "", "OpenAI Responses base URL")
	fs.StringVar(&opts.anthropicURL, "anthropic-url", "", "Anthropic Messages base URL")
	fs.StringVar(&opts.geminiURL, "gemini-url", "", "Gemini base URL")
	if err := fs.Parse(args[1:]); err != nil {
		return providerAddOpts{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	if opts.preset == "" {
		if _, ok := catalog.LookupPreset(opts.id); ok {
			opts.preset = opts.id
		}
	}
	return opts, nil
}

func runProviderAdd(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	opts, err := parseProviderAddArgs(args)
	if err != nil {
		return err
	}
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return err
	}
	plannedRef := plannedKeyRef(opts)
	p := buildProviderConfig(opts, plannedRef)
	cfg.Providers[opts.id] = p
	// Validate full config draft BEFORE mutating vault so invalid options leave no orphan secrets.
	if err := cfg.Validate(); err != nil {
		return err
	}
	if _, err := resolveAndStoreKeyRef(ctx, home, opts, ioCfg); err != nil {
		return err
	}
	if err := config.SaveFile(cfgPath, cfg); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{
			"id":          opts.id,
			"preset":      p.Preset,
			"api_key":     p.APIKey,
			"config_path": cfgPath,
		})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Added provider %s (%s) to %s\n", opts.id, p.APIKey, cfgPath)
	return err
}

func plannedKeyRef(opts providerAddOpts) string {
	if opts.noAuth {
		return "none"
	}
	if envName := strings.TrimSpace(opts.apiKeyEnv); envName != "" {
		return fmt.Sprintf("${%s}", envName)
	}
	return "vault:" + opts.id + "/default"
}

func buildProviderConfig(opts providerAddOpts, keyRef string) config.ProviderConfig {
	p := config.ProviderConfig{
		Preset:                     opts.preset,
		APIKey:                     keyRef,
		AllowUnauthenticatedRemote: opts.allowUnauthenticatedRemote,
		AuthHeader:                 opts.authHeader,
		Endpoints: config.EndpointsConfig{
			Chat:      opts.chatURL,
			Responses: opts.responsesURL,
			Anthropic: opts.anthropicURL,
			Gemini:    opts.geminiURL,
		},
	}
	return catalog.ApplyPresetDefaults(p)
}

func resolveAndStoreKeyRef(ctx context.Context, home string, opts providerAddOpts, ioCfg IO) (string, error) {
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
	secretID := opts.id + "/default"
	if err := v.Set(ctx, secretID, secret); err != nil {
		return "", err
	}
	return "vault:" + secretID, nil
}

func readSecretKey(fromStdin bool, ioCfg IO) (string, error) {
	if fromStdin {
		raw, err := io.ReadAll(io.LimitReader(ioCfg.Stdin, 16*1024))
		if err != nil {
			return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("read api key from stdin: %v", err))
		}
		secret := strings.TrimSpace(string(raw))
		if secret == "" {
			return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "stdin API key is empty")
		}
		return secret, nil
	}
	if f, ok := ioCfg.Stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		_, _ = fmt.Fprint(ioCfg.Stderr, "API key: ")
		raw, err := term.ReadPassword(int(f.Fd()))
		_, _ = fmt.Fprintln(ioCfg.Stderr)
		if err != nil {
			return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("read hidden API key: %v", err))
		}
		secret := strings.TrimSpace(string(raw))
		if secret == "" {
			return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "API key must not be empty")
		}
		return secret, nil
	}
	return "", foundation.NewError(
		foundation.ExitUsage,
		foundation.CategoryUsage,
		"non-interactive mode requires --api-key-stdin, --api-key-env <VAR>, or --no-auth",
	)
}

func runProviderList(jsonMode bool, ioCfg IO) error {
	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return err
	}
	type row struct {
		ID        string   `json:"id"`
		Preset    string   `json:"preset,omitempty"`
		Enabled   bool     `json:"enabled"`
		APIKeyRef string   `json:"api_key"`
		Native    []string `json:"native_endpoints"`
	}
	ids := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rows := make([]row, 0, len(ids))
	for _, id := range ids {
		p := catalog.ApplyPresetDefaults(cfg.Providers[id])
		rows = append(rows, row{
			ID:        id,
			Preset:    p.Preset,
			Enabled:   p.IsEnabled(),
			APIKeyRef: p.APIKey,
			Native:    catalog.NativeEndpointsFor(p.Endpoints),
		})
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"providers": rows})
	}
	if len(rows) == 0 {
		_, err = fmt.Fprintln(ioCfg.Stdout, "No providers configured.")
		return err
	}
	for _, r := range rows {
		_, err = fmt.Fprintf(ioCfg.Stdout, "%-16s enabled=%-5v key=%-24s endpoints=%s\n", r.ID, r.Enabled, r.APIKeyRef, strings.Join(r.Native, ","))
		if err != nil {
			return err
		}
	}
	return nil
}

func runProviderRemove(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) != 1 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai provider remove <id>")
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
	delete(cfg.Providers, id)
	if err := config.SaveFile(cfgPath, cfg); err != nil {
		return err
	}
	if err := cleanupUnusedVaultSecret(ctx, home, cfg, p.APIKey, ioCfg); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"removed": id})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Removed provider %s\n", id)
	return err
}

func cleanupUnusedVaultSecret(ctx context.Context, home string, cfg *config.Config, keyRef string, ioCfg IO) error {
	ref, err := config.ParseKeyRef(keyRef)
	if err != nil {
		return err
	}
	if ref.Kind != config.KeyRefVault || vaultRefStillUsed(cfg, ref.Name) {
		return nil
	}
	v, err := openVaultForCLI(ctx, home, "", ioCfg)
	if err != nil {
		return err
	}
	return v.Delete(ctx, ref.Name)
}

func vaultRefStillUsed(cfg *config.Config, secretID string) bool {
	for _, other := range cfg.Providers {
		if ref, err := config.ParseKeyRef(other.APIKey); err == nil && ref.Kind == config.KeyRefVault && ref.Name == secretID {
			return true
		}
	}
	return false
}

func runProviderTest(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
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
	vaultGet, err := buildLazyVaultGetter(ctx, home, cfg, "", ioCfg)
	if err != nil {
		return err
	}
	if _, err := config.ResolveProviderKey(p, ioCfg.Getenv, vaultGet); err != nil {
		return err
	}
	svc := catalog.NewService(home, nil)
	count, skipped, probeErr := svc.ProbeProvider(ctx, id, p, func(_ string, pc config.ProviderConfig) (string, error) {
		return config.ResolveProviderKey(pc, ioCfg.Getenv, vaultGet)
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

func loadOrDefaultConfig(cfgPath string) (*config.Config, error) {
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || foundation.ExitCode(err) == foundation.ExitNotFound {
			return config.DefaultConfig(), nil
		}
		return nil, err
	}
	return cfg, nil
}

func buildLazyVaultGetter(ctx context.Context, home string, cfg *config.Config, explicitPass string, ioCfg IO) (func(string) (string, error), error) {
	if !configUsesVault(cfg) {
		return nil, nil
	}
	v, err := openVaultForCLI(ctx, home, explicitPass, ioCfg)
	if err != nil {
		return nil, err
	}
	return func(id string) (string, error) {
		sec, err := v.Get(ctx, id)
		if err == nil {
			ioCfg.Redactor.Add(sec)
		}
		return sec, err
	}, nil
}

func configUsesVault(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	for _, p := range cfg.Providers {
		if ref, err := config.ParseKeyRef(p.APIKey); err == nil && ref.Kind == config.KeyRefVault {
			return true
		}
	}
	return false
}

// Keep explicit vault import reference clear for cross-file helpers.
var _ = vault.ModeKeychain
