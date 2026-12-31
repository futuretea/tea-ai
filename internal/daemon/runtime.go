package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/redact"
	"github.com/futuretea/tea-ai/internal/store"
	"github.com/futuretea/tea-ai/internal/vault"
	"github.com/futuretea/tea-ai/internal/webui"
)

// ManagedOptions configures the full managed gateway daemon runtime host
// (store, vault resolver, catalog, gateway handler, config watcher, and web UI).
type ManagedOptions struct {
	HomeDir            string
	ConfigPath         string
	ListenAddr         string
	Version            string
	ExplicitPassphrase string
	Getenv             func(string) string
	Redactor           *redact.Registry
	Config             *config.Config
	VaultResolver      *vault.SecretResolver
}

// StartManaged boots a complete managed tea-ai runtime host, mounting the
// gateway handler, redactor secrets, and ConfigWatcher BEFORE serving HTTP so
// initial control requests never race with initialization.
func StartManaged(ctx context.Context, opts ManagedOptions) (*Server, error) {
	prep, err := prepareManagedRuntime(ctx, opts)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(store.DBPath(prep.homeDir))
	if err != nil {
		return nil, err
	}

	snap := config.NewSnapshot(prep.cfg)
	catSvc := catalog.NewService(prep.homeDir, nil)
	startOpts := StartOptions{
		HomeDir:          prep.homeDir,
		ListenAddr:       prep.listenAddr,
		Version:          opts.Version,
		AllowRemote:      prep.cfg.Server.AllowRemote,
		ManagementSecret: prep.mgmtSecret,
		SafeMode:         prep.cfg.Server.SafeMode,
		TrustedProxies:   prep.cfg.Server.TrustedProxies,
		Redactor:         prep.redactor,
	}

	owned := false
	srv, err := startWithHook(ctx, startOpts, func(s *Server) error {
		if err := mountManagedRuntime(s, prep, snap, catSvc, st); err != nil {
			return err
		}
		owned = true
		return nil
	})
	if err != nil {
		if !owned {
			_ = st.Close()
		}
		return nil, err
	}
	return srv, nil
}

type preparedRuntime struct {
	homeDir         string
	cfgPath         string
	listenAddr      string
	version         string
	bootListen      string
	bootAllowRemote bool
	cfg             *config.Config
	mgmtSecret      string
	getenv          func(string) string
	redactor        *redact.Registry
	resolver        *vault.SecretResolver
}

func prepareManagedRuntime(ctx context.Context, opts ManagedOptions) (preparedRuntime, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	redactor := opts.Redactor
	if redactor == nil {
		redactor = redact.NewRegistry()
	}
	cfgPath := opts.ConfigPath
	if cfgPath == "" {
		cfgPath = paths.ConfigPath(opts.HomeDir, getenv)
	}
	cfg := opts.Config
	if cfg == nil {
		var err error
		cfg, err = loadOrDefaultConfig(cfgPath)
		if err != nil {
			return preparedRuntime{}, err
		}
	}
	listenAddr := strings.TrimSpace(opts.ListenAddr)
	if listenAddr == "" {
		listenAddr = cfg.EffectiveListen()
	}
	resolver := opts.VaultResolver
	if resolver == nil {
		resolver = vault.NewSecretResolver(vault.ResolverOptions{
			HomeDir:    opts.HomeDir,
			Passphrase: opts.ExplicitPassphrase,
			Getenv:     getenv,
			Redactor:   redactor,
		})
	}
	if err := resolver.EnsureReady(ctx, cfg); err != nil {
		return preparedRuntime{}, err
	}
	mgmtSecret, err := resolveOptionalManagementSecret(ctx, cfg, resolver)
	if err != nil {
		return preparedRuntime{}, err
	}
	return preparedRuntime{
		homeDir:         opts.HomeDir,
		cfgPath:         cfgPath,
		listenAddr:      listenAddr,
		version:         opts.Version,
		bootListen:      cfg.EffectiveListen(),
		bootAllowRemote: cfg.Server.AllowRemote,
		cfg:             cfg,
		mgmtSecret:      mgmtSecret,
		getenv:          getenv,
		redactor:        redactor,
		resolver:        resolver,
	}, nil
}

func mountManagedRuntime(
	s *Server,
	prep preparedRuntime,
	snap *config.Snapshot,
	catSvc *catalog.Service,
	st *store.Store,
) error {
	// Open the sole persistent RollingLogFile AFTER daemon.lock is held.
	mlog, err := openManagedLogger(prep.homeDir, prep.cfg.EffectiveLogLevel(), prep.redactor)
	if err != nil {
		return err
	}
	s.logger = mlog.logger
	pruner := startRetentionPruner(st, prep.cfg.EffectiveUsageRetentionDays(), mlog.logger)
	gw := buildManagedGateway(s, prep, snap, catSvc, st, mlog)
	reloader := &managedReloader{srv: s, gw: gw, prep: prep, snap: snap, mlog: mlog, pruner: pruner}
	watcher := startManagedWatcher(prep.cfgPath, reloader, mlog)

	wireManagedServerHooks(s, prep, gw, reloader, watcher, pruner, st, mlog)
	mlog.logger.Info("daemon started",
		"pid", s.meta.PID,
		"listen", s.listenAddr,
		"remote", s.isRemoteMode,
		"safe_mode", s.EffectiveSafeMode(),
		"version", prep.version,
		"retention_days", prep.cfg.EffectiveUsageRetentionDays(),
	)
	return nil
}

