package daemon

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/redact"
)

const (
	defaultShutdownTimeout = 10 * time.Second
	readHeaderTimeout      = 10 * time.Second
	idleTimeout            = 120 * time.Second
)

type StartOptions struct {
	HomeDir         string
	ListenAddr      string
	Version         string
	AuthToken       string
	BuildHandler    func(token string) http.Handler
	OnReload        func(ctx context.Context) (bool, error)
	OnCooldownReset func(provider, keyID, model string) int
	OnShutdown      func() error
	ShutdownTimeout time.Duration
}

// Server owns the single-instance loopback HTTP lifecycle shared by both
// foreground `serve` and background `daemon start`.
type Server struct {
	homeDir         string
	meta            Meta
	tokenHash       [32]byte
	lock            *paths.FileLock
	listener        net.Listener
	httpSrv         *http.Server
	shutdownTimeout time.Duration
	onReload        func(ctx context.Context) (bool, error)
	onCooldownReset func(provider, keyID, model string) int
	onShutdown      func() error

	rootCancel context.CancelFunc
	serveDone  chan struct{}
	stopped    chan struct{}
	stopOnce   sync.Once
	stopErr    error
}

// Start enforces loopback-only binding, acquires daemon.lock, binds TCP BEFORE
// publishing 0600 daemon.json, and begins serving requests.
func Start(ctx context.Context, opts StartOptions) (*Server, error) {
	if !IsLoopbackListenAddr(opts.ListenAddr) {
		return nil, foundation.NewError(
			foundation.ExitSecurity,
			foundation.CategorySecurity,
			fmt.Sprintf("refusing non-loopback listen address %q in loopback-only mode", opts.ListenAddr),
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
	meta := Meta{
		PID:       os.Getpid(),
		Addr:      ln.Addr().String(),
		Token:     token,
		Version:   opts.Version,
		StartedAt: time.Now().UTC(),
	}
	if err := writeMeta(opts.HomeDir, meta); err != nil {
		_ = ln.Close()
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("write daemon.json: %v", err)).WithCause(err)
	}

	s := newRunningServer(ctx, opts, lock, ln, meta)
	go s.serveLoop()
	return s, nil
}

func newRunningServer(ctx context.Context, opts StartOptions, lock *paths.FileLock, ln net.Listener, meta Meta) *Server {
	rootCtx, cancel := context.WithCancel(ctx)
	timeout := opts.ShutdownTimeout
	if timeout <= 0 {
		timeout = defaultShutdownTimeout
	}
	s := &Server{
		homeDir:         opts.HomeDir,
		meta:            meta,
		tokenHash:       sha256.Sum256([]byte(meta.Token)),
		lock:            lock,
		listener:        ln,
		shutdownTimeout: timeout,
		onReload:        opts.OnReload,
		onCooldownReset: opts.OnCooldownReset,
		onShutdown:      opts.OnShutdown,
		rootCancel:      cancel,
		serveDone:       make(chan struct{}),
		stopped:         make(chan struct{}),
	}
	var gwHandler http.Handler
	if opts.BuildHandler != nil {
		gwHandler = opts.BuildHandler(meta.Token)
	}
	// Intentionally omit WriteTimeout so long-running SSE streams are never severed.
	s.httpSrv = &http.Server{
		Handler:           s.buildRootHandler(gwHandler),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		BaseContext:       func(net.Listener) context.Context { return rootCtx },
	}
	return s
}

func (s *Server) Meta() Meta { return s.meta }

// Done closes only AFTER Shutdown has finished draining active requests,
// removing daemon.json, and unlocking daemon.lock.
func (s *Server) Done() <-chan struct{} { return s.stopped }

func (s *Server) serveLoop() {
	defer close(s.serveDone)
	err := s.httpSrv.Serve(s.listener)
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		go func() { _ = s.Shutdown(context.Background()) }()
	}
}

// Shutdown drains active HTTP/SSE requests (force-closing remaining connections
// on timeout), removes daemon.json, unlocks daemon.lock, and finally closes Done().
func (s *Server) Shutdown(ctx context.Context) error {
	s.stopOnce.Do(func() {
		defer close(s.stopped)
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
			_ = s.onShutdown()
		}
		removeMeta(s.homeDir)
		_ = s.lock.Unlock()
		s.stopErr = err
	})
	return s.stopErr
}

func (s *Server) buildRootHandler(gw http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_internal/health", s.handleHealth)
	mux.HandleFunc("POST /_internal/shutdown", s.handleShutdown)
	mux.HandleFunc("POST /_internal/reload", s.handleReload)
	mux.HandleFunc("POST /_internal/cooldown/reset", s.handleCooldownReset)
	if gw != nil {
		mux.Handle("/", gw)
	}
	return mux
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeBearer(r) {
		writeStatusJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	writeStatusJSON(w, http.StatusOK, HealthStatus{
		Status:    "ok",
		PID:       s.meta.PID,
		Addr:      s.meta.Addr,
		Version:   s.meta.Version,
		StartedAt: s.meta.StartedAt,
	})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeBearer(r) {
		writeStatusJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	writeStatusJSON(w, http.StatusAccepted, map[string]string{"status": "stopping"})
	go func() {
		_ = s.Shutdown(context.Background())
	}()
}

func (s *Server) handleReload(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeBearer(r) {
		writeStatusJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if s.onReload == nil {
		writeStatusJSON(w, http.StatusOK, map[string]any{"reloaded": false})
		return
	}
	changed, err := s.onReload(r.Context())
	if err != nil {
		writeStatusJSON(w, http.StatusBadRequest, map[string]string{"error": redact.Text(err.Error())})
		return
	}
	writeStatusJSON(w, http.StatusOK, map[string]any{"reloaded": changed})
}

func (s *Server) handleCooldownReset(w http.ResponseWriter, r *http.Request) {
	if !s.authorizeBearer(r) {
		writeStatusJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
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

func (s *Server) authorizeBearer(r *http.Request) bool {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) <= 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return false
	}
	tok := strings.TrimSpace(auth[7:])
	if tok == "" {
		return false
	}
	sum := sha256.Sum256([]byte(tok))
	return subtle.ConstantTimeCompare(sum[:], s.tokenHash[:]) == 1
}

func resolveOrGenerateToken(explicit string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed, nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", foundation.NewError(foundation.ExitInternal, foundation.CategoryDaemon, fmt.Sprintf("generate daemon token: %v", err))
	}
	return hex.EncodeToString(buf), nil
}

func writeStatusJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
