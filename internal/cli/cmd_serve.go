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
	"github.com/futuretea/tea-ai/internal/store"
	"github.com/futuretea/tea-ai/internal/vault"
	"github.com/futuretea/tea-ai/internal/webui"
)

func runServe(ctx context.Context, args []string, ioCfg IO) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listenOverride := fs.String("listen", "", "override listen address")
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
	listenFlag := fs.String("listen", "", "listen address")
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
	home, cfgPath := *homeFlag, *cfgFlag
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
	if err := catalog.ValidateEffectiveProviders(cfg); err != nil {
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
		_, _ = fmt.Fprintf(ioCfg.Stdout, "tea-ai listening on http://%s\n", srv.ListenAddr())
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
	st, err := store.Open(filepath.Join(home, "usage.db"))
	if err != nil {
		return nil, err
	}
	mgmtSecret, err := resolveOptionalManagementSecret(cfg, vState, ioCfg)
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	snap := config.NewSnapshot(cfg)
	catSvc := catalog.NewService(home, nil)
	var gw atomic.Pointer[gateway.Handler]
	var srvRef atomic.Pointer[daemon.Server]
	srvReady := make(chan struct{})
	bootListen := cfg.EffectiveListen()
	bootAllowRemote := cfg.Server.AllowRemote
	watcher := startDaemonConfigWatcher(cfgPath, bootListen, bootAllowRemote, snap, vState, ioCfg, &gw, &srvRef, srvReady)
	effectiveSafe := cfg.Server.SafeMode || ((cfg.Server.AllowRemote || !daemon.IsLoopbackListenAddr(listenAddr)) && mgmtSecret == "")

	srv, err := daemon.Start(ctx, buildDaemonStartOptions(home, cfgPath, listenAddr, bootListen, bootAllowRemote, cfg, mgmtSecret, effectiveSafe, snap, catSvc, st, vState, watcher, ioCfg, &gw, &srvRef, srvReady))
	if err != nil {
		close(srvReady)
		_ = watcher.Close()
		_ = st.Close()
		return nil, err
	}
	srvRef.Store(srv)
	close(srvReady)
	return srv, nil
}

