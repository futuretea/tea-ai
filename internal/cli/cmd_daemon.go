package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os/signal"
	"syscall"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
	"github.com/futuretea/tea-ai/internal/vault"
)

func runServe(ctx context.Context, args []string, ioCfg IO) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listenOverride := fs.String("listen", "", "override loopback listen address")
	if err := fs.Parse(args); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	return runServerLoop(ctx, home, cfgPath, *listenOverride, "", ioCfg, true)
}

func runDetachedDaemon(ctx context.Context, args []string, ioCfg IO) error {
	fs := flag.NewFlagSet("__daemon", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	homeFlag := fs.String("home", "", "tea-ai home directory")
	cfgFlag := fs.String("config", "", "config.yaml path")
	listenFlag := fs.String("listen", "", "loopback listen address")
	storeFlag := fs.String("credential-store", "", "credential store mode")
	if err := fs.Parse(args); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	var frame daemon.BootstrapFrame
	_ = json.NewDecoder(io.LimitReader(ioCfg.Stdin, 16*1024)).Decode(&frame)
	if frame.Passphrase != "" {
		ioCfg.Redactor.Add(frame.Passphrase)
	}
	if *storeFlag != "" {
		origGetenv := ioCfg.Getenv
		mode := *storeFlag
		ioCfg.Getenv = func(k string) string {
			if k == "TEA_AI_CREDENTIAL_STORE" {
				return mode
			}
			return origGetenv(k)
		}
	}
	home := *homeFlag
	cfgPath := *cfgFlag
	if home == "" || cfgPath == "" {
		var err error
		home, cfgPath, err = resolveHomeAndConfig(ioCfg)
		if err != nil {
			return err
		}
	}
	return runServerLoop(ctx, home, cfgPath, *listenFlag, frame.Passphrase, ioCfg, false)
}

func runServerLoop(ctx context.Context, home, cfgPath, listenOverride, explicitPass string, ioCfg IO, announce bool) error {
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return err
	}
	listenAddr := cfg.EffectiveListen()
	if listenOverride != "" {
		listenAddr = listenOverride
	}
	vaultGet, err := buildLazyVaultGetter(ctx, home, cfg, explicitPass, ioCfg)
	if err != nil {
		return err
	}
	snap := config.NewSnapshot(cfg)
	catSvc := catalog.NewService(home, nil)

	srv, err := daemon.Start(ctx, daemon.StartOptions{
		HomeDir:    home,
		ListenAddr: listenAddr,
		Version:    ioCfg.Version,
		BuildHandler: func(token string) http.Handler {
			ioCfg.Redactor.Add(token)
			return gateway.NewHandler(gateway.Options{
				Snapshot:  snap,
				Catalog:   catSvc,
				AuthToken: token,
				Getenv:    ioCfg.Getenv,
				VaultGet:  vaultGet,
				Redactor:  ioCfg.Redactor,
			})
		},
	})
	if err != nil {
		return err
	}
	if announce {
		_, _ = fmt.Fprintf(ioCfg.Stdout, "tea-ai listening on http://%s\n", srv.Meta().Addr)
	}
	sigCtx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	select {
	case <-sigCtx.Done():
		return srv.Shutdown(context.Background())
	case <-srv.Done():
		return srv.Shutdown(context.Background())
	}
}

func runDaemon(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai daemon <start|stop|restart|status>")
	}
	switch args[0] {
	case "start":
		return runDaemonStart(ctx, args[1:], jsonMode, ioCfg)
	case "stop":
		return runDaemonStop(ctx, jsonMode, ioCfg)
	case "restart":
		return runDaemonRestart(ctx, args[1:], jsonMode, ioCfg)
	case "status":
		return runDaemonStatus(ctx, jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown daemon subcommand %q", args[0]))
	}
}

func runDaemonStart(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	fs := flag.NewFlagSet("daemon start", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listenOverride := fs.String("listen", "", "override loopback listen address")
	if err := fs.Parse(args); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return err
	}
	listenAddr := cfg.EffectiveListen()
	if *listenOverride != "" {
		listenAddr = *listenOverride
	}
	if !daemon.IsLoopbackListenAddr(listenAddr) {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("refusing non-loopback listen address %q", listenAddr))
	}
	mode, pass, err := prepareDaemonVaultBootstrap(cfg, ioCfg)
	if err != nil {
		return err
	}
	health, started, err := daemon.EnsureDetached(ctx, daemon.SpawnOptions{
		HomeDir:    home,
		ConfigPath: cfgPath,
		ListenAddr: listenAddr,
		StoreMode:  string(mode),
		Bootstrap:  daemon.BootstrapFrame{Passphrase: pass},
	})
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{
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
	_, err = fmt.Fprintf(ioCfg.Stdout, "tea-ai daemon %s (pid=%d, addr=http://%s)\n", action, health.PID, health.Addr)
	return err
}

func prepareDaemonVaultBootstrap(cfg *config.Config, ioCfg IO) (vault.StoreMode, string, error) {
	mode, err := vault.ResolveMode(ioCfg.Getenv)
	if err != nil {
		return "", "", err
	}
	if mode != vault.ModeEncryptedFile || !configUsesVault(cfg) {
		return mode, "", nil
	}
	pass, err := vault.ResolvePassphrase("", ioCfg.Getenv)
	if err != nil {
		return "", "", err
	}
	ioCfg.Redactor.Add(pass)
	return mode, pass, nil
}

func runDaemonStop(ctx context.Context, jsonMode bool, ioCfg IO) error {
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
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if _, err := daemon.StopRunning(ctx, home); err != nil {
		return err
	}
	return runDaemonStart(ctx, args, jsonMode, ioCfg)
}

func runDaemonStatus(ctx context.Context, jsonMode bool, ioCfg IO) error {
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
