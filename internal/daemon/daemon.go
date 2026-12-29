package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/redact"
)

const (
	defaultShutdownTimeout = 10 * time.Second
	readHeaderTimeout      = 10 * time.Second
	idleTimeout            = 120 * time.Second
)

type StartOptions struct {
	HomeDir          string
	ListenAddr       string
	Version          string
	AuthToken        string
	AllowRemote      bool
	ManagementSecret string
	SafeMode         bool
	TrustedProxies   []string
	Redactor         *redact.Registry
	Now              func() time.Time
	BuildHandler     func(token string) http.Handler
	WebUIHandler     http.Handler
	OnReload         func(ctx context.Context) (bool, error)
	OnCooldownReset  func(provider, keyID, model string) int
	OnConfigRead     func(ctx context.Context) ([]byte, string, error)
	OnConfigWrite    func(ctx context.Context, ifMatch string, rawYAML []byte) (string, error)
	OnBeforeShutdown func()
	OnShutdown       func() error
	ShutdownTimeout  time.Duration
}

// Server owns the single-instance HTTP lifecycle shared by both foreground
// `serve` and background `daemon start` (loopback-only unless AllowRemote is set).
type Server struct {
	homeDir          string
	meta             Meta
	listenAddr       string
	ctrlAddr         string
	tokenHash        [32]byte
	mgmtMu           sync.RWMutex
	mgmtHash         [32]byte
	hasMgmtSecret    bool
	effectiveSafe    bool
	trustedProxies   []netip.Prefix
	isRemoteMode     bool
	ipBan            *IPBanTracker
	ctrlIPBan        *IPBanTracker
	redactor         *redact.Registry
	lock             *paths.FileLock
	listener         net.Listener
	ctrlListener     net.Listener
	httpSrv          *http.Server
	shutdownTimeout  time.Duration
	onReload         func(ctx context.Context) (bool, error)
	onCooldownReset  func(provider, keyID, model string) int
	onConfigRead     func(ctx context.Context) ([]byte, string, error)
	onConfigWrite    func(ctx context.Context, ifMatch string, rawYAML []byte) (string, error)
	onBeforeShutdown func()
	onShutdown       func() error

	rootCancel context.CancelFunc
	serveDone  chan struct{}
	stopped    chan struct{}
	stopOnce   sync.Once
	stopErr    error
}

// Start enforces loopback-only binding unless AllowRemote is explicitly opted in,
// acquires daemon.lock, binds TCP BEFORE publishing 0600 daemon.json, and serves.
func Start(ctx context.Context, opts StartOptions) (*Server, error) {
	if !IsLoopbackListenAddr(opts.ListenAddr) && !opts.AllowRemote {
		return nil, foundation.NewError(
			foundation.ExitSecurity,
			foundation.CategorySecurity,
			fmt.Sprintf("refusing non-loopback listen address %q without allow_remote: true", opts.ListenAddr),
		)
	}
	if err := paths.EnsurePrivateDir(opts.HomeDir); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryDaemon, err.Error()).WithCause(err)
	}
	lock, err := paths.AcquireFileLock(LockPath(opts.HomeDir), true)
	if err != nil {
		if errors.Is(err, paths.ErrLockHeld) {
			return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, ErrAlreadyRunning.Error()).WithCause(ErrAlreadyRunning)
		}
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("acquire daemon lock: %v", err)).WithCause(err)
	}

	srv, err := startLocked(ctx, opts, lock)
	if err != nil {
		_ = lock.Unlock()
		return nil, err
	}
	return srv, nil
}

func startLocked(ctx context.Context, opts StartOptions, lock *paths.FileLock) (*Server, error) {
	token, err := resolveOrGenerateToken(opts.AuthToken)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", opts.ListenAddr)
	if err != nil {
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("listen %s: %v", opts.ListenAddr, err)).WithCause(err)
	}
	ctrlAddr, ctrlLn, err := resolveLoopbackControlListener(ln.Addr().String(), opts.AllowRemote)
	if err != nil {
		_ = ln.Close()
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("listen local control port: %v", err)).WithCause(err)
	}
	meta := Meta{
		PID:       os.Getpid(),
		Addr:      ctrlAddr,
		Token:     token,
		Version:   opts.Version,
		StartedAt: time.Now().UTC(),
	}
	if err := writeMeta(opts.HomeDir, meta); err != nil {
		_ = ln.Close()
		if ctrlLn != nil {
			_ = ctrlLn.Close()
		}
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("write daemon.json: %v", err)).WithCause(err)
	}

	s := newRunningServer(ctx, opts, lock, ln, ctrlLn, meta)
	go s.serveLoop()
	return s, nil
}

