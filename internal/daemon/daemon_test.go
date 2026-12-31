package daemon_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/redact"
	"github.com/futuretea/tea-ai/internal/store"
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

func TestStartManagedRejectsReloadTopologyChangeAndRedactsSecrets(t *testing.T) {
	baseline := runtime.NumGoroutine()
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	initYAML := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: false\n  management_secret: ${TEST_MGMT_SEC}\n"
	if err := os.WriteFile(cfgPath, []byte(initYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	const mgmtSecret = "managed-secret-xyz-123456"
	reg := redact.NewRegistry()
	srv, err := daemon.StartManaged(context.Background(), daemon.ManagedOptions{
		HomeDir:    home,
		ConfigPath: cfgPath,
		Version:    "0.6.2-managed",
		Getenv: func(k string) string {
			if k == "TEST_MGMT_SEC" {
				return mgmtSecret
			}
			return ""
		},
		Redactor: reg,
	})
	if err != nil {
		t.Fatalf("StartManaged failed: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	// Both daemon.json bearer token and management_secret are automatically registered with Redactor.
	if out := reg.Text("tok=" + srv.Meta().Token + " mgmt=" + mgmtSecret); strings.Contains(out, srv.Meta().Token) || strings.Contains(out, mgmtSecret) {
		t.Fatalf("Redactor missed daemon token or management secret: %q", out)
	}

	// Unified daemon.Client covers FetchStatus, FetchModels, and OpenEvents.
	clientReg := redact.NewRegistry()
	client, err := daemon.NewClientFromHome(home, clientReg)
	if err != nil {
		t.Fatalf("NewClientFromHome failed: %v", err)
	}
	if out := clientReg.Text(srv.Meta().Token); strings.Contains(out, srv.Meta().Token) {
		t.Fatalf("NewClientFromHome did not register meta.Token with Redactor")
	}
	snap, err := client.FetchStatus(context.Background())
	if err != nil || snap.Status != "ok" || snap.Version != "0.6.2-managed" || snap.Mode != "local" {
		t.Fatalf("FetchStatus = (%+v, %v)", snap, err)
	}
	if _, err := client.FetchModels(context.Background(), false); err != nil {
		t.Fatalf("FetchModels failed: %v", err)
	}

	// PUT /_internal/config changing server.listen or server.allow_remote fails with 400 and preserves active snapshot.
	base := "http://" + srv.Meta().Addr
	getReq, _ := http.NewRequest(http.MethodGet, base+"/_internal/config", nil)
	getReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, getResp.Body)
	_ = getResp.Body.Close()
	etag := getResp.Header.Get("ETag")

	for _, badYAML := range []string{
		"version: 1\nserver:\n  listen: 127.0.0.1:3999\n  allow_remote: false\n",
		"version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n",
	} {
		putReq, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(badYAML))
		putReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
		putReq.Header.Set("If-Match", etag)
		putResp, err := http.DefaultClient.Do(putReq)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, putResp.Body)
		_ = putResp.Body.Close()
		if putResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("topology-changing PUT status = %d, want 400 (yaml=%q)", putResp.StatusCode, badYAML)
		}
	}
	snapAfter, err := client.FetchStatus(context.Background())
	if err != nil || snapAfter.Mode != "local" {
		t.Fatalf("active snapshot changed after rejected topology PUT: (%+v, %v)", snapAfter, err)
	}

	// Open an active /v1/tea-ai/events SSE subscriber and confirm Shutdown closes it cleanly and quickly.
	evResp, err := client.OpenEvents(context.Background(), "")
	if err != nil {
		t.Fatalf("OpenEvents failed: %v", err)
	}
	defer func() { _ = evResp.Body.Close() }()
	evReader := bufio.NewReader(evResp.Body)
	firstLine, err := evReader.ReadString('\n')
	if err != nil || !strings.Contains(firstLine, "event: snapshot") {
		t.Fatalf("unexpected first SSE line: %q err=%v", firstLine, err)
	}

	// Close idle/speculatively-dialed pooled connections (leaving the active SSE stream open)
	// so net/http.Server.Shutdown does not hit Go's 5s StateNew grace window on an unused socket.
	http.DefaultClient.CloseIdleConnections()

	start := time.Now()
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("Shutdown blocked on open SSE subscriber for %v", elapsed)
	}
	if _, err := io.ReadAll(evReader); err != nil {
		t.Fatalf("expected active SSE stream to reach clean EOF after Shutdown, got err=%v", err)
	}
	_ = evResp.Body.Close()
	http.DefaultClient.CloseIdleConnections()
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestControlObservabilityPlaneIsolationAndIPBan(t *testing.T) {
	home := t.TempDir()
	st, err := store.Open(store.DBPath(home))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	_, clientKeySecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name: "admin-key",
		Role: "admin",
	})
	if err != nil {
		_ = st.Close()
		t.Fatalf("CreateClientKey failed: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close failed: %v", err)
	}

	const mgmtSecret = "valid-managed-secret-2026"
	cfgPath := filepath.Join(home, "config.yaml")
	cfgYAML := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n  safe_mode: true\n  management_secret: ${TEST_SERVER_MGMT}\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := daemon.StartManaged(context.Background(), daemon.ManagedOptions{
		HomeDir:    home,
		ConfigPath: cfgPath,
		Version:    "0.7.0-test",
		Getenv: func(k string) string {
			if k == "TEST_SERVER_MGMT" {
				return mgmtSecret
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("StartManaged failed: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{}}
	defer func() {
		client.CloseIdleConnections()
		_ = srv.Shutdown(context.Background())
	}()

	pubBase := "http://" + srv.ListenAddr()

	doReq := func(method, url, bearer string, body io.Reader) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, url, body)
		if err != nil {
			t.Fatal(err)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read %s %s body: %v", method, url, readErr)
		}
		return resp, raw
	}

	t.Run("management secret accesses control observability endpoints", func(t *testing.T) {
		resp, raw := doReq(http.MethodGet, pubBase+"/_internal/status", mgmtSecret, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /_internal/status status = %d, want 200 (body=%s)", resp.StatusCode, string(raw))
		}
		var snap struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &snap); err != nil || snap.Status != "ok" {
			t.Fatalf("GET /_internal/status payload = %q (err=%v), want status=ok", string(raw), err)
		}

		usageResp, usageRaw := doReq(http.MethodGet, pubBase+"/_internal/usage?range=24h", mgmtSecret, nil)
		if usageResp.StatusCode != http.StatusOK {
			t.Fatalf("GET /_internal/usage status = %d, want 200 (body=%s)", usageResp.StatusCode, string(usageRaw))
		}
		var rep store.UsageReport
		if err := json.Unmarshal(usageRaw, &rep); err != nil || rep.Range != "24h" {
			t.Fatalf("GET /_internal/usage payload = %q (err=%v), want range=24h", string(usageRaw), err)
		}

		evCtx, evCancel := context.WithCancel(context.Background())
		defer evCancel()
		evReq, err := http.NewRequestWithContext(evCtx, http.MethodGet, pubBase+"/_internal/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		evReq.Header.Set("Authorization", "Bearer "+mgmtSecret)
		evResp, err := client.Do(evReq)
		if err != nil {
			t.Fatal(err)
		}
		if evResp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(evResp.Body)
			_ = evResp.Body.Close()
			t.Fatalf("GET /_internal/events status = %d, want 200 (body=%s)", evResp.StatusCode, string(body))
		}
		if got := evResp.Header.Get("X-Accel-Buffering"); got != "no" {
			evCancel()
			_ = evResp.Body.Close()
			t.Fatalf("GET /_internal/events X-Accel-Buffering = %q, want no", got)
		}
		firstLine, lineErr := bufio.NewReader(evResp.Body).ReadString('\n')
		evCancel()
		_ = evResp.Body.Close()
		if lineErr != nil || !strings.Contains(firstLine, "event: snapshot") {
			t.Fatalf("GET /_internal/events first line = %q (err=%v), want event: snapshot", firstLine, lineErr)
		}
	})

	t.Run("management secret blocked on mutations in safe_mode, v1 endpoints, and query auth", func(t *testing.T) {
		reloadResp, reloadRaw := doReq(http.MethodPost, pubBase+"/_internal/reload", mgmtSecret, nil)
		if reloadResp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST /_internal/reload in safe_mode = %d, want 403 (body=%s)", reloadResp.StatusCode, string(reloadRaw))
		}

		v1StatusResp, v1StatusRaw := doReq(http.MethodGet, pubBase+"/v1/tea-ai/status", mgmtSecret, nil)
		if v1StatusResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET /v1/tea-ai/status with mgmt secret = %d, want 401 (body=%s)", v1StatusResp.StatusCode, string(v1StatusRaw))
		}

		chatResp, chatRaw := doReq(http.MethodPost, pubBase+"/v1/chat/completions", mgmtSecret, strings.NewReader(`{"model":"oa/gpt-5","messages":[{"role":"user","content":"hi"}]}`))
		if chatResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("POST /v1/chat/completions with mgmt secret = %d, want 401 (body=%s)", chatResp.StatusCode, string(chatRaw))
		}

		queryResp, queryRaw := doReq(http.MethodGet, pubBase+"/_internal/status?key="+mgmtSecret, "", nil)
		if queryResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("GET /_internal/status?key=<mgmt> without Authorization = %d, want 401 (body=%s)", queryResp.StatusCode, string(queryRaw))
		}
	})

	t.Run("client key rejected and IP banned on control plane", func(t *testing.T) {
		// Clear any single failure recorded by the query-param auth rejection check above.
		resetResp, resetRaw := doReq(http.MethodGet, pubBase+"/_internal/health", mgmtSecret, nil)
		if resetResp.StatusCode != http.StatusOK {
			t.Fatalf("reset GET /_internal/health = %d, want 200 (body=%s)", resetResp.StatusCode, string(resetRaw))
		}

		for i := range 5 {
			resp, raw := doReq(http.MethodGet, pubBase+"/_internal/status", clientKeySecret, nil)
			if i < 4 && resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("tea_sk_* attempt %d GET /_internal/status = %d, want 401 (body=%s)", i+1, resp.StatusCode, string(raw))
			}
			if i == 4 && (resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") == "") {
				t.Fatalf("tea_sk_* 5th attempt GET /_internal/status = %d Retry-After=%q, want 429 with Retry-After (body=%s)", resp.StatusCode, resp.Header.Get("Retry-After"), string(raw))
			}
		}
	})
}

