package daemon

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	metaFileName = "daemon.json"
	lockFileName = "daemon.lock"
)

var (
	ErrAlreadyRunning = errors.New("tea-ai daemon is already running")
	ErrNotRunning     = errors.New("tea-ai daemon is not running")
)

// Meta stores the live daemon coordinates and bearer token in 0600 daemon.json.
type Meta struct {
	PID       int       `json:"pid"`
	Addr      string    `json:"addr"`
	Token     string    `json:"token"`
	Version   string    `json:"version"`
	StartedAt time.Time `json:"started_at"`
}

// HealthStatus is the sanitized response returned by GET /_internal/health.
type HealthStatus struct {
	Status    string    `json:"status"`
	PID       int       `json:"pid"`
	Addr      string    `json:"addr"`
	Version   string    `json:"version"`
	SafeMode  bool      `json:"safe_mode,omitempty"`
	CanMutate bool      `json:"can_mutate"`
	StartedAt time.Time `json:"started_at"`
}

// BootstrapFrame carries encrypted-file unlock credentials strictly via stdin
// pipe to detached child daemons (never argv or child env).
type BootstrapFrame struct {
	Passphrase string `json:"passphrase,omitempty"`
}

func MetaPath(homeDir string) string { return filepath.Join(homeDir, metaFileName) }
func LockPath(homeDir string) string { return filepath.Join(homeDir, lockFileName) }

// IsLoopbackListenAddr validates that addr is host:port targeting loopback only.
func IsLoopbackListenAddr(addr string) bool {
	return foundation.IsLoopbackAddr(addr)
}

// ReadMeta loads daemon.json without acquiring daemon.lock (read-only probe).
func ReadMeta(homeDir string) (*Meta, error) {
	p := MetaPath(homeDir)
	if err := paths.RefuseSymlink(p); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotRunning
		}
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(raw, &m); err != nil || m.Addr == "" || m.Token == "" {
		return nil, ErrNotRunning
	}
	if !IsLoopbackListenAddr(m.Addr) {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, "refusing non-loopback address in daemon.json")
	}
	return &m, nil
}

func writeMeta(homeDir string, m Meta) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return paths.AtomicWriteFile(MetaPath(homeDir), append(raw, '\n'), 0o600)
}

func removeMeta(homeDir string) {
	p := MetaPath(homeDir)
	if err := paths.RefuseSymlink(p); err == nil {
		_ = os.Remove(p)
	}
}

func baseURLFromAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Sprintf("http://%s", addr)
	}
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return fmt.Sprintf("http://[%s]:%s", host, port)
	}
	return fmt.Sprintf("http://%s:%s", host, port)
}

func resolveLoopbackControlListener(boundAddr string, allowRemote bool) (string, net.Listener, error) {
	if !allowRemote && IsLoopbackListenAddr(boundAddr) {
		return boundAddr, nil, nil
	}
	// Any remote-enabled server (including loopback behind Nginx/Caddy) gets a
	// dedicated ephemeral loopback control socket so local CLI auth and IP bans
	// stay strictly isolated from the reverse-proxied or public listener.
	ctrlLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	return ctrlLn.Addr().String(), ctrlLn, nil
}

func extractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) <= 7 || !strings.EqualFold(auth[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(auth[7:])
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

func spawnDetachedProcess(opts SpawnOptions) error {
	exe, err := resolveSpawnExecutable(opts.Executable)
	if err != nil {
		return err
	}
	frameBytes, err := marshalBootstrapFrame(opts.Bootstrap)
	if err != nil {
		return err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("create daemon stdin pipe: %v", err)).WithCause(err)
	}
	cmd := exec.Command(exe, buildDaemonSpawnArgs(opts)...)
	cmd.Env = paths.ScrubSensitiveEnv(os.Environ())
	cmd.Stdin = pr
	cmd.Stdout = nil
	cmd.Stderr = nil
	configureDetachedSysProcAttr(cmd)

	if err := cmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("spawn detached daemon: %v", err)).WithCause(err)
	}
	err = writeBootstrapPipe(pr, pw, frameBytes)
	_ = cmd.Process.Release()
	return err
}

func resolveSpawnExecutable(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("resolve executable: %v", err))
	}
	return exe, nil
}

func buildDaemonSpawnArgs(opts SpawnOptions) []string {
	args := []string{"__daemon", "--home", opts.HomeDir}
	if opts.ConfigPath != "" {
		args = append(args, "--config", opts.ConfigPath)
	}
	if opts.ListenAddr != "" {
		args = append(args, "--listen", opts.ListenAddr)
	}
	if opts.StoreMode != "" {
		args = append(args, "--credential-store", opts.StoreMode)
	}
	return args
}

func marshalBootstrapFrame(frame BootstrapFrame) ([]byte, error) {
	frameBytes, err := json.Marshal(frame)
	if err != nil {
		return nil, err
	}
	frameBytes = append(frameBytes, '\n')
	if len(frameBytes) > maxBootstrapFrameBytes {
		return nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryDaemon, "daemon bootstrap payload exceeds 16 KiB limit")
	}
	return frameBytes, nil
}

func writeBootstrapPipe(pr, pw *os.File, frameBytes []byte) error {
	_ = pr.Close()
	_, writeErr := pw.Write(frameBytes)
	closeErr := pw.Close()
	if writeErr != nil {
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("write daemon bootstrap frame: %v", writeErr)).WithCause(writeErr)
	}
	if closeErr != nil {
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("close daemon bootstrap pipe: %v", closeErr)).WithCause(closeErr)
	}
	return nil
}