func newRunningServer(ctx context.Context, opts StartOptions, lock *paths.FileLock, ln, ctrlLn net.Listener, meta Meta) *Server {
	rootCtx, cancel := context.WithCancel(ctx)
	timeout := opts.ShutdownTimeout
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}
	isRemote := opts.AllowRemote || !IsLoopbackListenAddr(opts.ListenAddr)
	mgmtSecret := strings.TrimSpace(opts.ManagementSecret)
	effectiveSafe := opts.SafeMode || (isRemote && mgmtSecret == "")
	var ctrlAddr string
	if ctrlLn != nil {
		ctrlAddr = ctrlLn.Addr().String()
	}
	s := &Server{
		homeDir:          opts.HomeDir,
		meta:             meta,
		listenAddr:       ln.Addr().String(),
		ctrlAddr:         ctrlAddr,
		tokenHash:        sha256.Sum256([]byte(meta.Token)),
		hasMgmtSecret:    mgmtSecret != "",
		effectiveSafe:    effectiveSafe,
		trustedProxies:   parseTrustedProxies(opts.TrustedProxies),
		isRemoteMode:     isRemote,
		ipBan:            NewIPBanTracker(opts.Now),
		ctrlIPBan:        NewIPBanTracker(opts.Now),
		redactor:         opts.Redactor,
		lock:             lock,
		listener:         ln,
		ctrlListener:     ctrlLn,
		shutdownTimeout:  timeout,
		onReload:         opts.OnReload,
		onCooldownReset:  opts.OnCooldownReset,
		onConfigRead:     opts.OnConfigRead,
		onConfigWrite:    opts.OnConfigWrite,
		onBeforeShutdown: opts.OnBeforeShutdown,
		onShutdown:       opts.OnShutdown,
		rootCancel:       cancel,
		serveDone:        make(chan struct{}),
		stopped:          make(chan struct{}),
	}
	if mgmtSecret != "" {
		s.mgmtHash = sha256.Sum256([]byte(mgmtSecret))
	}
	var gwHandler http.Handler
	if opts.BuildHandler != nil {
		gwHandler = opts.BuildHandler(meta.Token)
	}
	// Intentionally omit WriteTimeout so long-running SSE streams are never severed.
	s.httpSrv = &http.Server{
		Handler:           s.buildRootHandler(gwHandler, opts.WebUIHandler),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		BaseContext:       func(net.Listener) context.Context { return rootCtx },
	}
	return s
}

func (s *Server) Meta() Meta         { return s.meta }
func (s *Server) ListenAddr() string { return s.listenAddr }

// UpdateManagementConfig atomically rotates management secret, safe mode,
// and optional trusted_proxies CIDRs on config reload.
func (s *Server) UpdateManagementConfig(mgmtSecret string, safeMode bool, trustedProxies ...[]string) bool {
	s.mgmtMu.Lock()
	defer s.mgmtMu.Unlock()
	trimmed := strings.TrimSpace(mgmtSecret)
	if trimmed != "" {
		s.mgmtHash = sha256.Sum256([]byte(trimmed))
		s.hasMgmtSecret = true
	} else {
		s.mgmtHash = [32]byte{}
		s.hasMgmtSecret = false
	}
	if len(trustedProxies) > 0 {
		s.trustedProxies = parseTrustedProxies(trustedProxies[0])
	}
	s.effectiveSafe = safeMode || (s.isRemoteMode && !s.hasMgmtSecret)
	return s.effectiveSafe
}

// Done closes only AFTER Shutdown has finished draining active requests,
// removing daemon.json, and unlocking daemon.lock.
func (s *Server) Done() <-chan struct{} { return s.stopped }

func (s *Server) serveLoop() {
	defer close(s.serveDone)
	var ctrlWG sync.WaitGroup
	if s.ctrlListener != nil {
		ctrlWG.Add(1)
		go func() {
			defer ctrlWG.Done()
			_ = s.httpSrv.Serve(s.ctrlListener)
		}()
	}
	err := s.httpSrv.Serve(s.listener)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		if s.ctrlListener != nil {
			_ = s.ctrlListener.Close()
		}
		go func() { _ = s.Shutdown(context.Background()) }()
	}
	ctrlWG.Wait()
}

