package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	probeTimeout    = 2 * time.Second
	startWaitBudget = 4 * time.Second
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
	client := &http.Client{Timeout: probeTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("health check HTTP %d", resp.StatusCode)
	}
	var status HealthStatus
	if err := json.NewDecoder(resp.Body).Decode(&status); err != nil {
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
	client := &http.Client{Timeout: probeTimeout}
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
	for time.Now().Before(deadline) {
		_, _, probeErr := Probe(ctx, homeDir)
		_, statErr := os.Lstat(metaPath)
		if errors.Is(probeErr, ErrNotRunning) && errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
	return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, "timed out waiting for daemon to drain and remove daemon.json")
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
	exe := opts.Executable
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("resolve executable: %v", err))
		}
	}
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

	frameBytes, err := json.Marshal(opts.Bootstrap)
	if err != nil {
		return err
	}
	frameBytes = append(frameBytes, '\n')

	cmd := exec.Command(exe, args...)
	cmd.Env = paths.ScrubSensitiveEnv(os.Environ())
	cmd.Stdin = bytes.NewReader(frameBytes)
	cmd.Stdout = nil
	cmd.Stderr = nil
	configureDetachedSysProcAttr(cmd)

	if err := cmd.Start(); err != nil {
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("spawn detached daemon: %v", err)).WithCause(err)
	}
	_ = cmd.Process.Release()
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
