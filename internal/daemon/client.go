package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/redact"
)

const (
	probeTimeout            = 2 * time.Second
	statusTimeout           = 5 * time.Second
	modelsTimeout           = 10 * time.Second
	startWaitBudget         = 4 * time.Second
	maxControlResponseBytes = 4 << 20
	maxBootstrapFrameBytes  = 16 << 10
)

// Client speaks to a live local tea-ai daemon over its loopback control socket
// using the bearer token from 0600 daemon.json.
type Client struct {
	meta       *Meta
	baseURL    string
	httpClient *http.Client
}

// NewClient constructs a Client from meta and registers meta.Token with
// redactor when provided.
func NewClient(meta *Meta, redactor *redact.Registry) (*Client, error) {
	if meta == nil || strings.TrimSpace(meta.Addr) == "" || strings.TrimSpace(meta.Token) == "" {
		return nil, ErrNotRunning
	}
	if !IsLoopbackListenAddr(meta.Addr) {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, "refusing non-loopback address in daemon.json")
	}
	if redactor != nil {
		redactor.Add(meta.Token)
	}
	return &Client{
		meta:       meta,
		baseURL:    baseURLFromAddr(meta.Addr),
		httpClient: foundation.DefaultOutboundHTTPClient(0),
	}, nil
}

// NewClientFromHome reads daemon.json without acquiring daemon.lock and wraps it in a Client.
func NewClientFromHome(homeDir string, redactor *redact.Registry) (*Client, error) {
	meta, err := ReadMeta(homeDir)
	if err != nil {
		return nil, err
	}
	return NewClient(meta, redactor)
}

func (c *Client) Meta() *Meta { return c.meta }

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.meta.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c *Client) doRequest(ctx context.Context, timeout time.Duration, method, path string, reqBody any) (int, []byte, error) {
	reqCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		reqCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := c.newRequest(reqCtx, method, path, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxControlResponseBytes))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, raw, nil
}

// Health queries GET /_internal/health.
func (c *Client) Health(ctx context.Context) (*HealthStatus, error) {
	code, raw, err := c.doRequest(ctx, probeTimeout, http.MethodGet, "/_internal/health", nil)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("health check HTTP %d", code)
	}
	var status HealthStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return nil, err
	}
	return &status, nil
}

// Shutdown requests graceful termination via POST /_internal/shutdown.
func (c *Client) Shutdown(ctx context.Context) error {
	code, _, err := c.doRequest(ctx, probeTimeout, http.MethodPost, "/_internal/shutdown", nil)
	if err != nil {
		return err
	}
	if code != http.StatusAccepted && code != http.StatusOK {
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("shutdown rejected with HTTP %d", code))
	}
	return nil
}

// Reload triggers an authenticated live config.yaml reload via POST /_internal/reload.
func (c *Client) Reload(ctx context.Context) (bool, error) {
	code, raw, err := c.doRequest(ctx, probeTimeout, http.MethodPost, "/_internal/reload", nil)
	if err != nil {
		return false, err
	}
	var out struct {
		Reloaded bool   `json:"reloaded"`
		Error    string `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	if code != http.StatusOK {
		msg := out.Error
		if msg == "" {
			msg = fmt.Sprintf("reload rejected with HTTP %d", code)
		}
		return false, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, msg)
	}
	return out.Reloaded, nil
}

// ResetCooldown clears active cooldowns matching optional provider/keyID/model filters.
func (c *Client) ResetCooldown(ctx context.Context, provider, keyID, model string) (int, error) {
	payload := map[string]string{"provider": provider, "key_id": keyID, "model": model}
	code, raw, err := c.doRequest(ctx, probeTimeout, http.MethodPost, "/_internal/cooldown/reset", payload)
	if err != nil {
		return 0, err
	}
	var out struct {
		Cleared int    `json:"cleared"`
		Error   string `json:"error"`
	}
	_ = json.Unmarshal(raw, &out)
	if code != http.StatusOK {
		return 0, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("cooldown reset rejected with HTTP %d", code))
	}
	return out.Cleared, nil
}

// FetchModels fetches the unified /v1/models catalog from the running daemon.
func (c *Client) FetchModels(ctx context.Context, refresh bool) ([]catalog.ModelEntry, error) {
	path := "/v1/models"
	if refresh {
		path += "?refresh=1"
	}
	code, raw, err := c.doRequest(ctx, modelsTimeout, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("daemon /v1/models HTTP %d", code)
	}
	var payload struct {
		Data []catalog.ModelEntry `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	return payload.Data, nil
}

// FetchStatus queries GET /v1/tea-ai/status and returns a typed StatusSnapshot.
func (c *Client) FetchStatus(ctx context.Context) (*gateway.StatusSnapshot, error) {
	code, raw, err := c.doRequest(ctx, statusTimeout, http.MethodGet, "/v1/tea-ai/status", nil)
	if err != nil {
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("query daemon status: %v", err)).WithCause(err)
	}
	if code != http.StatusOK {
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("daemon status returned HTTP %d", code))
	}
	var snap gateway.StatusSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("decode daemon status: %v", err)).WithCause(err)
	}
	for i := range snap.Cooldowns {
		if !snap.Cooldowns[i].Until.IsZero() {
			if d := time.Until(snap.Cooldowns[i].Until); d > 0 {
				snap.Cooldowns[i].RemainingSeconds = int64(math.Ceil(d.Seconds()))
			} else {
				snap.Cooldowns[i].RemainingSeconds = 0
			}
		}
	}
	return &snap, nil
}

