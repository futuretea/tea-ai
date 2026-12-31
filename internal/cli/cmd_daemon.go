package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/vault"
)

const daemonHelpUsage = `tea-ai daemon <start|stop|restart|reload|status|logs> [flags]

Subcommands:
  start     Start the background gateway daemon (idempotent if already running)
  stop      Stop the running daemon cleanly
  restart   Stop and restart the daemon (required for listen/allow_remote/env changes)
  reload    Trigger an immediate config.yaml hot-reload
  status    Show daemon running state, PID, listen address, and version
  logs      Read or follow redacted JSONL daemon logs`

func runDaemon(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai daemon <start|stop|restart|reload|status|logs>").
			WithHint("Run `tea-ai daemon --help` for subcommand details.")
	}
	if isHelpArg(args[0]) {
		return printSubcommandHelp(ioCfg.Stdout, daemonHelpUsage, nil, "  tea-ai daemon start\n  tea-ai daemon status\n  tea-ai daemon logs --lines 50 --follow")
	}
	switch args[0] {
	case "start":
		return runDaemonStart(ctx, args[1:], jsonMode, ioCfg)
	case "stop":
		return runDaemonStop(ctx, args[1:], jsonMode, ioCfg)
	case "restart":
		return runDaemonRestart(ctx, args[1:], jsonMode, ioCfg)
	case "reload":
		return runDaemonReload(ctx, args[1:], jsonMode, ioCfg)
	case "status":
		return runDaemonStatus(ctx, args[1:], jsonMode, ioCfg)
	case "logs":
		return runDaemonLogs(ctx, args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown daemon subcommand %q", args[0])).
			WithHint("Run `tea-ai daemon --help` to see available subcommands.")
	}
}

func runDaemonStart(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	const usage = "tea-ai daemon start [--listen <host:port>] [--json]"
	const examples = "  tea-ai daemon start\n  tea-ai daemon start --listen 127.0.0.1:3435"
	fs := flag.NewFlagSet("daemon start", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listenOverride := fs.String("listen", "", "override listen address")
	if shown, err := parseFlagSet(fs, args, usage, examples, ioCfg.Stdout); err != nil || shown {
		return err
	}
	if fs.NArg() > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	home, cfgPath, cfg, listenAddr, err := resolveDaemonStartConfig(*listenOverride, ioCfg)
	if err != nil {
		return err
	}
	mode, pass, err := prepareDaemonVaultBootstrap(ctx, home, cfg, ioCfg)
	if err != nil {
		return err
	}
	health, started, err := daemon.EnsureDetached(ctx, daemon.SpawnOptions{
		HomeDir: home, ConfigPath: cfgPath, ListenAddr: listenAddr,
		StoreMode: string(mode), Bootstrap: daemon.BootstrapFrame{Passphrase: pass},
	})
	if err != nil {
		return err
	}
	return writeDaemonStartOutput(ioCfg.Stdout, health, started, jsonMode)
}

func resolveDaemonStartConfig(listenOverride string, ioCfg IO) (string, string, *config.Config, string, error) {
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return "", "", nil, "", err
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return "", "", nil, "", err
	}
	listenAddr := cfg.EffectiveListen()
	if listenOverride != "" {
		listenAddr = listenOverride
	}
	if !daemon.IsLoopbackListenAddr(listenAddr) && !cfg.Server.AllowRemote {
		return "", "", nil, "", foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("refusing non-loopback listen address %q without server.allow_remote: true", listenAddr))
	}
	return home, cfgPath, cfg, listenAddr, nil
}

func writeDaemonStartOutput(w io.Writer, health *daemon.HealthStatus, started, jsonMode bool) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]any{
			"running": true,
			"started": started,
			"pid":     health.PID,
			"addr":    health.Addr,
			"version": health.Version,
		})
	}
	action := "already running"
	if started {
		action = "started"
	}
	_, err := fmt.Fprintf(w, "tea-ai daemon %s (pid=%d, addr=http://%s)\n", action, health.PID, health.Addr)
	return err
}

