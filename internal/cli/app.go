package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/redact"
	"github.com/futuretea/tea-ai/internal/vault"
)

var envVarNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// IO bundles standard streams and environment hooks so CLI commands are cleanly testable.
type IO struct {
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
	Getenv   func(string) string
	Version  string
	Redactor *redact.Registry
}

// Run executes a tea-ai CLI invocation and returns its semantic exit code.
func Run(ctx context.Context, args []string, ioCfg IO) int {
	ioCfg = normalizeIO(ioCfg)
	jsonMode, filtered := extractJSONFlag(args)

	err := dispatch(ctx, filtered, jsonMode, ioCfg)
	if err == nil {
		return foundation.ExitOK
	}
	_ = foundation.WriteError(ioCfg.Stderr, err, jsonMode, ioCfg.Redactor.Text)
	return foundation.ExitCode(err)
}

func normalizeIO(ioCfg IO) IO {
	if ioCfg.Stdin == nil {
		ioCfg.Stdin = os.Stdin
	}
	if ioCfg.Stdout == nil {
		ioCfg.Stdout = os.Stdout
	}
	if ioCfg.Stderr == nil {
		ioCfg.Stderr = os.Stderr
	}
	if ioCfg.Getenv == nil {
		ioCfg.Getenv = os.Getenv
	}
	if ioCfg.Version == "" {
		ioCfg.Version = "0.1.0-dev"
	}
	if ioCfg.Redactor == nil {
		ioCfg.Redactor = redact.NewRegistry()
	}
	return ioCfg
}

func extractJSONFlag(args []string) (bool, []string) {
	jsonMode := false
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a == "--json" {
			jsonMode = true
			continue
		}
		if after, ok := strings.CutPrefix(a, "--json="); ok {
			jsonMode = strings.EqualFold(after, "true") || after == "1"
			continue
		}
		out = append(out, a)
	}
	return jsonMode, out
}

type commandHandler func(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error

func commandTable() map[string]commandHandler {
	return map[string]commandHandler{
		"init":     func(_ context.Context, args []string, jsonMode bool, ioCfg IO) error { return runInit(args, jsonMode, ioCfg) },
		"provider": runProvider,
		"group":    runGroup,
		"key":      runKey,
		"usage":    runUsage,
		"cooldown": runCooldown,
		"serve":    func(ctx context.Context, args []string, _ bool, ioCfg IO) error { return runServe(ctx, args, ioCfg) },
		"__daemon": func(ctx context.Context, args []string, _ bool, ioCfg IO) error { return runDetachedDaemon(ctx, args, ioCfg) },
		"daemon":   runDaemon,
		"top":      runTop,
		"models":   runModels,
		"doctor":   runDoctor,
		"vault":    runVault,
	}
}

func dispatch(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		return printHelp(ioCfg.Stdout)
	}
	if isVersionArg(args[0]) {
		return printVersion(ioCfg.Stdout, ioCfg.Version, jsonMode)
	}
	handler, ok := commandTable()[args[0]]
	if !ok {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown command %q", args[0])).
			WithHint("Run `tea-ai --help` to see available commands.")
	}
	return handler(ctx, args[1:], jsonMode, ioCfg)
}

func isHelpArg(s string) bool    { return s == "-h" || s == "--help" || s == "help" }
func isVersionArg(s string) bool { return s == "-v" || s == "--version" || s == "version" }

func hasHelpFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

func hasLeadingHelpFlag(args []string, posCount int) bool {
	limit := min(len(args), posCount)
	for _, a := range args[:limit] {
		if a == "-h" || a == "--help" {
			return true
		}
	}
	return false
}

func printSubcommandHelp(w io.Writer, usage string, fs *flag.FlagSet, examples string) error {
	var b strings.Builder
	fmt.Fprintf(&b, "Usage:\n  %s\n", strings.TrimSpace(usage))
	if fs != nil {
		hasFlags := false
		fs.VisitAll(func(*flag.Flag) { hasFlags = true })
		if hasFlags {
			b.WriteString("\nFlags:\n")
			var fb bytes.Buffer
			fs.SetOutput(&fb)
			fs.PrintDefaults()
			fs.SetOutput(io.Discard)
			b.WriteString(fb.String())
		}
	}
	if trimmed := strings.TrimSpace(examples); trimmed != "" {
		fmt.Fprintf(&b, "\nExamples:\n%s\n", trimmed)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

func parseFlagSet(fs *flag.FlagSet, args []string, usage, examples string, out io.Writer) (bool, error) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, printSubcommandHelp(out, usage, fs, examples)
		}
		return false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error()).
			WithHint(fmt.Sprintf("Run `tea-ai %s --help` for usage.", fs.Name()))
	}
	return false, nil
}

func parseNoArgFlagSet(fs *flag.FlagSet, args []string, usage, examples string, out io.Writer) (bool, error) {
	shown, err := parseFlagSet(fs, args, usage, examples, out)
	if err != nil || shown {
		return shown, err
	}
	if fs.NArg() > 0 {
		return false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	return false, nil
}

func handleNoArgHelp(args []string, usage, examples string, out io.Writer) (bool, error) {
	if hasHelpFlag(args) {
		return true, printSubcommandHelp(out, usage, nil, examples)
	}
	if len(args) > 0 {
		return false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(args, " ")))
	}
	return false, nil
}

