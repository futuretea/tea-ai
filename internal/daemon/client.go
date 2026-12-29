package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	probeTimeout            = 2 * time.Second
	startWaitBudget         = 4 * time.Second
	maxControlResponseBytes = 4 << 20
	maxBootstrapFrameBytes  = 16 << 10
)

// Probe checks whether a live daemon is serving for homeDir using daemon.json
// and GET /_internal/health without acquiring daemon.lock.
func Probe(ctx context.Context, homeDir string) (*HealthStatus, *Meta, error) {
	meta, err := ReadMeta(homeDir)
	if err != nil {
		return nil, nil, err
	}
	health, err := fetchHealth(ctx, meta)
	if err != nil {
		return nil, meta, ErrNotRunning
	}
	return health, meta, nil
}

func fetchHealth(ctx context.Context, meta *Meta) (*HealthStatus, error) {
	reqCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, baseURLFromAddr(meta.Addr)+"/_internal/health", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+meta.Token)
	client := foundation.DefaultOutboundHTTPClient(probeTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("health check HTTP %d", resp.StatusCode)
	}
	var status HealthStatus
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxControlResponseBytes)).Decode(&status); err != nil {
		return nil, err
	}
	return &status, nil
}

// StopRunning requests an authenticated graceful shutdown of the live daemon.
func StopRunning(ctx context.Context, homeDir string) (bool, error) {
	_, meta, err := Probe(ctx, homeDir)
	if err != nil {
		if errors.Is(err, ErrNotRunning) {
			return false, nil
		}
		return false, err
	}
	if err := requestShutdown(ctx, meta); err != nil {
		return false, err
	}
	return true, waitStopped(ctx, homeDir, defaultShutdownTimeout+2*time.Second)
}

func requestShutdown(ctx context.Context, meta *Meta) error {
	reqCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURLFromAddr(meta.Addr)+"/_internal/shutdown", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+meta.Token)
	client := foundation.DefaultOutboundHTTPClient(probeTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("shutdown rejected with HTTP %d", resp.StatusCode))
	}
	return nil
}

func waitStopped(ctx context.Context, homeDir string, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	metaPath := MetaPath(homeDir)
	lockPath := LockPath(homeDir)
	for time.Now().Before(deadline) {
		_, _, probeErr := Probe(ctx, homeDir)
		_, statErr := os.Lstat(metaPath)
		if errors.Is(probeErr, ErrNotRunning) && errors.Is(statErr, os.ErrNotExist) {
			lock, lockErr := paths.AcquireFileLock(lockPath, true)
			if lockErr == nil {
				_ = lock.Unlock()
				return nil
			}
			if !errors.Is(lockErr, paths.ErrLockHeld) {
				return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("check daemon lock release: %v", lockErr)).WithCause(lockErr)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
	return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, "timed out waiting for daemon to drain and release daemon.lock")
}

// ReloadRunning triggers an authenticated live config.yaml reload on the running daemon.
func ReloadRunning(ctx context.Context, homeDir string) (bool, error) {
	_, meta, err := Probe(ctx, homeDir)
	if err != nil {
		return false, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURLFromAddr(meta.Addr)+"/_internal/reload", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+meta.Token)
	client := foundation.DefaultOutboundHTTPClient(probeTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	var out struct {
		Reloaded bool   `json:"reloaded"`
		Error    string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxControlResponseBytes)).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		msg := out.Error
		if msg == "" {
			msg = fmt.Sprintf("reload rejected with HTTP %d", resp.StatusCode)
		}
		return false, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, msg)
	}
	return out.Reloaded, nil
}

// ResetCooldown clears active cooldowns on the running daemon (empty strings match all).
func ResetCooldown(ctx context.Context, homeDir, provider, keyID, model string) (int, error) {
	_, meta, err := Probe(ctx, homeDir)
	if err != nil {
		return 0, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	body, _ := json.Marshal(map[string]string{
		"provider": provider,
		"key_id":   keyID,
		"model":    model,
	})
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, baseURLFromAddr(meta.Addr)+"/_internal/cooldown/reset", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+meta.Token)
	req.Header.Set("Content-Type", "application/json")
	client := foundation.DefaultOutboundHTTPClient(probeTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	var out struct {
		Cleared int    `json:"cleared"`
		Error   string `json:"error"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, maxControlResponseBytes)).Decode(&out)
	if resp.StatusCode != http.StatusOK {
		return 0, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("cooldown reset rejected with HTTP %d", resp.StatusCode))
	}
	return out.Cleared, nil
}

// SpawnOptions configures detached daemon startup.
type SpawnOptions struct {
	Executable string
	HomeDir    string
	ConfigPath string
	ListenAddr string
	StoreMode  string
	Bootstrap  BootstrapFrame
}

// EnsureDetached starts a detached background daemon if none is running and
// waits until /_internal/health confirms readiness (idempotent on concurrent calls).
func EnsureDetached(ctx context.Context, opts SpawnOptions) (*HealthStatus, bool, error) {
	if health, _, err := Probe(ctx, opts.HomeDir); err == nil {
		return health, false, nil
	}
	if err := spawnDetachedProcess(opts); err != nil {
		return nil, false, err
	}
	health, err := waitHealthy(ctx, opts.HomeDir, startWaitBudget)
	if err != nil {
		return nil, false, err
	}
	return health, true, nil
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

func waitHealthy(ctx context.Context, homeDir string, budget time.Duration) (*HealthStatus, error) {
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		if health, _, err := Probe(ctx, homeDir); err == nil {
			return health, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, "detached daemon did not become healthy before timeout")
}
