package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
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
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return false
	}
	clean := strings.ToLower(strings.Trim(host, "[]"))
	if clean == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(clean)
	if err != nil {
		return false
	}
	return ip.IsLoopback()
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