func buildManagedGateway(
	s *Server,
	prep preparedRuntime,
	snap *config.Snapshot,
	catSvc *catalog.Service,
	st *store.Store,
	mlog *managedLogger,
) *gateway.Handler {
	return gateway.NewHandler(gateway.Options{
		Snapshot:     snap,
		Catalog:      catSvc,
		Store:        st,
		AuthToken:    s.meta.Token,
		Version:      prep.version,
		SafeModeFn:   s.EffectiveSafeMode,
		Getenv:       prep.getenv,
		VaultGet:     prep.resolver.VaultGetFunc(context.Background()),
		Redactor:     prep.redactor,
		AffinityPath: filepath.Join(prep.homeDir, "affinity.json"),
		CooldownPath: filepath.Join(prep.homeDir, "cooldowns.json"),
		OnEvent:      mlog.LogGatewayEvent,
		OnAuthReject: mlog.LogGatewayReject,
	})
}

func startManagedWatcher(cfgPath string, reloader *managedReloader, mlog *managedLogger) *ConfigWatcher {
	return StartConfigWatcher(WatcherOptions{
		Path:  cfgPath,
		Apply: reloader.applyWatched,
		OnReloadSuccess: func() {
			mlog.logger.Info("config auto-reloaded", "path", cfgPath)
		},
		OnReloadError: func(reloadErr error) {
			mlog.logger.Warn("config auto-reload failed (keeping previous snapshot)", "path", cfgPath, "error", reloadErr)
		},
	})
}

func wireManagedServerHooks(
	s *Server,
	prep preparedRuntime,
	gw *gateway.Handler,
	reloader *managedReloader,
	watcher *ConfigWatcher,
	pruner *retentionPruner,
	st *store.Store,
	mlog *managedLogger,
) {
	s.httpSrv.Handler = s.buildRootHandler(gw, webui.NewHandler())
	s.onReload = func(context.Context) (bool, error) { return watcher.ReloadNow(true) }
	s.onCooldownReset = gw.ResetCooldown
	s.onConfigRead = func(context.Context) ([]byte, string, error) { return config.ReadRawWithETag(prep.cfgPath) }
	s.onConfigWrite = func(reqCtx context.Context, ifMatch string, rawYAML []byte) (string, error) {
		return reloader.saveRawCAS(reqCtx, watcher, ifMatch, rawYAML)
	}
	s.onControlStatus = gw.ServeControlStatus
	s.onControlUsage = gw.ServeControlUsage
	s.onControlEvents = gw.ServeControlEvents
	s.onBeforeShutdown = func() {
		gw.CloseEvents()
		pruner.StopAsync()
	}
	s.onShutdown = func() error {
		watchErr := watcher.Close()
		pruner.Wait()
		gwErr := gw.Close()
		stErr := st.Close()
		mlog.logger.Info("daemon stopped", "pid", s.meta.PID, "listen", s.listenAddr)
		logErr := mlog.Close()
		return errors.Join(watchErr, gwErr, stErr, logErr)
	}
}

type managedReloader struct {
	srv    *Server
	gw     *gateway.Handler
	prep   preparedRuntime
	snap   *config.Snapshot
	mlog   *managedLogger
	pruner *retentionPruner
}

func (r *managedReloader) validate(ctx context.Context, candidate *config.Config) (string, error) {
	if err := validateReloadTopology(candidate, r.prep.bootListen, r.prep.bootAllowRemote); err != nil {
		return "", err
	}
	if err := r.prep.resolver.EnsureReady(ctx, candidate); err != nil {
		return "", err
	}
	return resolveOptionalManagementSecret(ctx, candidate, r.prep.resolver)
}

func (r *managedReloader) apply(next *config.Config, nextMgmt string) error {
	if _, err := r.srv.UpdateManagementConfig(nextMgmt, next.Server.SafeMode, next.Server.TrustedProxies); err != nil {
		return err
	}
	r.mlog.SetLevel(next.EffectiveLogLevel())
	r.pruner.SetRetentionDays(next.EffectiveUsageRetentionDays())
	r.snap.Store(next)
	r.gw.OnConfigReload()
	return nil
}

func (r *managedReloader) applyWatched(next *config.Config) error {
	nextMgmt, err := r.validate(context.Background(), next)
	if err != nil {
		return err
	}
	return r.apply(next, nextMgmt)
}

func (r *managedReloader) saveRawCAS(ctx context.Context, watcher *ConfigWatcher, ifMatch string, rawYAML []byte) (string, error) {
	var nextMgmt string
	var applyErr error
	etag, err := watcher.SaveRawCAS(ifMatch, rawYAML, func(candidate *config.Config) error {
		var err error
		nextMgmt, err = r.validate(ctx, candidate)
		return err
	}, func(next *config.Config) {
		applyErr = r.apply(next, nextMgmt)
	})
	if err != nil {
		return "", err
	}
	if applyErr != nil {
		return "", applyErr
	}
	return etag, nil
}

func validateReloadTopology(next *config.Config, bootListen string, bootAllowRemote bool) error {
	if next.Server.AllowRemote != bootAllowRemote {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "changing server.allow_remote requires `tea-ai daemon restart`")
	}
	if next.EffectiveListen() != bootListen {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "changing server.listen requires `tea-ai daemon restart`")
	}
	return nil
}

func resolveOptionalManagementSecret(ctx context.Context, cfg *config.Config, resolver *vault.SecretResolver) (string, error) {
	if cfg == nil || cfg.Server.ManagementSecret == "" {
		return "", nil
	}
	secret, err := resolver.ResolveKeyRef(ctx, cfg.Server.ManagementSecret)
	if err != nil {
		return "", err
	}
	if err := ValidateManagementSecret(secret); err != nil {
		return "", err
	}
	return secret, nil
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
