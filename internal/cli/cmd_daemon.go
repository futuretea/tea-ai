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
	"path/filepath"
	"sync"
	"sync/atomic"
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
	vState := &reloadableVault{home: home, explicitPass: explicitPass, ioCfg: ioCfg}
	if err := vState.ensureReady(ctx, cfg); err != nil {
		return err
	}
	srv, err := startManagedDaemon(ctx, home, cfgPath, listenAddr, cfg, vState, ioCfg)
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

func startManagedDaemon(ctx context.Context, home, cfgPath, listenAddr string, cfg *config.Config, vState *reloadableVault, ioCfg IO) (*daemon.Server, error) {
	snap := config.NewSnapshot(cfg)
	catSvc := catalog.NewService(home, nil)
	var gw atomic.Pointer[gateway.Handler]
	watcher := daemon.StartConfigWatcher(daemon.WatcherOptions{
		Path: cfgPath,
		Apply: func(next *config.Config) error {
			if err := vState.ensureReady(context.Background(), next); err != nil {
				return err
			}
			snap.Store(next)
			if h := gw.Load(); h != nil {
				h.OnConfigReload()
			}
			return nil
		},
	})
	srv, err := daemon.Start(ctx, daemon.StartOptions{
		HomeDir: home, ListenAddr: listenAddr, Version: ioCfg.Version,
		BuildHandler: func(token string) http.Handler {
			ioCfg.Redactor.Add(token)
			h := gateway.NewHandler(gateway.Options{
				Snapshot: snap, Catalog: catSvc, AuthToken: token,
				Getenv: ioCfg.Getenv, VaultGet: vState.get, Redactor: ioCfg.Redactor,
				AffinityPath: filepath.Join(home, "affinity.json"),
			})
			gw.Store(h)
			return h
		},
		OnReload: func(context.Context) (bool, error) { return watcher.ReloadNow(true) },
		OnCooldownReset: func(provider, keyID, model string) int {
			if h := gw.Load(); h != nil {
				return h.Cooldown().Reset(provider, keyID, model)
			}
			return 0
		},
		OnShutdown: func() error {
			_ = watcher.Close()
			if h := gw.Load(); h != nil {
				return h.Close()
			}
			return nil
		},
	})
	if err != nil {
		_ = watcher.Close()
		return nil, err
	}
	return srv, nil
}

type reloadableVault struct {
	mu           sync.Mutex
	home         string
	explicitPass string
	ioCfg        IO
	opened       *vault.Vault
}

func (rv *reloadableVault) ensureReady(ctx context.Context, cfg *config.Config) error {
	if !configUsesVault(cfg) {
		return nil
	}
	rv.mu.Lock()
	defer rv.mu.Unlock()
	if rv.opened == nil {
		v, err := openVaultForCLI(ctx, rv.home, rv.explicitPass, rv.ioCfg)
		if err != nil {
			return err
		}
		rv.opened = v
	}
	for _, secretID := range collectEnabledVaultIDs(cfg) {
		sec, err := rv.opened.Get(ctx, secretID)
		if err != nil {
			return err
		}
		rv.ioCfg.Redactor.Add(sec)
	}
	return nil
}

func collectEnabledVaultIDs(cfg *config.Config) []string {
	var ids []string
	seen := make(map[string]struct{})
	for _, p := range cfg.Providers {
		if !p.IsEnabled() {
			continue
		}
		for _, k := range p.EffectiveKeys() {
			ref, err := config.ParseKeyRef(k.APIKey)
			if err != nil || ref.Kind != config.KeyRefVault {
				continue
			}
			if _, ok := seen[ref.Name]; !ok {
				seen[ref.Name] = struct{}{}
				ids = append(ids, ref.Name)
			}
		}
	}
	return ids
}

func (rv *reloadableVault) get(id string) (string, error) {
	rv.mu.Lock()
	v := rv.opened
	rv.mu.Unlock()
	if v == nil {
		return "", foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "vault is not unlocked")
	}
	sec, err := v.Get(context.Background(), id)
	if err == nil {
		rv.ioCfg.Redactor.Add(sec)
	}
	return sec, err
}

func runDaemon(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai daemon <start|stop|restart|reload|status>")
	}
	switch args[0] {
	case "start":
		return runDaemonStart(ctx, args[1:], jsonMode, ioCfg)
	case "stop":
		return runDaemonStop(ctx, jsonMode, ioCfg)
	case "restart":
		return runDaemonRestart(ctx, args[1:], jsonMode, ioCfg)
	case "reload":
		return runDaemonReload(ctx, jsonMode, ioCfg)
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
	mode, pass, err := prepareDaemonVaultBootstrap(ctx, home, cfg, ioCfg)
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

func prepareDaemonVaultBootstrap(ctx context.Context, home string, cfg *config.Config, ioCfg IO) (vault.StoreMode, string, error) {
	mode, err := vault.ResolveMode(ioCfg.Getenv)
	if err != nil {
		return "", "", err
	}
	if !configUsesVault(cfg) {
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
	// Pre-validate vault unlock before spawning detached process so wrong
	// passphrases or corrupt/missing vaults fail immediately with ExitSecurity (4).
	if _, err := openVaultForCLI(ctx, home, pass, ioCfg); err != nil {
		return "", "", err
	}
	return mode, pass, nil
}

func runDaemonReload(ctx context.Context, jsonMode bool, ioCfg IO) error {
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
