package daemon_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/gateway"
	"github.com/futuretea/tea-ai/internal/webui"
)

func TestDaemonRemoteOptInIPBanAndSafeMode(t *testing.T) {
	// 1. Non-loopback without AllowRemote must fail with ExitSecurity.
	if _, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:    t.TempDir(),
		ListenAddr: "0.0.0.0:3435",
		Version:    "test",
	}); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("expected ExitSecurity without AllowRemote, got %v", err)
	}

	// 2. Start with SafeMode + ManagementSecret; test 5-failure 30m IP ban & Safe Mode block.
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:          t.TempDir(),
		ListenAddr:       "127.0.0.1:0",
		Version:          "test",
		ManagementSecret: "mgmt-remote-secret-999",
		SafeMode:         true,
		Now:              clock,
		OnReload:         func(context.Context) (bool, error) { return true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	// Safe mode blocks mutation via remote management secret (403) while allowing read-only health (200).
	healthReq, _ := http.NewRequest(http.MethodGet, "http://"+srv.Meta().Addr+"/_internal/health", nil)
	healthReq.Header.Set("Authorization", "Bearer mgmt-remote-secret-999")
	resp, err := http.DefaultClient.Do(healthReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health with mgmt secret in safe mode = %d, want 200", resp.StatusCode)
	}

	reloadReq, _ := http.NewRequest(http.MethodPost, "http://"+srv.Meta().Addr+"/_internal/reload", nil)
	reloadReq.Header.Set("Authorization", "Bearer mgmt-remote-secret-999")
	resp, err = http.DefaultClient.Do(reloadReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("remote mutation in safe mode = %d, want 403", resp.StatusCode)
	}

	// 5 failed auth attempts trigger 30-minute IP ban (429 with Retry-After).
	for i := range 5 {
		badReq, _ := http.NewRequest(http.MethodGet, "http://"+srv.Meta().Addr+"/_internal/health", nil)
		badReq.Header.Set("Authorization", "Bearer wrong-guess")
		r, err := http.DefaultClient.Do(badReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if i < 4 && r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401", i+1, r.StatusCode)
		}
		if i == 4 && (r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "") {
			t.Fatalf("5th failure status = %d retry-after=%q, want 429 with Retry-After", r.StatusCode, r.Header.Get("Retry-After"))
		}
	}

	// Even a valid secret is blocked while banned, and unblocked after 31 minutes.
	validBlocked, _ := http.NewRequest(http.MethodGet, "http://"+srv.Meta().Addr+"/_internal/health", nil)
	validBlocked.Header.Set("Authorization", "Bearer mgmt-remote-secret-999")
	r, err := http.DefaultClient.Do(validBlocked)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("banned IP allowed valid token: status=%d, want 429", r.StatusCode)
	}

	mu.Lock()
	now = now.Add(31 * time.Minute)
	mu.Unlock()
	validAfter, _ := http.NewRequest(http.MethodGet, "http://"+srv.Meta().Addr+"/_internal/health", nil)
	validAfter.Header.Set("Authorization", "Bearer mgmt-remote-secret-999")
	r, err = http.DefaultClient.Do(validAfter)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("IP still blocked after ban expiry: status=%d, want 200", r.StatusCode)
	}

	// P1-6: UpdateManagementConfig rejects weak/whitespace/client-prefixed secrets
	// without mutating active secret or safe_mode, then rotates cleanly on valid secret.
	for _, invalid := range []string{"short-15-chars!", "   ", "tea_sk_aaaaaaaaaaaaaaaa"} {
		safe, err := srv.UpdateManagementConfig(invalid, false)
		if err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
			t.Fatalf("UpdateManagementConfig(%q) = (safe=%v, err=%v), want ExitSecurity", invalid, safe, err)
		}
		if strings.Contains(err.Error(), invalid) {
			t.Fatalf("UpdateManagementConfig error echoed secret %q: %q", invalid, err.Error())
		}
		if !safe || !srv.EffectiveSafeMode() {
			t.Fatalf("UpdateManagementConfig(%q) mutated safe_mode: safe=%v effective=%v, want true", invalid, safe, srv.EffectiveSafeMode())
		}
	}
	stillValidReq, _ := http.NewRequest(http.MethodGet, "http://"+srv.Meta().Addr+"/_internal/health", nil)
	stillValidReq.Header.Set("Authorization", "Bearer mgmt-remote-secret-999")
	r, err = http.DefaultClient.Do(stillValidReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("previous management secret stopped working after rejected UpdateManagementConfig: status=%d, want 200", r.StatusCode)
	}

	if safe, err := srv.UpdateManagementConfig("rotated-secret-2026", false); err != nil || safe {
		t.Fatalf("UpdateManagementConfig valid rotation = (safe=%v, err=%v), want (false, nil)", safe, err)
	}
	rotReq, _ := http.NewRequest(http.MethodPost, "http://"+srv.Meta().Addr+"/_internal/reload", nil)
	rotReq.Header.Set("Authorization", "Bearer rotated-secret-2026")
	r, err = http.DefaultClient.Do(rotReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("rotated secret mutation after disabling safe mode = %d, want 200", r.StatusCode)
	}
}