// Shutdown notifies pre-drain hooks (closing long-lived telemetry SSE), drains
// active HTTP/LLM requests, removes daemon.json, unlocks daemon.lock, and closes Done().
func (s *Server) Shutdown(ctx context.Context) error {
	s.stopOnce.Do(func() {
		defer close(s.stopped)
		if s.onBeforeShutdown != nil {
			s.onBeforeShutdown()
		}
		drainCtx := ctx
		var cancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			drainCtx, cancel = context.WithTimeout(ctx, s.shutdownTimeout)
			defer cancel()
		}
		err := s.httpSrv.Shutdown(drainCtx)
		if err != nil {
			_ = s.httpSrv.Close()
		}
		s.rootCancel()
		<-s.serveDone
		if s.onShutdown != nil {
			err = errors.Join(err, s.onShutdown())
		}
		removeMeta(s.homeDir)
		_ = s.lock.Unlock()
		s.stopErr = err
	})
	return s.stopErr
}

func (s *Server) buildRootHandler(gw, ui http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_internal/health", s.handleHealth)
	mux.HandleFunc("POST /_internal/shutdown", s.handleShutdown)
	mux.HandleFunc("POST /_internal/reload", s.handleReload)
	mux.HandleFunc("POST /_internal/cooldown/reset", s.handleCooldownReset)
	mux.HandleFunc("GET /_internal/config", s.handleConfigGet)
	mux.HandleFunc("PUT /_internal/config", s.handleConfigPut)
	if ui != nil {
		mux.HandleFunc("GET /ui", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/ui/", http.StatusTemporaryRedirect)
		})
		mux.Handle("/ui/", http.StripPrefix("/ui/", ui))
	}
	if gw != nil {
		mux.Handle("/", s.wrapGatewayChannel(gw))
	}
	return mux
}

func (s *Server) wrapGatewayChannel(gw http.Handler) http.Handler {
	if s.ctrlAddr == "" {
		return gw
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := gateway.WithRemoteChannel(r.Context())
		if isDedicatedControlConn(r, s.ctrlAddr) {
			ctx = gateway.WithLocalDaemonChannel(r.Context())
		}
		gw.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagement(w, r, false) {
		return
	}
	s.mgmtMu.RLock()
	safeMode := s.effectiveSafe
	s.mgmtMu.RUnlock()
	writeStatusJSON(w, http.StatusOK, HealthStatus{
		Status:    "ok",
		PID:       s.meta.PID,
		Addr:      s.meta.Addr,
		Version:   s.meta.Version,
		SafeMode:  safeMode,
		StartedAt: s.meta.StartedAt,
	})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagement(w, r, true) {
		return
	}
	writeStatusJSON(w, http.StatusAccepted, map[string]string{"status": "stopping"})
	go func() {
		_ = s.Shutdown(context.Background())
	}()
}

func (s *Server) cleanError(err error) string {
	if err == nil {
		return ""
	}
	if s.redactor != nil {
		return s.redactor.Text(err.Error())
	}
	return redact.Text(err.Error())
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagement(w, r, true) {
		return
	}
	if s.onReload == nil {
		writeStatusJSON(w, http.StatusOK, map[string]any{"reloaded": false})
		return
	}
	changed, err := s.onReload(r.Context())
	if err != nil {
		writeStatusJSON(w, http.StatusBadRequest, map[string]string{"error": s.cleanError(err)})
		return
	}
	writeStatusJSON(w, http.StatusOK, map[string]any{"reloaded": changed})
}

func (s *Server) handleCooldownReset(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeManagement(w, r, true) {
		return
	}
	var payload struct {
		Provider string `json:"provider"`
		KeyID    string `json:"key_id"`
		Model    string `json:"model"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&payload); err != nil && !errors.Is(err, io.EOF) {
			writeStatusJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON request body"})
			return
		}
	}
	cleared := 0
	if s.onCooldownReset != nil {
		cleared = s.onCooldownReset(
			strings.TrimSpace(payload.Provider),
			strings.TrimSpace(payload.KeyID),
			strings.TrimSpace(payload.Model),
		)
	}
	writeStatusJSON(w, http.StatusOK, map[string]any{"cleared": cleared})
}
