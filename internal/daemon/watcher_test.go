package daemon_test

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

func TestConfigWatcherAtomicRenameInvalidYAMLAndNoLeak(t *testing.T) {
	baseline := runtime.NumGoroutine()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")

	cfg1 := config.DefaultConfig()
	cfg1.Providers["p1"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: "http://127.0.0.1:8080/v1"},
	}
	if err := config.SaveFile(cfgPath, cfg1); err != nil {
		t.Fatal(err)
	}

	snap := config.NewSnapshot(cfg1)
	watcher := daemon.StartConfigWatcher(daemon.WatcherOptions{
		Path:         cfgPath,
		PollInterval: 30 * time.Millisecond,
		Debounce:     40 * time.Millisecond,
		Apply: func(next *config.Config) error {
			snap.Store(next)
			return nil
		},
	})
	defer func() { _ = watcher.Close() }()

	// Atomic rename replacing inode (like Vim/VSCode save) adds p2.
	cfg2 := config.DefaultConfig()
	cfg2.Providers["p1"] = cfg1.Providers["p1"]
	cfg2.Providers["p2"] = config.ProviderConfig{
		APIKey:    "none",
		Endpoints: config.EndpointsConfig{Chat: "http://127.0.0.1:8081/v1"},
	}
	if err := config.SaveFile(cfgPath, cfg2); err != nil {
		t.Fatal(err)
	}

	waitForCondition(t, 2*time.Second, func() bool {
		_, ok := snap.Load().Providers["p2"]
		return ok
	}, "watcher did not hot-reload p2 after atomic rename")

	// Transient 0-byte truncation must NOT wipe active snapshot, and forced reload rejects empty file.
	if err := paths.AtomicWriteFile(cfgPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, ok := snap.Load().Providers["p2"]; !ok {
		t.Fatalf("0-byte transient file wiped active snapshot")
	}
	if _, err := watcher.ReloadNow(true); err == nil {
		t.Fatalf("forced ReloadNow(true) accepted 0-byte config file")
	}
	if _, ok := snap.Load().Providers["p2"]; !ok {
		t.Fatalf("forced ReloadNow(true) on 0-byte file wiped active snapshot")
	}

	// Corrupt YAML with unknown key must be rejected while keeping active snapshot intact.
	if err := paths.AtomicWriteFile(cfgPath, []byte("version: 1\nunknown_bad_key: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, ok := snap.Load().Providers["p2"]; !ok {
		t.Fatalf("invalid YAML overwrote active snapshot")
	}
	if _, err := watcher.ReloadNow(true); err == nil {
		t.Fatalf("ReloadNow accepted invalid YAML")
	}

	// Restore valid config then SaveRawCAS without trailing newline; ReloadNow(false) must deduplicate via newETag.
	if err := config.SaveFile(cfgPath, cfg2); err != nil {
		t.Fatal(err)
	}
	if _, err := watcher.ReloadNow(true); err != nil {
		t.Fatalf("ReloadNow after restore failed: %v", err)
	}
	_, curETag, err := config.ReadRawWithETag(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	rawNoNL := []byte("version: 1\nproviders:\n  p3:\n    api_key: none\n    endpoints:\n      chat: http://127.0.0.1:8082/v1")
	if _, err := watcher.SaveRawCAS(curETag, rawNoNL, nil, func(next *config.Config) {
		snap.Store(next)
	}); err != nil {
		t.Fatalf("watcher.SaveRawCAS failed: %v", err)
	}
	if changed, err := watcher.ReloadNow(false); err != nil || changed {
		t.Fatalf("ReloadNow(false) after SaveRawCAS = (%v, %v), want (false, nil)", changed, err)
	}

	if err := watcher.Close(); err != nil {
		t.Fatal(err)
	}
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonReloadAndCooldownResetEndpointsRequireAuth(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	var resetArgs []string
	var shutdownCalled bool

	srv, err := daemon.Start(ctx, daemon.StartOptions{
		HomeDir:    home,
		ListenAddr: "127.0.0.1:0",
		Version:    "test",
		OnReload:   func(context.Context) (bool, error) { return true, nil },
		OnCooldownReset: func(provider, keyID, model string) int {
			resetArgs = []string{provider, keyID, model}
			return 3
		},
		OnShutdown: func() error {
			shutdownCalled = true
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Unauthenticated requests must receive 401.
	for _, ep := range []string{"/_internal/reload", "/_internal/cooldown/reset"} {
		req, _ := http.NewRequest(http.MethodPost, "http://"+srv.Meta().Addr+ep, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth POST %s = %d, want 401", ep, resp.StatusCode)
		}
	}

	// Malformed JSON on cooldown reset must return 400 and NOT wipe cooldowns.
	badReq, _ := http.NewRequest(http.MethodPost, "http://"+srv.Meta().Addr+"/_internal/cooldown/reset", strings.NewReader("{bad json"))
	badReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest || len(resetArgs) != 0 {
		t.Fatalf("malformed cooldown reset: status=%d args=%v, want 400 and no reset", badResp.StatusCode, resetArgs)
	}

	// Authenticated ReloadRunning & ResetCooldown succeed.
	reloaded, err := daemon.ReloadRunning(ctx, home)
	if err != nil || !reloaded {
		t.Fatalf("ReloadRunning = (%v, %v), want (true, nil)", reloaded, err)
	}
	cleared, err := daemon.ResetCooldown(ctx, home, "openai", "k1", "gpt-5")
	if err != nil || cleared != 3 {
		t.Fatalf("ResetCooldown = (%d, %v), want (3, nil)", cleared, err)
	}
	if len(resetArgs) != 3 || resetArgs[0] != "openai" || resetArgs[1] != "k1" || resetArgs[2] != "gpt-5" {
		t.Fatalf("unexpected reset args: %v", resetArgs)
	}

	if _, err := daemon.StopRunning(ctx, home); err != nil {
		t.Fatal(err)
	}
	<-srv.Done()
	if !shutdownCalled {
		t.Fatalf("OnShutdown hook was not called during graceful shutdown")
	}
	if _, err := os.Stat(daemon.MetaPath(home)); !os.IsNotExist(err) {
		t.Fatalf("daemon.json still exists")
	}
}

func waitForCondition(t *testing.T, timeout time.Duration, pred func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal(msg)
}