func TestDaemonAllowRemoteLoopbackControlAndFastSSEShutdown(t *testing.T) {
	home := t.TempDir()
	sseCloseCh := make(chan struct{})
	sseReady := make(chan struct{})

	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:         home,
		ListenAddr:      "0.0.0.0:0",
		AllowRemote:     true,
		Version:         "0.4.0-remote",
		ShutdownTimeout: 5 * time.Second,
		OnReload:        func(context.Context) (bool, error) { return true, nil },
		OnCooldownReset: func(string, string, string) int { return 2 },
		OnBeforeShutdown: func() {
			select {
			case <-sseCloseCh:
			default:
				close(sseCloseCh)
			}
		},
		BuildHandler: func(string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/tea-ai/events" {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("event: snapshot\ndata: {}\n\n"))
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					select {
					case <-sseReady:
					default:
						close(sseReady)
					}
					select {
					case <-sseCloseCh:
					case <-r.Context().Done():
					}
					return
				}
				w.WriteHeader(http.StatusNotFound)
			})
		},
	})
	if err != nil {
		t.Fatalf("Start with AllowRemote 0.0.0.0:0 failed: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	// P0-2: daemon.json must keep loopback invariant so Probe, ReloadRunning, ResetCooldown, StopRunning all work.
	if !daemon.IsLoopbackListenAddr(srv.Meta().Addr) {
		t.Fatalf("daemon.json addr %q is not loopback", srv.Meta().Addr)
	}
	health, meta, err := daemon.Probe(context.Background(), home)
	if err != nil || health == nil || meta == nil || health.Version != "0.4.0-remote" {
		t.Fatalf("Probe failed in remote mode: health=%+v meta=%+v err=%v", health, meta, err)
	}
	reloaded, err := daemon.ReloadRunning(context.Background(), home)
	if err != nil || !reloaded {
		t.Fatalf("ReloadRunning failed in remote mode: reloaded=%v err=%v", reloaded, err)
	}
	cleared, err := daemon.ResetCooldown(context.Background(), home, "", "", "")
	if err != nil || cleared != 2 {
		t.Fatalf("ResetCooldown failed in remote mode: cleared=%d err=%v", cleared, err)
	}

	// P1-4: active SSE connection must close promptly on Shutdown via OnBeforeShutdown (<< 5s ShutdownTimeout).
	sseReq, _ := http.NewRequest(http.MethodGet, "http://"+meta.Addr+"/v1/tea-ai/events", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	line, err := bufio.NewReader(sseResp.Body).ReadString('\n')
	if err != nil || !strings.Contains(line, "event: snapshot") {
		t.Fatalf("unexpected SSE first line: %q err=%v", line, err)
	}
	<-sseReady

	start := time.Now()
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown with active SSE failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
		t.Fatalf("Shutdown blocked on active SSE for %v (want < 1.5s)", elapsed)
	}
}

func TestDaemonConfigETagCASAndWebUIRouting(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	initial := config.DefaultConfig()
	if err := config.SaveFile(cfgPath, initial); err != nil {
		t.Fatal(err)
	}

	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:          home,
		ListenAddr:       "127.0.0.1:0",
		Version:          "0.6.0-test",
		ManagementSecret: "mgmt-cas-secret-1",
		SafeMode:         true,
		WebUIHandler:     webui.NewHandler(),
		OnConfigRead:     func(context.Context) ([]byte, string, error) { return config.ReadRawWithETag(cfgPath) },
		OnConfigWrite: func(_ context.Context, ifMatch string, raw []byte) (string, error) {
			_, etag, err := config.SaveRawCAS(cfgPath, ifMatch, raw, nil)
			return etag, err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	base := "http://" + srv.Meta().Addr
	noRedir := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	// 1. /ui redirects to /ui/, and /ui/ serves embedded HTML with CSP.
	rUI, err := noRedir.Get(base + "/ui")
	if err != nil {
		t.Fatal(err)
	}
	_ = rUI.Body.Close()
	if rUI.StatusCode != http.StatusTemporaryRedirect || rUI.Header.Get("Location") != "/ui/" {
		t.Fatalf("GET /ui = %d loc=%q, want 307 /ui/", rUI.StatusCode, rUI.Header.Get("Location"))
	}
	rIdx, err := noRedir.Get(base + "/ui/")
	if err != nil {
		t.Fatal(err)
	}
	_ = rIdx.Body.Close()
	if rIdx.StatusCode != http.StatusOK || !strings.Contains(rIdx.Header.Get("Content-Security-Policy"), "default-src 'self'") {
		t.Fatalf("GET /ui/ = %d csp=%q", rIdx.StatusCode, rIdx.Header.Get("Content-Security-Policy"))
	}

	// 2. GET /_internal/config returns strong ETag.
	getReq, _ := http.NewRequest(http.MethodGet, base+"/_internal/config", nil)
	getReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = getResp.Body.Close()
	etag := getResp.Header.Get("ETag")
	if getResp.StatusCode != http.StatusOK || !strings.HasPrefix(etag, `"sha256:`) {
		t.Fatalf("GET /_internal/config = %d etag=%q", getResp.StatusCode, etag)
	}

	// 3. PUT without If-Match -> 428; PUT with stale If-Match -> 412; remote mgmt secret in safe_mode -> 403.
	validYAML := "version: 1\nserver:\n  listen: 127.0.0.1:3435\nproviders:\n  deepseek:\n    preset: deepseek\n    api_key: ${DEEPSEEK_API_KEY}\n"
	putNoMatch, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(validYAML))
	putNoMatch.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	resp, err := http.DefaultClient.Do(putNoMatch)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("PUT without If-Match = %d, want 428", resp.StatusCode)
	}

	putStale, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(validYAML))
	putStale.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	putStale.Header.Set("If-Match", `"sha256:deadbeef"`)
	resp, err = http.DefaultClient.Do(putStale)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("PUT stale If-Match = %d, want 412", resp.StatusCode)
	}

	putSafe, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(validYAML))
	putSafe.Header.Set("Authorization", "Bearer mgmt-cas-secret-1")
	putSafe.Header.Set("If-Match", etag)
	resp, err = http.DefaultClient.Do(putSafe)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("PUT with remote mgmt secret in safe_mode = %d, want 403", resp.StatusCode)
	}

	// 4. PUT with plaintext secret fails validation (400) and does NOT advance ETag.
	badYAML := "version: 1\nproviders:\n  deepseek:\n    preset: deepseek\n    api_key: sk-raw-plaintext-forbidden\n"
	putBad, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(badYAML))
	putBad.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	putBad.Header.Set("If-Match", etag)
	resp, err = http.DefaultClient.Do(putBad)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("PUT plaintext secret = %d, want 400", resp.StatusCode)
	}

	// 5. PUT with matching If-Match succeeds (200) and advances ETag; reusing old ETag returns 412.
	putOK, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(validYAML))
	putOK.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	putOK.Header.Set("If-Match", etag)
	resp, err = http.DefaultClient.Do(putOK)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	newETag := resp.Header.Get("ETag")
	if resp.StatusCode != http.StatusOK || newETag == "" || newETag == etag {
		t.Fatalf("PUT valid = %d old=%q new=%q", resp.StatusCode, etag, newETag)
	}

	putReplay, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(validYAML))
	putReplay.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	putReplay.Header.Set("If-Match", etag)
	resp, err = http.DefaultClient.Do(putReplay)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("reused stale ETag = %d, want 412", resp.StatusCode)
	}
}