func validateKeySourceFlags(apiKeyStdin, apiKeyEnvSet bool, apiKeyEnv string, noAuth bool) (string, error) {
	chosen := 0
	for _, v := range []bool{apiKeyStdin, apiKeyEnvSet, noAuth} {
		if v {
			chosen++
		}
	}
	if chosen > 1 {
		return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "specify at most one of --api-key-stdin, --api-key-env, or --no-auth")
	}
	if !apiKeyEnvSet {
		return "", nil
	}
	trimmed := strings.TrimSpace(apiKeyEnv)
	if !envVarNameRe.MatchString(trimmed) {
		return "", foundation.NewError(
			foundation.ExitUsage,
			foundation.CategoryUsage,
			"invalid --api-key-env value: pass an environment variable name (e.g. DEEPSEEK_API_KEY), not $VAR or a raw API key",
		).WithHint("Pass the variable name without '$' (e.g. --api-key-env DEEPSEEK_API_KEY), or pipe the secret via --api-key-stdin.")
	}
	return trimmed, nil
}

func printVersion(w io.Writer, version string, jsonMode bool) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]string{"version": version})
	}
	_, err := fmt.Fprintf(w, "tea-ai %s\n", version)
	return err
}

func printHelp(w io.Writer) error {
	_, err := fmt.Fprint(w, `tea-ai - lightweight zero-CGO LLM API gateway

Usage:
  tea-ai <command> [flags]

Commands:
  init        Initialize $TEA_AI_HOME/config.yaml (default ~/.tea-ai/config.yaml)
  provider    Manage API key providers & key pools (add, list, presets, remove, test, key)
  group       Manage strategy route groups (add, list, show, remove)
  key         Manage client API keys & budgets (create, list, revoke, limit)
  usage       Query or prune local SQLite usage ledger (usage [--range] [--key], usage prune)
  cooldown    Manage runtime cooldown state (reset)
  serve       Run the gateway in the foreground
  daemon      Manage background daemon (start, stop, restart, reload, status, logs)
  top         Live terminal dashboard for status, cooldowns, and local request events
  models      List or refresh unified /v1/models catalog
  doctor      Verify home directory, config, vault, and daemon health
  vault       Manage encrypted vault secrets (status, set, list, remove)
  version     Print tea-ai version

Global flags:
  --json      Emit pure JSON to stdout (errors as structured JSON to stderr)
  -h, --help  Show help

Run 'tea-ai <command> --help' for subcommand flags and examples.
`)
	return err
}

func resolveHomeAndConfig(ioCfg IO) (string, string, error) {
	home, err := paths.ResolveHome(ioCfg.Getenv)
	if err != nil {
		return "", "", foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, err.Error()).WithCause(err)
	}
	return home, paths.ConfigPath(home, ioCfg.Getenv), nil
}

func openVaultForCLI(ctx context.Context, home string, explicitPass string, ioCfg IO) (*vault.Vault, error) {
	mode, err := vault.ResolveMode(ioCfg.Getenv)
	if err != nil {
		return nil, err
	}
	return vault.Open(ctx, vault.Options{
		HomeDir:    home,
		Mode:       mode,
		Passphrase: explicitPass,
		Getenv:     ioCfg.Getenv,
	})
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

func requireConfigExists(cfgPath string) error {
	if err := paths.RefuseSymlink(cfgPath); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	if _, err := os.Lstat(cfgPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return foundation.NewError(foundation.ExitNotFound, foundation.CategoryConfig, fmt.Sprintf("config file not found: %s", cfgPath)).WithCause(err)
		}
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("stat config file: %v", err)).WithCause(err)
	}
	return nil
}

func newSecretResolver(home, explicitPass string, ioCfg IO) *vault.SecretResolver {
	return vault.NewSecretResolver(vault.ResolverOptions{
		HomeDir:    home,
		Passphrase: explicitPass,
		Getenv:     ioCfg.Getenv,
		Redactor:   ioCfg.Redactor,
	})
}

type keyRefSource struct {
	noAuth      bool
	apiKeyEnv   string
	apiKeyStdin bool
	secretID    string
}

func planKeyRef(src keyRefSource) string {
	if src.noAuth {
		return "none"
	}
	if envName := strings.TrimSpace(src.apiKeyEnv); envName != "" {
		return fmt.Sprintf("${%s}", envName)
	}
	return "vault:" + src.secretID
}

func storeKeyRefSecret(ctx context.Context, home string, src keyRefSource, ioCfg IO) (string, error) {
	if src.noAuth || strings.TrimSpace(src.apiKeyEnv) != "" {
		return planKeyRef(src), nil
	}
	secret, err := readSecretKey(src.apiKeyStdin, ioCfg)
	if err != nil {
		return "", err
	}
	ioCfg.Redactor.Add(secret)
	v, err := openVaultForCLI(ctx, home, "", ioCfg)
	if err != nil {
		return "", err
	}
	if err := v.Set(ctx, src.secretID, secret); err != nil {
		return "", err
	}
	return "vault:" + src.secretID, nil
}

func cleanupProviderVaultSecrets(ctx context.Context, home string, cfg *config.Config, p config.ProviderConfig, ioCfg IO) error {
	if p.APIKey != "" {
		if err := cleanupUnusedVaultSecret(ctx, home, cfg, p.APIKey, ioCfg); err != nil {
			return err
		}
	}
	for _, k := range p.Keys {
		if err := cleanupUnusedVaultSecret(ctx, home, cfg, k.APIKey, ioCfg); err != nil {
			return err
		}
	}
	return nil
}

func cleanupUnusedVaultSecret(ctx context.Context, home string, cfg *config.Config, keyRef string, ioCfg IO) error {
	ref, err := config.ParseKeyRef(keyRef)
	if err != nil {
		return err
	}
	if ref.Kind != config.KeyRefVault || slices.Contains(cfg.VaultSecretIDs(false), ref.Name) {
		return nil
	}
	return vault.DeleteIfPresent(ctx, vault.Options{
		HomeDir: home,
		Getenv:  ioCfg.Getenv,
	}, ref.Name)
}
