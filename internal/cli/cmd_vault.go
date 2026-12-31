package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/vault"
)

const vaultHelpUsage = `tea-ai vault <status|set|list|remove> [flags]

Subcommands:
  status        Show active credential store backend, path, and lock state
  set <id>      Store or update vault:<id> secret via hidden prompt or --stdin
  list          List stored secret IDs (never prints secret values)
  remove <id>   Remove secret ID from the active vault`

func runVault(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai vault <status|set|list|remove> [flags]").
			WithHint("Run `tea-ai vault --help` for subcommand details.")
	}
	if isHelpArg(args[0]) {
		return printSubcommandHelp(ioCfg.Stdout, vaultHelpUsage, nil, "  tea-ai vault status\n  printf '%s\\n' \"$SECRET\" | tea-ai vault set server/management --stdin\n  tea-ai vault list")
	}
	switch args[0] {
	case "status":
		return runVaultStatus(ctx, args[1:], jsonMode, ioCfg)
	case "set":
		return runVaultSet(ctx, args[1:], jsonMode, ioCfg)
	case "list":
		return runVaultList(ctx, args[1:], jsonMode, ioCfg)
	case "remove", "rm":
		return runVaultRemove(ctx, args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown vault subcommand %q", args[0])).
			WithHint("Run `tea-ai vault --help` to see available subcommands.")
	}
}

func runVaultStatus(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	const usage = "tea-ai vault status [--json]"
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, usage, nil, "  tea-ai vault status\n  TEA_AI_CREDENTIAL_STORE=encrypted-file tea-ai vault status --json")
	}
	if len(args) > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(args, " ")))
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	mode, vaultPath, exists, err := inspectVaultFile(home, ioCfg)
	if err != nil {
		return err
	}
	readable, secretCount, statusErr := probeVaultReadState(ctx, home, mode, exists, ioCfg)
	if jsonMode {
		out := map[string]any{
			"mode":         string(mode),
			"path":         vaultPath,
			"exists":       exists,
			"readable":     readable,
			"secret_count": secretCount,
		}
		if statusErr != "" {
			out["error"] = ioCfg.Redactor.Text(statusErr)
		}
		return foundation.WriteJSON(ioCfg.Stdout, out)
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "vault: mode=%s path=%s exists=%v readable=%v secrets=%d\n", mode, vaultPath, exists, readable, secretCount)
	if err != nil || statusErr == "" {
		return err
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "  note: %s\n", ioCfg.Redactor.Text(statusErr))
	return err
}

func probeVaultReadState(ctx context.Context, home string, mode vault.StoreMode, exists bool, ioCfg IO) (bool, int, string) {
	if !exists {
		return probeUninitializedVaultBackend(ctx, home, mode, ioCfg)
	}
	v, err := vault.OpenReadOnly(ctx, vault.Options{HomeDir: home, Mode: mode, Getenv: ioCfg.Getenv})
	if err != nil {
		return false, 0, err.Error()
	}
	ids, err := v.List(ctx)
	if err != nil {
		return false, 0, err.Error()
	}
	return true, len(ids), ""
}

func probeUninitializedVaultBackend(ctx context.Context, home string, mode vault.StoreMode, ioCfg IO) (bool, int, string) {
	if mode == vault.ModeEncryptedFile {
		if _, err := vault.ResolvePassphrase("", ioCfg.Getenv); err != nil {
			return false, 0, err.Error()
		}
		return true, 0, ""
	}
	_, err := vault.OpenReadOnly(ctx, vault.Options{HomeDir: home, Mode: mode, Getenv: ioCfg.Getenv})
	if err == nil || errors.Is(err, vault.ErrMasterKeyMissing) {
		return true, 0, ""
	}
	return false, 0, err.Error()
}

func runVaultSet(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	id, fromStdin, shown, err := parseVaultSetArgs(args, ioCfg.Stdout)
	if err != nil || shown {
		return err
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if err := paths.RefuseSymlink(home); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	secret, err := readSecretInput(fromStdin, "Secret value: ", "non-interactive mode requires --stdin", ioCfg)
	if err != nil {
		return err
	}
	ioCfg.Redactor.Add(secret)
	v, err := openVaultForCLI(ctx, home, "", ioCfg)
	if err != nil {
		return err
	}
	if err := v.Set(ctx, id, secret); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"id": id, "ref": "vault:" + id, "stored": true})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Stored vault:%s\n", id)
	return err
}

func parseVaultSetArgs(args []string, out io.Writer) (string, bool, bool, error) {
	const usage = "tea-ai vault set <id> [--stdin] [--json]"
	const examples = "  tea-ai vault set server/management\n  printf '%s\\n' \"$MGMT_SECRET\" | tea-ai vault set server/management --stdin"
	fs := flag.NewFlagSet("vault set", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fromStdin := fs.Bool("stdin", false, "read secret value from stdin instead of interactive prompt")
	if hasLeadingHelpFlag(args, 1) {
		return "", false, true, printSubcommandHelp(out, usage, fs, examples)
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", false, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: "+usage)
	}
	id, err := validateVaultSecretID(args[0])
	if err != nil {
		return "", false, false, err
	}
	if shown, err := parseNoArgFlagSet(fs, args[1:], usage, examples, out); err != nil || shown {
		return "", false, shown, err
	}
	return id, *fromStdin, false, nil
}