func TestDaemonReverseProxyLoopbackIsolationAndTrustedProxiesIPBan(t *testing.T) {
	home := t.TempDir()
	cfg := config.DefaultConfig()
	cfg.Server.AllowRemote = true

	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:          home,
		ListenAddr:       "127.0.0.1:0",
		AllowRemote:      true,
		ManagementSecret: "mgmt-proxy-secret",
		TrustedProxies:   []string{"::ffff:127.0.0.1/128", "::1/128"},
		Version:          "0.6.1-proxy",
		OnReload:         func(context.Context) (bool, error) { return true, nil },
		BuildHandler: func(token string) http.Handler {
			return gateway.NewHandler(gateway.Options{
				Snapshot:  config.NewSnapshot(cfg),
				AuthToken: token,
				Version:   "0.6.1-proxy",
			})
		},
	})
	if err != nil {
		t.Fatalf("Start reverse-proxy loopback with AllowRemote failed: %v", err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	publicAddr := srv.ListenAddr()
	ctrlAddr := srv.Meta().Addr
	if publicAddr == ctrlAddr {
		t.Fatalf("allow_remote loopback must allocate distinct control socket: public=%q ctrl=%q", publicAddr, ctrlAddr)
	}

	// 1. Public reverse-proxied listener MUST REJECT daemon.json local token on BOTH /_internal/health AND real gateway /v1/models,
	//    while dedicated ctrlListener accepts daemon.json token on /v1/models.
	for _, path := range []string{"/_internal/health", "/v1/models"} {
		pubReq, _ := http.NewRequest(http.MethodGet, "http://"+publicAddr+path, nil)
		pubReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
		pubReq.Header.Set("X-Forwarded-For", "198.51.100.44")
		resp, err := http.DefaultClient.Do(pubReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("public reverse-proxied listener accepted daemon.json token on %s: status=%d, want 401", path, resp.StatusCode)
		}
	}
	ctrlModelsReq, _ := http.NewRequest(http.MethodGet, "http://"+ctrlAddr+"/v1/models", nil)
	ctrlModelsReq.Header.Set("Authorization", "Bearer "+srv.Meta().Token)
	ctrlResp, err := http.DefaultClient.Do(ctrlModelsReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = ctrlResp.Body.Close()
	if ctrlResp.StatusCode != http.StatusOK {
		t.Fatalf("dedicated ctrlListener rejected daemon.json token on /v1/models: status=%d, want 200", ctrlResp.StatusCode)
	}

	// 2. 5 failed guesses from attacker IP 203.0.113.7 (including IP:port XFF format & forged leftmost XFF)
	//    ban ONLY 203.0.113.7, NOT another real client 203.0.113.8 and NOT local CLI on ctrlListener.
	for i := range 5 {
		badReq, _ := http.NewRequest(http.MethodGet, "http://"+publicAddr+"/_internal/health", nil)
		badReq.Header.Set("Authorization", "Bearer wrong")
		badReq.Header.Set("X-Forwarded-For", "198.51.100.1, 203.0.113.7:54321")
		r, err := http.DefaultClient.Do(badReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if i == 4 && r.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("5th failure from 203.0.113.7 = %d, want 429", r.StatusCode)
		}
	}

	// Attacker rotating forged X-Real-IP with malformed/zone XFF cannot bypass IP ban (falls back to peer IP, never X-Real-IP).
	for i := range 5 {
		xrealReq, _ := http.NewRequest(http.MethodGet, "http://"+publicAddr+"/_internal/health", nil)
		xrealReq.Header.Set("Authorization", "Bearer wrong")
		xrealReq.Header.Set("X-Forwarded-For", "2001:db8::1%eth0")
		xrealReq.Header.Set("X-Real-IP", "198.51.100."+string(rune('1'+i)))
		r, err := http.DefaultClient.Do(xrealReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if i == 4 && r.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("X-Real-IP / IPv6 zone rotation bypassed IP ban: 5th status=%d, want 429", r.StatusCode)
		}
	}

	// Same attacker trying to spoof another leftmost XFF still gets banned because rightmost untrusted hop is 203.0.113.7.
	spoofReq, _ := http.NewRequest(http.MethodGet, "http://"+publicAddr+"/_internal/health", nil)
	spoofReq.Header.Set("Authorization", "Bearer mgmt-proxy-secret")
	spoofReq.Header.Set("X-Forwarded-For", "192.0.2.99, 203.0.113.7")
	r, err := http.DefaultClient.Do(spoofReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("banned attacker bypassed IP ban via forged leftmost XFF: status=%d, want 429", r.StatusCode)
	}

	// Legitimate client 203.0.113.8 through the same local proxy succeeds.
	otherClientReq, _ := http.NewRequest(http.MethodGet, "http://"+publicAddr+"/_internal/health", nil)
	otherClientReq.Header.Set("Authorization", "Bearer mgmt-proxy-secret")
	otherClientReq.Header.Set("X-Forwarded-For", "203.0.113.8")
	r, err = http.DefaultClient.Do(otherClientReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("unrelated client behind proxy was banned: status=%d, want 200", r.StatusCode)
	}

	// Local CLI via daemon.json (ctrlListener) remains completely unaffected.
	if reloaded, err := daemon.ReloadRunning(context.Background(), home); err != nil || !reloaded {
		t.Fatalf("local CLI ReloadRunning failed while public IP banned: reloaded=%v err=%v", reloaded, err)
	}

	// 3. Even if trusted_proxies is cleared and 127.0.0.1 is banned on the public listener,
	//    local CLI on the dedicated ctrlListener stays unbanned and safe_mode auto-enables when secret is removed.
	if safe, err := srv.UpdateManagementConfig("", false, []string{}); err != nil || !safe {
		t.Fatalf("allow_remote loopback with empty management_secret must auto-enable safe_mode: safe=%v err=%v", safe, err)
	}
	for i := range 5 {
		badReq, _ := http.NewRequest(http.MethodGet, "http://"+publicAddr+"/_internal/health", nil)
		badReq.Header.Set("Authorization", "Bearer bad")
		r, err := http.DefaultClient.Do(badReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = r.Body.Close()
		if i == 4 && r.StatusCode != http.StatusTooManyRequests {
			t.Fatalf("5th failure without trusted_proxies = %d, want 429", r.StatusCode)
		}
	}
	if health, _, err := daemon.Probe(context.Background(), home); err != nil || health == nil || health.Status != "ok" {
		t.Fatalf("local CLI Probe locked out by public listener 127.0.0.1 ban: health=%+v err=%v", health, err)
	}
}

func TestIPBanTrackerHardCapPreservesActiveBansAndRecoversAfterExpiry(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tracker := daemon.NewIPBanTracker(func() time.Time { return now })

	// Fill tracker with 4096 actively banned IPs.
	for i := range 4096 {
		ip := fmt.Sprintf("10.%d.%d.%d", (i>>16)&0xff, (i>>8)&0xff, i&0xff)
		for range 5 {
			tracker.RecordFailure(ip)
		}
	}
	// Attack A: untracked IP #4097 cannot brute-force past 5 strikes; 5th trips shared overflow ban visible to IsBanned.
	for i := range 4 {
		if banned, _ := tracker.RecordFailure("198.51.100.1"); banned {
			t.Fatalf("overflow strike %d unexpectedly banned early", i+1)
		}
	}
	if banned, rem := tracker.RecordFailure("198.51.100.1"); !banned || rem <= 0 {
		t.Fatalf("5th overflow strike = (%v, %v), want banned", banned, rem)
	}
	if banned, _ := tracker.IsBanned("198.51.100.1"); !banned {
		t.Fatalf("saturated overflow ban not enforced by IsBanned")
	}
	if banned, _ := tracker.IsBanned("198.51.100.2"); !banned {
		t.Fatalf("untracked IP bypassed saturated overflow ban in IsBanned")
	}
	// First tracked banned IP must still be banned (never evicted by flood).
	if banned, _ := tracker.IsBanned("10.0.0.0"); !banned {
		t.Fatalf("active ban was evicted during saturation flood")
	}

	// After 31 minutes, expired bans clear and new IPs track normal 5-strike semantics again.
	now = now.Add(31 * time.Minute)
	if banned, _ := tracker.IsBanned("203.0.113.201"); banned {
		t.Fatalf("overflow ban did not expire after 31 minutes")
	}
	if banned, _ := tracker.RecordFailure("203.0.113.201"); banned {
		t.Fatalf("first failure after ban expiry unexpectedly banned immediately")
	}

	// Attack B: 4095 active bans + 2 alternating IPs (A & B) must not ping-pong evict each other.
	tracker2 := daemon.NewIPBanTracker(func() time.Time { return now })
	for i := range 4095 {
		ip := fmt.Sprintf("10.%d.%d.%d", (i>>16)&0xff, (i>>8)&0xff, i&0xff)
		for range 5 {
			tracker2.RecordFailure(ip)
		}
	}
	for range 5 {
		tracker2.RecordFailure("203.0.113.10")
		tracker2.RecordFailure("203.0.113.11")
	}
	if banned, _ := tracker2.IsBanned("203.0.113.10"); !banned {
		t.Fatalf("alternating IP A evaded ban under 4095+2 ping-pong")
	}
	if banned, _ := tracker2.IsBanned("203.0.113.11"); !banned {
		t.Fatalf("alternating IP B evaded ban under 4095+2 ping-pong")
	}
}

func TestIsLoopbackListenAddrUnmapsIPv4MappedIPv6(t *testing.T) {
	if !daemon.IsLoopbackListenAddr("[::ffff:127.0.0.1]:3435") {
		t.Fatalf("expected [::ffff:127.0.0.1]:3435 to be loopback")
	}
	if !config.IsLoopbackEndpoint("http://[::ffff:127.0.0.1]:8317/v1") {
		t.Fatalf("expected http://[::ffff:127.0.0.1]:8317/v1 to be loopback")
	}
	if !config.IsLoopbackHost("::ffff:127.0.0.1") {
		t.Fatalf("expected ::ffff:127.0.0.1 to be loopback host")
	}
}

func TestStartRejectsWeakWhitespaceAndClientPrefixedManagementSecret(t *testing.T) {
	cases := []struct {
		name   string
		secret string
	}{
		{name: "15-byte weak secret", secret: "short-15-chars!"},
		{name: "whitespace-only secret", secret: "   "},
		{name: "client key prefixed secret", secret: "tea_sk_aaaaaaaaaaaaaaaa"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, err := daemon.Start(context.Background(), daemon.StartOptions{
				HomeDir:          t.TempDir(),
				ListenAddr:       "127.0.0.1:0",
				Version:          "test",
				ManagementSecret: tc.secret,
			})
			if srv != nil {
				_ = srv.Shutdown(context.Background())
			}
			if err == nil {
				t.Fatalf("daemon.Start accepted invalid management_secret (%s), want ExitSecurity error", tc.name)
			}
			if code := foundation.ExitCode(err); code != foundation.ExitSecurity {
				t.Fatalf("daemon.Start exit code = %d (err=%v), want ExitSecurity (%d)", code, err, foundation.ExitSecurity)
			}
			if strings.Contains(err.Error(), tc.secret) {
				t.Fatalf("error message echoed management_secret: %q", err.Error())
			}
		})
	}
}

func TestHealthReportsCanMutateByCallerChannel(t *testing.T) {
	const mgmtSecret = "valid-remote-mgmt-secret-16"
	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:          t.TempDir(),
		ListenAddr:       "127.0.0.1:0",
		AllowRemote:      true,
		SafeMode:         true,
		ManagementSecret: mgmtSecret,
		Version:          "test",
	})
	if err != nil {
		t.Fatalf("daemon.Start failed: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{}}
	defer func() {
		client.CloseIdleConnections()
		_ = srv.Shutdown(context.Background())
	}()

	if srv.Meta().Addr == srv.ListenAddr() {
		t.Fatalf("expected distinct loopback control channel and public listener, both %q", srv.ListenAddr())
	}

	assertHealthCaps := func(t *testing.T, addr, bearer string, wantCanMutate, wantSafeMode bool) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+addr+"/_internal/health", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			t.Fatalf("read /_internal/health body: %v", readErr)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /_internal/health status = %d, want 200 (body=%s)", resp.StatusCode, string(raw))
		}
		var payload map[string]any
		if err := json.Unmarshal(raw, &payload); err != nil {
			t.Fatalf("unmarshal /_internal/health JSON: %v (raw=%s)", err, string(raw))
		}
		gotCanMutateRaw, ok := payload["can_mutate"]
		if !ok {
			t.Fatalf("/_internal/health JSON missing explicit key %q: %s", "can_mutate", string(raw))
		}
		gotCanMutate, ok := gotCanMutateRaw.(bool)
		if !ok || gotCanMutate != wantCanMutate {
			t.Fatalf("/_internal/health can_mutate = %#v, want %v (raw=%s)", gotCanMutateRaw, wantCanMutate, string(raw))
		}
		gotSafeModeRaw, ok := payload["safe_mode"]
		if !ok {
			t.Fatalf("/_internal/health JSON missing key %q: %s", "safe_mode", string(raw))
		}
		gotSafeMode, ok := gotSafeModeRaw.(bool)
		if !ok || gotSafeMode != wantSafeMode {
			t.Fatalf("/_internal/health safe_mode = %#v, want %v (raw=%s)", gotSafeModeRaw, wantSafeMode, string(raw))
		}
	}

	t.Run("loopback control channel allows mutation despite safe_mode", func(t *testing.T) {
		assertHealthCaps(t, srv.Meta().Addr, srv.Meta().Token, true, true)
	})
	t.Run("public management secret disables mutation in safe_mode", func(t *testing.T) {
		assertHealthCaps(t, srv.ListenAddr(), mgmtSecret, false, true)
	})
}