func prepareDaemonVaultBootstrap(ctx context.Context, home string, cfg *config.Config, ioCfg IO) (vault.StoreMode, string, error) {
	mode, err := vault.ResolveMode(ioCfg.Getenv)
	if err != nil {
		return "", "", err
	}
	if len(cfg.VaultSecretIDs(true)) == 0 {
		return mode, "", nil
	}
	var pass string
	if mode == vault.ModeEncryptedFile {
		pass, err = vault.ResolvePassphrase("", ioCfg.Getenv)
		if err != nil {
			return "", "", err
		}
		ioCfg.Redactor.Add(pass)
	}
	if _, err := vault.OpenReadOnly(ctx, vault.Options{
		HomeDir:    home,
		Mode:       mode,
		Passphrase: pass,
		Getenv:     ioCfg.Getenv,
	}); err != nil {
		return "", "", err
	}
	return mode, pass, nil
}

func runDaemonReload(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai daemon reload [--json]", nil, "  tea-ai daemon reload")
	}
	if len(args) > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(args, " ")))
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	reloaded, err := daemon.ReloadRunning(ctx, home)
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"reloaded": reloaded})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "tea-ai daemon reload ok (changed=%v)\n", reloaded)
	return err
}

func runDaemonStop(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai daemon stop [--json]", nil, "  tea-ai daemon stop")
	}
	if len(args) > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(args, " ")))
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	stopped, err := daemon.StopRunning(ctx, home)
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"stopped": stopped})
	}
	if stopped {
		_, err = fmt.Fprintln(ioCfg.Stdout, "tea-ai daemon stopped")
		return err
	}
	_, err = fmt.Fprintln(ioCfg.Stdout, "tea-ai daemon is not running")
	return err
}

func runDaemonRestart(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	const usage = "tea-ai daemon restart [--listen <host:port>] [--json]"
	const examples = "  tea-ai daemon restart\n  tea-ai daemon restart --listen 127.0.0.1:3435"
	fs := flag.NewFlagSet("daemon restart", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listenOverride := fs.String("listen", "", "override listen address")
	if shown, err := parseNoArgFlagSet(fs, args, usage, examples, ioCfg.Stdout); err != nil || shown {
		return err
	}
	home, _, _, _, err := resolveDaemonStartConfig(*listenOverride, ioCfg)
	if err != nil {
		return err
	}
	if _, err := daemon.StopRunning(ctx, home); err != nil {
		return err
	}
	return runDaemonStart(ctx, args, jsonMode, ioCfg)
}

func runDaemonStatus(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai daemon status [--json]", nil, "  tea-ai daemon status\n  tea-ai daemon status --json")
	}
	if len(args) > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(args, " ")))
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	health, _, probeErr := daemon.Probe(ctx, home)
	running := probeErr == nil && health != nil
	if probeErr != nil && !errors.Is(probeErr, daemon.ErrNotRunning) {
		return probeErr
	}
	if jsonMode {
		out := map[string]any{"running": running}
		if running {
			out["pid"] = health.PID
			out["addr"] = health.Addr
			out["version"] = health.Version
		}
		return foundation.WriteJSON(ioCfg.Stdout, out)
	}
	if !running {
		_, err = fmt.Fprintln(ioCfg.Stdout, "tea-ai daemon: stopped")
		return err
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "tea-ai daemon: running (pid=%d, addr=http://%s, version=%s)\n", health.PID, health.Addr, health.Version)
	return err
}

func runCooldown(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	const usage = "tea-ai cooldown reset [--provider P] [--key K] [--model M] [--json]"
	const examples = "  tea-ai cooldown reset\n  tea-ai cooldown reset --provider deepseek"
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: "+usage).
			WithHint("Run `tea-ai cooldown --help` for usage.")
	}
	if isHelpArg(args[0]) {
		return printSubcommandHelp(ioCfg.Stdout, usage, nil, examples)
	}
	if args[0] != "reset" {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: "+usage)
	}
	fs := flag.NewFlagSet("cooldown reset", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "", "filter by provider ID")
	keyID := fs.String("key", "", "filter by key slot ID")
	model := fs.String("model", "", "filter by upstream model ID")
	if shown, err := parseFlagSet(fs, args[1:], usage, examples, ioCfg.Stdout); err != nil || shown {
		return err
	}
	if fs.NArg() > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cleared, err := daemon.ResetCooldown(ctx, home, strings.TrimSpace(*provider), strings.TrimSpace(*keyID), strings.TrimSpace(*model))
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"cleared": cleared})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Cleared %d active cooldown entries\n", cleared)
	return err
}