// OpenEvents connects to the long-lived /v1/tea-ai/events SSE stream without a
// response-body timeout; the caller owns closing the returned Response.Body.
func (c *Client) OpenEvents(ctx context.Context, lastEventID string) (*http.Response, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/v1/tea-ai/events", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if trimmed := strings.TrimSpace(lastEventID); trimmed != "" {
		req.Header.Set("Last-Event-ID", trimmed)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("connect telemetry stream: %v", err)).WithCause(err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, fmt.Sprintf("telemetry stream returned HTTP %d", resp.StatusCode))
	}
	return resp, nil
}

// Probe checks whether a live daemon is serving for homeDir using daemon.json
// and GET /_internal/health without acquiring daemon.lock.
func Probe(ctx context.Context, homeDir string) (*HealthStatus, *Meta, error) {
	c, err := NewClientFromHome(homeDir, nil)
	if err != nil {
		return nil, nil, err
	}
	health, err := c.Health(ctx)
	if err != nil {
		return nil, c.meta, ErrNotRunning
	}
	return health, c.meta, nil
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
	c, err := NewClient(meta, nil)
	if err != nil {
		return false, err
	}
	if err := c.Shutdown(ctx); err != nil {
		return false, err
	}
	return true, waitStopped(ctx, homeDir, defaultShutdownTimeout+2*time.Second)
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
	c, err := NewClient(meta, nil)
	if err != nil {
		return false, err
	}
	return c.Reload(ctx)
}

// ResetCooldown clears active cooldowns on the running daemon (empty strings match all).
func ResetCooldown(ctx context.Context, homeDir, provider, keyID, model string) (int, error) {
	_, meta, err := Probe(ctx, homeDir)
	if err != nil {
		return 0, err
	}
	c, err := NewClient(meta, nil)
	if err != nil {
		return 0, err
	}
	return c.ResetCooldown(ctx, provider, keyID, model)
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
	spawnStart := time.Now().UTC()
	if err := spawnDetachedProcess(opts); err != nil {
		return nil, false, err
	}
	health, err := waitHealthy(ctx, opts.HomeDir, startWaitBudget, spawnStart)
	if err != nil {
		return nil, false, err
	}
	return health, true, nil
}

func waitHealthy(ctx context.Context, homeDir string, budget time.Duration, spawnStart time.Time) (*HealthStatus, error) {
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
	msg := "detached daemon did not become healthy before timeout"
	if clue := latestStartupLogHint(homeDir, spawnStart); clue != "" {
		msg = fmt.Sprintf("%s (recent log: %s)", msg, clue)
	}
	return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryDaemon, msg).
		WithHint(fmt.Sprintf("Inspect logs via `tea-ai daemon logs` or %s", paths.LogPath(homeDir)))
}