func TestReloadAndConfigPutRejectWeakOrPrefixedManagementSecretPreservingActiveState(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	const (
		validSecret  = "valid-managed-secret-2026"
		weakSecret   = "short-12-chr"
		wsSecret     = "   "
		prefixSecret = "tea_sk_aaaaaaaaaaaaaaaa"
	)
	env := map[string]string{
		"TEST_SERVER_MGMT": validSecret,
		"TEST_WEAK_MGMT":   weakSecret,
		"TEST_WS_MGMT":     wsSecret,
		"TEST_PREFIX_MGMT": prefixSecret,
	}
	initYAML := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n  management_secret: ${TEST_SERVER_MGMT}\n"
	if err := os.WriteFile(cfgPath, []byte(initYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := daemon.StartManaged(context.Background(), daemon.ManagedOptions{
		HomeDir:    home,
		ConfigPath: cfgPath,
		Version:    "0.7.0-test",
		Getenv:     func(k string) string { return env[k] },
	})
	if err != nil {
		t.Fatalf("StartManaged failed: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{}}
	defer func() {
		client.CloseIdleConnections()
		_ = srv.Shutdown(context.Background())
	}()

	ctrlBase := "http://" + srv.Meta().Addr
	pubBase := "http://" + srv.ListenAddr()

	getReq, err := http.NewRequest(http.MethodGet, ctrlBase+"/_internal/config", nil)
	if err != nil {
		t.Fatal(err)
	}
	getReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	getResp, err := client.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, getResp.Body)
	_ = getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /_internal/config status = %d, want 200", getResp.StatusCode)
	}
	etag := getResp.Header.Get("ETag")
	if etag == "" {
		t.Fatalf("GET /_internal/config returned empty ETag")
	}

	assertOriginalMgmtStillValid := func(t *testing.T) {
		t.Helper()
		hReq, err := http.NewRequest(http.MethodGet, pubBase+"/_internal/health", nil)
		if err != nil {
			t.Fatal(err)
		}
		hReq.Header.Set("Authorization", "Bearer "+validSecret)
		hResp, err := client.Do(hReq)
		if err != nil {
			t.Fatal(err)
		}
		hRaw, _ := io.ReadAll(hResp.Body)
		_ = hResp.Body.Close()
		if hResp.StatusCode != http.StatusOK {
			t.Fatalf("original management_secret rejected on GET /_internal/health: status=%d (body=%s)", hResp.StatusCode, string(hRaw))
		}
	}

	cases := []struct {
		name   string
		envRef string
		secret string
	}{
		{name: "12-char weak secret", envRef: "${TEST_WEAK_MGMT}", secret: weakSecret},
		{name: "whitespace-only secret", envRef: "${TEST_WS_MGMT}", secret: wsSecret},
		{name: "client-prefixed secret", envRef: "${TEST_PREFIX_MGMT}", secret: prefixSecret},
	}

	for _, tc := range cases {
		t.Run("PUT "+tc.name, func(t *testing.T) {
			badYAML := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n  management_secret: " + tc.envRef + "\n"
			putReq, err := http.NewRequest(http.MethodPut, ctrlBase+"/_internal/config", strings.NewReader(badYAML))
			if err != nil {
				t.Fatal(err)
			}
			putReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
			putReq.Header.Set("If-Match", etag)
			putResp, err := client.Do(putReq)
			if err != nil {
				t.Fatal(err)
			}
			putRaw, _ := io.ReadAll(putResp.Body)
			_ = putResp.Body.Close()
			if putResp.StatusCode != http.StatusBadRequest {
				t.Fatalf("PUT /_internal/config with %s status = %d, want 400 (body=%s)", tc.name, putResp.StatusCode, string(putRaw))
			}
			if strings.Contains(string(putRaw), tc.secret) {
				t.Fatalf("PUT /_internal/config error body echoed secret for %s: %q", tc.name, string(putRaw))
			}
			assertOriginalMgmtStillValid(t)
		})
	}

	t.Run("reload from disk rejects weak secret preserving active state", func(t *testing.T) {
		badYAML := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n  management_secret: ${TEST_WEAK_MGMT}\n"
		if err := os.WriteFile(cfgPath, []byte(badYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		reloadReq, err := http.NewRequest(http.MethodPost, ctrlBase+"/_internal/reload", nil)
		if err != nil {
			t.Fatal(err)
		}
		reloadReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
		reloadResp, err := client.Do(reloadReq)
		if err != nil {
			t.Fatal(err)
		}
		reloadRaw, _ := io.ReadAll(reloadResp.Body)
		_ = reloadResp.Body.Close()
		if reloadResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /_internal/reload with weak secret status = %d, want 400 (body=%s)", reloadResp.StatusCode, string(reloadRaw))
		}
		assertOriginalMgmtStillValid(t)
	})
}

func TestControlEventsSSECleanShutdownNoGoroutineLeak(t *testing.T) {
	baseline := runtime.NumGoroutine()
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	const mgmtSecret = "valid-managed-secret-2026"
	cfgYAML := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n  safe_mode: true\n  management_secret: ${TEST_SERVER_MGMT}\n"
	if err := os.WriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	srv, err := daemon.StartManaged(context.Background(), daemon.ManagedOptions{
		HomeDir:    home,
		ConfigPath: cfgPath,
		Version:    "0.7.0-test",
		Getenv: func(k string) string {
			if k == "TEST_SERVER_MGMT" {
				return mgmtSecret
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("StartManaged failed: %v", err)
	}

	client := &http.Client{Transport: &http.Transport{}}
	shutDown := false
	defer func() {
		client.CloseIdleConnections()
		if !shutDown {
			_ = srv.Shutdown(context.Background())
		}
	}()

	evReq, err := http.NewRequest(http.MethodGet, "http://"+srv.ListenAddr()+"/_internal/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	evReq.Header.Set("Authorization", "Bearer "+mgmtSecret)
	evResp, err := client.Do(evReq)
	if err != nil {
		t.Fatalf("GET /_internal/events failed: %v", err)
	}
	defer func() { _ = evResp.Body.Close() }()
	if evResp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(evResp.Body)
		t.Fatalf("GET /_internal/events status = %d, want 200 (body=%s)", evResp.StatusCode, string(body))
	}

	evReader := bufio.NewReader(evResp.Body)
	firstLine, err := evReader.ReadString('\n')
	if err != nil || !strings.Contains(firstLine, "event: snapshot") {
		t.Fatalf("unexpected first SSE line: %q (err=%v)", firstLine, err)
	}

	// Close any idle pooled sockets while keeping the active SSE stream open.
	client.CloseIdleConnections()

	start := time.Now()
	shutDown = true
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= 2*time.Second {
		t.Fatalf("Shutdown with open /_internal/events SSE took %v, want < 2s", elapsed)
	}
	if _, err := io.ReadAll(evReader); err != nil {
		t.Fatalf("expected /_internal/events stream to reach clean EOF after Shutdown, got err=%v", err)
	}
	_ = evResp.Body.Close()
	client.CloseIdleConnections()
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestManagedDaemonRequestIDRedactedLogsAutoReloadErrorIPBanAndPrune(t *testing.T) {
	baseline := runtime.NumGoroutine()
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	const apiSecret = "sk-live-secret-never-log-123456"
	const mgmtSecret = "mgmt-secret-super-long-token-9999"

	// Seed an old usage record (>120d) before StartManaged to verify startup retention pruning.
	seedStore, err := store.Open(store.DBPath(home))
	if err != nil {
		t.Fatal(err)
	}
	ck, _, err := seedStore.CreateClientKey(store.CreateKeyInput{Name: "prune-user", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	seedStore.RecordUsageAsync(store.UsageRecord{
		Timestamp:   time.Now().UTC().AddDate(0, 0, -120).Unix(),
		ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 777, CostUSD: 0.77,
	})
	if err := seedStore.Close(); err != nil {
		t.Fatal(err)
	}

	cfgYAML := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n  management_secret: ${TEA_AI_TEST_MGMT}\n  log_level: info\n  usage_retention_days: 90\nproviders:\n  demo:\n    preset: openai\n    api_key: ${TEA_AI_TEST_API}\n"
	if err := paths.AtomicWriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"TEA_AI_TEST_API":  apiSecret,
		"TEA_AI_TEST_MGMT": mgmtSecret,
	}
	redactor := redact.NewRegistry()
	redactor.Add(apiSecret)
	srv, err := daemon.StartManaged(context.Background(), daemon.ManagedOptions{
		HomeDir:    home,
		ConfigPath: cfgPath,
		Version:    "0.1.0-test",
		Getenv:     func(k string) string { return env[k] },
		Redactor:   redactor,
	})
	if err != nil {
		t.Fatalf("StartManaged failed: %v", err)
	}
	shutDown := false
	defer func() {
		if !shutDown {
			_ = srv.Shutdown(context.Background())
		}
	}()

	client := foundation.DefaultOutboundHTTPClient(5 * time.Second)

	// 1. Every response must include server-generated X-Request-Id without breaking SSE/control plane.
	req, _ := http.NewRequest(http.MethodGet, "http://"+srv.Meta().Addr+"/_internal/health", nil)
	req.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /_internal/health failed: %v", err)
	}
	_ = resp.Body.Close()
	reqID := resp.Header.Get("X-Request-Id")
	if !strings.HasPrefix(reqID, "req_") {
		t.Fatalf("X-Request-Id = %q, want req_* prefix", reqID)
	}

	// 2. Trigger IP Ban on public listener to verify warn log entry.
	for range 5 {
		badReq, _ := http.NewRequest(http.MethodGet, "http://"+srv.ListenAddr()+"/_internal/health", nil)
		badReq.Header.Set("Authorization", "Bearer wrong-secret-for-ipban")
		badResp, err := client.Do(badReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = badResp.Body.Close()
	}

	// 3. Inject an invalid config containing a raw secret literal so auto-reload fails and logs redacted error.
	badCfg := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n  log_level: bogus-" + apiSecret + "\n"
	if err := paths.AtomicWriteFile(cfgPath, []byte(badCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	// Wait for auto-reload failure log and startup prune completion.
	logPath := paths.LogPath(home)
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		raw, _ := os.ReadFile(logPath)
		txt := string(raw)
		if strings.Contains(txt, "config auto-reload failed") && strings.Contains(txt, "usage retention prune completed") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 4. Write valid config updating log_level to debug and verify dynamic reload succeeds.
	validCfg := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n  management_secret: ${TEA_AI_TEST_MGMT}\n  log_level: debug\n  usage_retention_days: 60\nproviders:\n  demo:\n    preset: openai\n    api_key: ${TEA_AI_TEST_API}\n"
	if err := paths.AtomicWriteFile(cfgPath, []byte(validCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		raw, _ := os.ReadFile(logPath)
		if strings.Contains(string(raw), "config auto-reloaded") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	client.CloseIdleConnections()
	shutDown = true
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown failed: %v", err)
	}
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}

	// Verify daemon.log permissions, redacted content, and lifetime budget conservation.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(logPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("daemon.log perm = %v (err=%v), want 0600", info.Mode().Perm(), err)
		}
	}
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	for _, mustHave := range []string{
		"daemon started",
		"management auth IP banned",
		"config auto-reload failed",
		"[REDACTED]",
		"config auto-reloaded",
		"usage retention prune completed",
		"daemon stopped",
	} {
		if !strings.Contains(logText, mustHave) {
			t.Fatalf("daemon.log missing %q:\n%s", mustHave, logText)
		}
	}
	for _, secret := range []string{apiSecret, mgmtSecret, srv.Meta().Token} {
		if strings.Contains(logText, secret) {
			t.Fatalf("daemon.log leaked secret %q:\n%s", secret, logText)
		}
	}

	// Confirm startup prune preserved client key lifetime total while deleting old usage_events row.
	verifyStore, err := store.Open(store.DBPath(home))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = verifyStore.Close() }()
	wt, err := verifyStore.KeyWindowTotals(ck.ID, time.Now().UTC())
	if err != nil || wt.Total.Tokens != 777 {
		t.Fatalf("lifetime total after daemon startup prune = (%+v, %v), want 777", wt, err)
	}
}

func TestDaemonLogsAuthRejectionsWithRequestID(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	const mgmtSecret = "remote-mgmt-secret-safe-mode-12345"

	cfgYAML := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n  safe_mode: true\n  management_secret: ${TEA_AI_TEST_MGMT_REJECT}\n"
	if err := paths.AtomicWriteFile(cfgPath, []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(store.DBPath(home))
	if err != nil {
		t.Fatal(err)
	}
	_, userSecret, err := st.CreateClientKey(store.CreateKeyInput{Name: "u1", Role: "user"})
	if err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	_ = st.Close()

	baseline := runtime.NumGoroutine()
	srv, err := daemon.StartManaged(context.Background(), daemon.ManagedOptions{
		HomeDir:    home,
		ConfigPath: cfgPath,
		Version:    "test-reject-log",
		Getenv: func(k string) string {
			if k == "TEA_AI_TEST_MGMT_REJECT" {
				return mgmtSecret
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("StartManaged: %v", err)
	}
	shutDown := false
	defer func() {
		if !shutDown {
			_ = srv.Shutdown(context.Background())
		}
	}()

	client := foundation.DefaultOutboundHTTPClient(5 * time.Second)
	defer client.CloseIdleConnections()
	baseURL := "http://" + srv.ListenAddr()

	doReq := func(method, path, auth string, wantStatus int) string {
		t.Helper()
		req, err := http.NewRequest(method, baseURL+path, strings.NewReader(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != wantStatus {
			t.Fatalf("%s %s status=%d, want %d", method, path, resp.StatusCode, wantStatus)
		}
		rid := resp.Header.Get("X-Request-Id")
		if rid == "" {
			t.Fatalf("%s %s missing X-Request-Id header", method, path)
		}
		return rid
	}

	const querySecret = "sk-query-should-never-log-999999"
	ridGW401 := doReq(http.MethodPost, "/v1/chat/completions?key="+querySecret, "", http.StatusUnauthorized)
	ridGW403 := doReq(http.MethodGet, "/v1/tea-ai/status", userSecret, http.StatusForbidden)
	ridMgmt401 := doReq(http.MethodGet, "/_internal/status", "wrong-secret-never-log", http.StatusUnauthorized)
	ridMgmt403 := doReq(http.MethodPost, "/_internal/reload", mgmtSecret, http.StatusForbidden)

	client.CloseIdleConnections()
	shutDown = true
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}

	rawLog, err := os.ReadFile(paths.LogPath(home))
	if err != nil {
		t.Fatal(err)
	}
	logText := string(rawLog)
	for _, want := range []string{
		ridGW401, ridGW403, ridMgmt401, ridMgmt403,
		"gateway request rejected",
		"management auth rejected",
		"management mutation blocked by safe_mode",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("daemon.log missing %q:\n%s", want, logText)
		}
	}
	for _, forbidden := range []string{querySecret, userSecret, mgmtSecret, "wrong-secret-never-log"} {
		if strings.Contains(logText, forbidden) {
			t.Fatalf("daemon.log leaked secret %q:\n%s", forbidden, logText)
		}
	}
}
