package daemon_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/redact"
)

func TestDaemonRefusesNonLoopbackBind(t *testing.T) {
	_, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:    t.TempDir(),
		ListenAddr: "0.0.0.0:3435",
		Version:    "test",
	})
	if err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("expected ExitSecurity for non-loopback listen, got err=%v code=%d", err, foundation.ExitCode(err))
	}
}

func TestDaemonSingleInstanceLockProbeShutdownAndNoLeak(t *testing.T) {
	baseline := runtime.NumGoroutine()
	home := t.TempDir()
	ctx := context.Background()

	// Seed stale daemon.json from a simulated crash (no lock held).
	if err := paths.AtomicWriteFile(daemon.MetaPath(home), []byte(`{"pid":999999,"addr":"127.0.0.1:1","token":"stale"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := daemon.Probe(ctx, home); !errors.Is(err, daemon.ErrNotRunning) {
		t.Fatalf("Probe on stale meta = %v, want ErrNotRunning", err)
	}

	srv, err := daemon.Start(ctx, daemon.StartOptions{
		HomeDir:    home,
		ListenAddr: "127.0.0.1:0",
		Version:    "0.1.0-test",
	})
	if err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	if runtime.GOOS != "windows" {
		info, err := os.Stat(daemon.MetaPath(home))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("daemon.json perm = %v (err=%v), want 0600", info.Mode().Perm(), err)
		}
	}

	// Second start must be rejected by kernel file lock without overwriting meta.
	if _, err := daemon.Start(ctx, daemon.StartOptions{
		HomeDir:    home,
		ListenAddr: "127.0.0.1:0",
		Version:    "0.1.0-test",
	}); !errors.Is(err, daemon.ErrAlreadyRunning) {
		t.Fatalf("second Start = %v, want ErrAlreadyRunning", err)
	}

	// Read-only probe succeeds without taking daemon.lock.
	health, meta, err := daemon.Probe(ctx, home)
	if err != nil || health.Status != "ok" || meta.Addr != srv.Meta().Addr {
		t.Fatalf("Probe = (%+v, %+v, %v)", health, meta, err)
	}

	// Unauthenticated shutdown must return 401.
	req, _ := http.NewRequest(http.MethodPost, "http://"+meta.Addr+"/_internal/shutdown", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("unauth shutdown request failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth shutdown status = %d, want 401", resp.StatusCode)
	}

	// Authenticated StopRunning drains and cleans daemon.json.
	stopped, err := daemon.StopRunning(ctx, home)
	if err != nil || !stopped {
		t.Fatalf("StopRunning = (%v, %v), want (true, nil)", stopped, err)
	}
	if _, err := os.Stat(daemon.MetaPath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("daemon.json still exists after shutdown")
	}

	http.DefaultClient.CloseIdleConnections()
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonBindFailurePreservesExistingMeta(t *testing.T) {
	home1 := t.TempDir()
	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:    home1,
		ListenAddr: "127.0.0.1:0",
		Version:    "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	// Second home tries to bind the already-occupied port; existing daemon.json must stay intact.
	home2 := t.TempDir()
	origMeta := `{"pid":123,"addr":"127.0.0.1:9999","token":"keep-me"}`
	if err := paths.AtomicWriteFile(daemon.MetaPath(home2), []byte(origMeta), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:    home2,
		ListenAddr: srv.Meta().Addr,
		Version:    "test",
	}); err == nil {
		t.Fatalf("expected port-in-use failure")
	}
	after, err := os.ReadFile(daemon.MetaPath(home2))
	if err != nil || string(after) != origMeta {
		t.Fatalf("daemon.json overwritten on bind failure: %q", string(after))
	}
}

func TestDaemonGracefulDrainInFlightSSEAndConcurrentProbes(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	streamStarted := make(chan struct{})
	releaseStream := make(chan struct{})

	srv, err := daemon.Start(ctx, daemon.StartOptions{
		HomeDir:    home,
		ListenAddr: "127.0.0.1:0",
		Version:    "drain-test",
		BuildHandler: func(_ string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: first\n\n")
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				close(streamStarted)
				<-releaseStream
				_, _ = io.WriteString(w, "data: final\n\n")
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Start in-flight SSE request.
	sseDone := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + srv.Meta().Addr + "/stream")
		if err != nil {
			sseDone <- "ERR:" + err.Error()
			return
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		sseDone <- string(b)
	}()
	<-streamStarted

	// Concurrent read-only probes alongside Shutdown must not race or take daemon.lock.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = daemon.Probe(ctx, home)
		}()
	}

	// Request graceful stop via HTTP /_internal/shutdown while SSE is still in-flight.
	stopDone := make(chan error, 1)
	go func() {
		_, err := daemon.StopRunning(ctx, home)
		stopDone <- err
	}()

	// Verify srv.Done() has NOT closed prematurely while SSE is still active.
	select {
	case <-srv.Done():
		t.Fatalf("srv.Done() closed before in-flight SSE finished draining")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseStream)
	body := <-sseDone
	if body != "data: first\n\ndata: final\n\n" {
		t.Fatalf("in-flight SSE was truncated during graceful drain: %q", body)
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("StopRunning failed: %v", err)
	}
	<-srv.Done()
	wg.Wait()

	if _, err := os.Stat(daemon.MetaPath(home)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("daemon.json still exists after drained shutdown")
	}
}

func TestDaemonRedactorMasksOpaqueSecretsInErrorBodies(t *testing.T) {
	home := t.TempDir()
	const opaqueSecret = "opaque-custom-relay-secret-987654321"
	reg := redact.NewRegistry()
	reg.Add(opaqueSecret)

	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:    home,
		ListenAddr: "127.0.0.1:0",
		Version:    "test",
		Redactor:   reg,
		OnReload: func(context.Context) (bool, error) {
			return false, errors.New("reload failed with key " + opaqueSecret)
		},
		OnConfigRead: func(context.Context) ([]byte, string, error) {
			return nil, "", errors.New("read failed with key " + opaqueSecret)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/_internal/reload"},
		{http.MethodGet, "/_internal/config"},
	} {
		req, _ := http.NewRequest(tc.method, "http://"+srv.Meta().Addr+tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if string(raw) == "" || len(raw) == 0 {
			t.Fatalf("%s %s returned empty error body", tc.method, tc.path)
		}
		if containsSubstr(string(raw), opaqueSecret) {
			t.Fatalf("%s %s leaked opaque secret in error body: %s", tc.method, tc.path, string(raw))
		}
	}
}

func containsSubstr(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

func TestDaemonShutdownPropagatesOnShutdownError(t *testing.T) {
	wantErr := errors.New("sqlite final flush failed")
	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:    t.TempDir(),
		ListenAddr: "127.0.0.1:0",
		Version:    "test",
		OnShutdown: func() error { return wantErr },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Shutdown(context.Background()); !errors.Is(err, wantErr) {
		t.Fatalf("Shutdown err = %v, want wrapped %v", err, wantErr)
	}
}

func TestDaemonHealthReportsSafeMode(t *testing.T) {
	home := t.TempDir()
	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:    home,
		ListenAddr: "127.0.0.1:0",
		Version:    "test",
		SafeMode:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	health, _, err := daemon.Probe(context.Background(), home)
	if err != nil || health == nil || !health.SafeMode {
		t.Fatalf("Probe health = (%+v, %v), want SafeMode=true", health, err)
	}
}