func runVaultList(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if shown, err := handleNoArgHelp(args, "tea-ai vault list [--json]", "  tea-ai vault list\n  tea-ai vault list --json", ioCfg.Stdout); err != nil || shown {
		return err
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	mode, _, exists, err := inspectVaultFile(home, ioCfg)
	if err != nil {
		return err
	}
	ids, err := loadVaultIDs(ctx, home, mode, exists, ioCfg)
	if err != nil {
		return err
	}
	return emitVaultList(ioCfg.Stdout, jsonMode, mode, ids)
}

func loadVaultIDs(ctx context.Context, home string, mode vault.StoreMode, exists bool, ioCfg IO) ([]string, error) {
	if !exists {
		return []string{}, nil
	}
	v, err := vault.OpenReadOnly(ctx, vault.Options{HomeDir: home, Mode: mode, Getenv: ioCfg.Getenv})
	if err != nil {
		return nil, err
	}
	return v.List(ctx)
}

func emitVaultList(w io.Writer, jsonMode bool, mode vault.StoreMode, ids []string) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]any{"mode": string(mode), "secrets": ids})
	}
	if len(ids) == 0 {
		_, err := fmt.Fprintln(w, "No vault secrets stored.")
		return err
	}
	for _, id := range ids {
		if _, err := fmt.Fprintf(w, "vault:%s\n", id); err != nil {
			return err
		}
	}
	return nil
}

func runVaultRemove(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	const usage = "tea-ai vault remove <id> [--json]"
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, usage, nil, "  tea-ai vault remove server/management")
	}
	if len(args) != 1 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: "+usage)
	}
	id, err := validateVaultSecretID(args[0])
	if err != nil {
		return err
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if err := vault.DeleteIfPresent(ctx, vault.Options{HomeDir: home, Getenv: ioCfg.Getenv}, id); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"removed": id})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Removed vault:%s\n", id)
	return err
}

func validateVaultSecretID(raw string) (string, error) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "vault:")
	ref, err := config.ParseKeyRef("vault:" + trimmed)
	if err != nil || ref.Kind != config.KeyRefVault {
		return "", foundation.NewError(
			foundation.ExitUsage,
			foundation.CategoryUsage,
			fmt.Sprintf("invalid vault secret id %q (allowed: lowercase letters, digits, '.', '_', '/', '-', no '..')", raw),
		)
	}
	return ref.Name, nil
}

func inspectVaultFile(home string, ioCfg IO) (vault.StoreMode, string, bool, error) {
	if err := paths.RefuseSymlink(home); err != nil {
		return "", "", false, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	mode, err := vault.ResolveMode(ioCfg.Getenv)
	if err != nil {
		return "", "", false, err
	}
	if err := vault.CheckBackendConflict(home, mode); err != nil {
		return "", "", false, err
	}
	vaultPath := vault.FilePath(home, mode)
	if err := paths.RefuseSymlink(vaultPath); err != nil {
		return "", "", false, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	_, statErr := os.Lstat(vaultPath)
	if statErr == nil {
		return mode, vaultPath, true, nil
	}
	if errors.Is(statErr, os.ErrNotExist) {
		return mode, vaultPath, false, nil
	}
	return "", "", false, foundation.NewError(foundation.ExitUsage, foundation.CategoryVault, statErr.Error()).WithCause(statErr)
}

func readSecretKey(fromStdin bool, ioCfg IO) (string, error) {
	return readSecretInput(
		fromStdin,
		"API key: ",
		"non-interactive mode requires --api-key-stdin, --api-key-env <ENV_NAME>, or --no-auth",
		ioCfg,
	)
}

func readSecretInput(fromStdin bool, prompt, nonInteractiveMsg string, ioCfg IO) (string, error) {
	if fromStdin {
		raw, err := io.ReadAll(io.LimitReader(ioCfg.Stdin, 16*1024))
		if err != nil {
			return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("read secret from stdin: %v", err))
		}
		secret := strings.TrimSpace(string(raw))
		if secret == "" {
			return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "stdin secret is empty")
		}
		return secret, nil
	}
	if f, ok := ioCfg.Stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		_, _ = fmt.Fprint(ioCfg.Stderr, prompt)
		raw, err := term.ReadPassword(int(f.Fd()))
		_, _ = fmt.Fprintln(ioCfg.Stderr)
		if err != nil {
			return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("read hidden secret: %v", err))
		}
		secret := strings.TrimSpace(string(raw))
		if secret == "" {
			return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "secret must not be empty")
		}
		return secret, nil
	}
	return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, nonInteractiveMsg)
}