func buildDaemonStartOptions(
	home, cfgPath, listenAddr, bootListen string,
	bootAllowRemote bool,
	cfg *config.Config,
	mgmtSecret string,
	effectiveSafe bool,
	snap *config.Snapshot,
	catSvc *catalog.Service,
	st *store.Store,
	vState *reloadableVault,
	watcher *daemon.ConfigWatcher,
	ioCfg IO,
	gw *atomic.Pointer[gateway.Handler],
	srvRef *atomic.Pointer[daemon.Server],
	srvReady <-chan struct{},
) daemon.StartOptions {
	return daemon.StartOptions{
		HomeDir: home, ListenAddr: listenAddr, Version: ioCfg.Version,
		AllowRemote: cfg.Server.AllowRemote, ManagementSecret: mgmtSecret, SafeMode: cfg.Server.SafeMode,
		TrustedProxies: cfg.Server.TrustedProxies,
		Redactor:       ioCfg.Redactor,
		WebUIHandler:   webui.NewHandler(),
		BuildHandler: func(token string) http.Handler {
			ioCfg.Redactor.Add(token)
			h := gateway.NewHandler(gateway.Options{
				Snapshot: snap, Catalog: catSvc, Store: st, AuthToken: token,
				Version: ioCfg.Version, SafeMode: effectiveSafe,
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
		OnConfigRead: func(context.Context) ([]byte, string, error) { return config.ReadRawWithETag(cfgPath) },
		OnConfigWrite: func(reqCtx context.Context, ifMatch string, rawYAML []byte) (string, error) {
			return handleManagedConfigWrite(reqCtx, watcher, bootListen, bootAllowRemote, ifMatch, rawYAML, snap, vState, ioCfg, gw, srvRef, srvReady)
		},
		OnBeforeShutdown: func() {
			if h := gw.Load(); h != nil {
				h.CloseEvents()
			}
		},
		OnShutdown: func() error {
			var gwErr error
			if h := gw.Load(); h != nil {
				gwErr = h.Close()
			}
			return errors.Join(watcher.Close(), gwErr, st.Close())
		},
	}
}

func validateReloadTopology(next *config.Config, bootListen string, bootAllowRemote bool) error {
	if next.Server.AllowRemote != bootAllowRemote {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "changing server.allow_remote requires `tea-ai daemon restart`")
	}
	if next.EffectiveListen() != bootListen {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "changing server.listen requires `tea-ai daemon restart`")
	}
	return catalog.ValidateEffectiveProviders(next)
}

func handleManagedConfigWrite(
	ctx context.Context,
	watcher *daemon.ConfigWatcher,
	bootListen string,
	bootAllowRemote bool,
	ifMatch string,
	rawYAML []byte,
	snap *config.Snapshot,
	vState *reloadableVault,
	ioCfg IO,
	gw *atomic.Pointer[gateway.Handler],
	srvRef *atomic.Pointer[daemon.Server],
	srvReady <-chan struct{},
) (string, error) {
	var nextMgmt string
	return watcher.SaveRawCAS(ifMatch, rawYAML, func(candidate *config.Config) error {
		if err := validateReloadTopology(candidate, bootListen, bootAllowRemote); err != nil {
			return err
		}
		if err := vState.ensureReady(ctx, candidate); err != nil {
			return err
		}
		var err error
		nextMgmt, err = resolveOptionalManagementSecret(candidate, vState, ioCfg)
		return err
	}, func(next *config.Config) {
		applyRuntimeConfig(next, nextMgmt, snap, gw, srvRef, srvReady)
	})
}

func applyRuntimeConfig(
	next *config.Config,
	nextMgmt string,
	snap *config.Snapshot,
	gw *atomic.Pointer[gateway.Handler],
	srvRef *atomic.Pointer[daemon.Server],
	srvReady <-chan struct{},
) {
	<-srvReady
	snap.Store(next)
	if s := srvRef.Load(); s != nil {
		safe := s.UpdateManagementConfig(nextMgmt, next.Server.SafeMode, next.Server.TrustedProxies)
		if h := gw.Load(); h != nil {
			h.SetSafeMode(safe)
		}
	}
	if h := gw.Load(); h != nil {
		h.OnConfigReload()
	}
}

func startDaemonConfigWatcher(
	cfgPath, bootListen string,
	bootAllowRemote bool,
	snap *config.Snapshot,
	vState *reloadableVault,
	ioCfg IO,
	gw *atomic.Pointer[gateway.Handler],
	srvRef *atomic.Pointer[daemon.Server],
	srvReady <-chan struct{},
) *daemon.ConfigWatcher {
	return daemon.StartConfigWatcher(daemon.WatcherOptions{
		Path: cfgPath,
		Apply: func(next *config.Config) error {
			if err := validateReloadTopology(next, bootListen, bootAllowRemote); err != nil {
				return err
			}
			if err := vState.ensureReady(context.Background(), next); err != nil {
				return err
			}
			nextMgmt, err := resolveOptionalManagementSecret(next, vState, ioCfg)
			if err != nil {
				return err
			}
			applyRuntimeConfig(next, nextMgmt, snap, gw, srvRef, srvReady)
			return nil
		},
	})
}

func resolveOptionalManagementSecret(cfg *config.Config, vState *reloadableVault, ioCfg IO) (string, error) {
	if cfg == nil || cfg.Server.ManagementSecret == "" {
		return "", nil
	}
	sec, err := config.ResolveKeyRef(cfg.Server.ManagementSecret, ioCfg.Getenv, vState.get)
	if err != nil {
		return "", err
	}
	ioCfg.Redactor.Add(sec)
	return sec, nil
}

type reloadableVault struct {
	mu           sync.Mutex
	home         string
	explicitPass string
	ioCfg        IO
	opened       *vault.Vault
}

func (rv *reloadableVault) ensureReady(ctx context.Context, cfg *config.Config) error {
	registerConfigEnvSecrets(cfg, rv.ioCfg)
	if !configUsesVault(cfg) {
		return nil
	}
	rv.mu.Lock()
	defer rv.mu.Unlock()
	if rv.opened == nil {
		v, err := openVaultReadOnlyForCLI(ctx, rv.home, rv.explicitPass, rv.ioCfg)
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

func collectEnabledVaultIDs(cfg *config.Config) []string {
	var ids []string
	seen := make(map[string]struct{})
	if ref, err := config.ParseKeyRef(cfg.Server.ManagementSecret); err == nil && ref.Kind == config.KeyRefVault {
		seen[ref.Name] = struct{}{}
		ids = append(ids, ref.Name)
	}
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
