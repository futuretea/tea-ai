package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/cli"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/store"
)

func TestCLIProviderAddEncryptedFileVaultAndDoctorJSON(t *testing.T) {
	home := t.TempDir()
	passFile := filepath.Join(t.TempDir(), "vault.pass")
	if err := os.WriteFile(passFile, []byte("e2e-test-passphrase\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envMap := map[string]string{
		"TEA_AI_HOME":                home,
		"TEA_AI_CREDENTIAL_STORE":    "encrypted-file",
		"TEA_AI_VAULT_PASSPHRASE_FILE": passFile,
	}
	getenv := func(k string) string { return envMap[k] }

	// S1: provider add --api-key-stdin --json stores vault ref, never leaks key.
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), []string{"provider", "add", "deepseek", "--api-key-stdin", "--json"}, cli.IO{
		Stdin:  strings.NewReader("sk-super-secret-deepseek-value\n"),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: getenv,
	})
	if code != foundation.ExitOK {
		t.Fatalf("provider add exit=%d stderr=%s", code, stderr.String())
	}
	if strings.Contains(stdout.String(), "sk-super-secret-deepseek-value") || strings.Contains(stderr.String(), "sk-super-secret-deepseek-value") {
		t.Fatalf("plaintext secret leaked in CLI output")
	}
	cfgRaw, err := os.ReadFile(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cfgRaw), "sk-super-secret-deepseek-value") || !strings.Contains(string(cfgRaw), "vault:deepseek/default") {
		t.Fatalf("unexpected config.yaml:\n%s", string(cfgRaw))
	}

	// S7 (healthy): doctor --json exits 0 with pure JSON stdout.
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), []string{"doctor", "--json"}, cli.IO{
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: getenv,
	})
	if code != foundation.ExitOK || stderr.Len() != 0 {
		t.Fatalf("doctor exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("doctor stdout invalid JSON: %v (%s)", err, stdout.String())
	}
	if report["provider_count"] != float64(1) {
		t.Fatalf("doctor report = %+v", report)
	}

	// S7 (corrupt config): doctor --json exits non-zero, stdout empty, stderr structured JSON.
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte("version: 1\nbad_key: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), []string{"doctor", "--json"}, cli.IO{
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: getenv,
	})
	if code == foundation.ExitOK || stdout.Len() != 0 {
		t.Fatalf("corrupt doctor expected non-zero and empty stdout; code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
	var errEnv struct {
		Error struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stderr.Bytes(), &errEnv); err != nil || errEnv.Error.Code == 0 {
		t.Fatalf("corrupt doctor stderr invalid JSON error envelope: %q", stderr.String())
	}
}

func TestCLIProviderTestFailsOnUpstream401AndDoctorFailsWrongPassphrase(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid api key"}`))
	}))
	defer upstream.Close()

	home := t.TempDir()
	passFile := filepath.Join(t.TempDir(), "pass.txt")
	if err := os.WriteFile(passFile, []byte("good-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badPassFile := filepath.Join(t.TempDir(), "bad-pass.txt")
	if err := os.WriteFile(badPassFile, []byte("wrong-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envGood := func(k string) string {
		switch k {
		case "TEA_AI_HOME":
			return home
		case "TEA_AI_CREDENTIAL_STORE":
			return "encrypted-file"
		case "TEA_AI_VAULT_PASSPHRASE_FILE":
			return passFile
		default:
			return ""
		}
	}
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), []string{"provider", "add", "openai", "--chat-url", upstream.URL + "/v1", "--api-key-stdin", "--json"}, cli.IO{
		Stdin:  strings.NewReader("sk-bad-key-123456\n"),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: envGood,
	})
	if code != foundation.ExitOK {
		t.Fatalf("provider add failed: code=%d stderr=%s", code, stderr.String())
	}

	// provider test must NOT swallow upstream 401 and must exit with ExitUpstream (2).
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), []string{"provider", "test", "openai", "--json"}, cli.IO{
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: envGood,
	})
	if code != foundation.ExitUpstream || stdout.Len() != 0 {
		t.Fatalf("provider test on 401: code=%d stdout=%q stderr=%q, want ExitUpstream (2)", code, stdout.String(), stderr.String())
	}

	// doctor --json with wrong passphrase must fail closed with ExitSecurity (4) and empty stdout.
	envBad := func(k string) string {
		if k == "TEA_AI_VAULT_PASSPHRASE_FILE" {
			return badPassFile
		}
		return envGood(k)
	}
	stdout.Reset()
	stderr.Reset()
	code = cli.Run(context.Background(), []string{"doctor", "--json"}, cli.IO{
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: envBad,
	})
	if code != foundation.ExitSecurity || stdout.Len() != 0 {
		t.Fatalf("doctor wrong passphrase: code=%d stdout=%q stderr=%q, want ExitSecurity (4)", code, stdout.String(), stderr.String())
	}
}

func TestE2EBinaryDaemonStartProxyAndStop(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary e2e in short mode")
	}
	binName := "tea-ai"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	binPath := filepath.Join(t.TempDir(), binName)
	build := exec.Command("go", "build", "-o", binPath, "../../cmd/tea-ai")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build binary failed: %v\n%s", err, string(out))
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"deepseek-chat"}]}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer sk-upstream-live-987654" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`))
	}))
	defer upstream.Close()

	home := t.TempDir()
	passFile := filepath.Join(t.TempDir(), "pass.txt")
	if err := os.WriteFile(passFile, []byte("e2e-daemon-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseEnv := append(os.Environ(),
		"TEA_AI_HOME="+home,
		"TEA_AI_CREDENTIAL_STORE=encrypted-file",
		"TEA_AI_VAULT_PASSPHRASE_FILE="+passFile,
	)

	runBin := func(stdin string, args ...string) (string, string) {
		t.Helper()
		cmd := exec.Command(binPath, args...)
		cmd.Env = baseEnv
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Run(); err != nil {
			t.Fatalf("tea-ai %v failed: %v\nstdout=%s\nstderr=%s", args, err, outBuf.String(), errBuf.String())
		}
		return outBuf.String(), errBuf.String()
	}

	runBin("", "init", "--listen", "127.0.0.1:0", "--json")
	runBin("sk-upstream-live-987654\n", "provider", "add", "deepseek", "--chat-url", upstream.URL+"/v1", "--api-key-stdin", "--json")

	// S6: daemon start -> idempotent second start -> authenticated proxy -> stop.
	startOut1, _ := runBin("", "daemon", "start", "--json")
	var st1 struct {
		Running bool   `json:"running"`
		PID     int    `json:"pid"`
		Addr    string `json:"addr"`
	}
	if err := json.Unmarshal([]byte(startOut1), &st1); err != nil || !st1.Running || st1.PID == 0 {
		t.Fatalf("daemon start #1 unexpected output: %s", startOut1)
	}
	defer func() { _, _ = daemon.StopRunning(context.Background(), home) }()

	startOut2, _ := runBin("", "daemon", "start", "--json")
	var st2 struct {
		PID     int  `json:"pid"`
		Started bool `json:"started"`
	}
	if err := json.Unmarshal([]byte(startOut2), &st2); err != nil || st2.PID != st1.PID || st2.Started {
		t.Fatalf("daemon start #2 did not reuse PID: st1=%+v st2=%+v", st1, st2)
	}

	meta, err := daemon.ReadMeta(home)
	if err != nil {
		t.Fatalf("ReadMeta failed: %v", err)
	}
	if strings.Contains(startOut1, meta.Token) {
		t.Fatalf("daemon start leaked bearer token to stdout")
	}

	// Unauthenticated request -> 401.
	respUnauth, err := http.Get("http://" + meta.Addr + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	_ = respUnauth.Body.Close()
	if respUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth /v1/models = %d, want 401", respUnauth.StatusCode)
	}

	// Authenticated chat completions proxy through detached daemon unlocked via stdin bootstrap frame.
	chatReq, _ := http.NewRequest(http.MethodPost, "http://"+meta.Addr+"/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-chat","messages":[]}`))
	chatReq.Header.Set("Authorization", "Bearer "+meta.Token)
	chatReq.Header.Set("Content-Type", "application/json")
	chatResp, err := http.DefaultClient.Do(chatReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = chatResp.Body.Close()
	if chatResp.StatusCode != http.StatusOK {
		t.Fatalf("proxied /v1/chat/completions = %d, want 200", chatResp.StatusCode)
	}

	modelsOut, _ := runBin("", "models", "--json")
	if !strings.Contains(modelsOut, "deepseek/deepseek-chat") {
		t.Fatalf("models --json missing deepseek/deepseek-chat: %s", modelsOut)
	}

	// P0-2: daemon restart must drain cleanly and start a fresh PID without lock contention.
	restartOut, _ := runBin("", "daemon", "restart", "--json")
	var st3 struct {
		Running bool `json:"running"`
		Started bool `json:"started"`
		PID     int  `json:"pid"`
	}
	if err := json.Unmarshal([]byte(restartOut), &st3); err != nil || !st3.Running || !st3.Started || st3.PID == st1.PID {
		t.Fatalf("daemon restart unexpected output: %s (old pid=%d)", restartOut, st1.PID)
	}

	// S7: provider key add -> group add -> daemon reload -> call group/<id> -> cooldown reset.
	runBin("sk-backup-live-222222\n", "provider", "key", "add", "deepseek", "k2", "--api-key-stdin", "--weight", "2", "--json")
	runBin("", "group", "add", "coding", "--strategy", "rotate", "--member", "deepseek/deepseek-chat#default", "--member", "deepseek/deepseek-chat#k2", "--json")
	reloadOut, _ := runBin("", "daemon", "reload", "--json")
	if !strings.Contains(reloadOut, `"reloaded": true`) {
		t.Fatalf("daemon reload unexpected output: %s", reloadOut)
	}
	meta2, err := daemon.ReadMeta(home)
	if err != nil {
		t.Fatalf("ReadMeta after restart failed: %v", err)
	}
	// First call uses default key (200), second call tries k2 (upstream returns 401 -> fails over to default!).
	for range 2 {
		gReq, _ := http.NewRequest(http.MethodPost, "http://"+meta2.Addr+"/v1/chat/completions", strings.NewReader(`{"model":"group/coding","messages":[]}`))
		gReq.Header.Set("Authorization", "Bearer "+meta2.Token)
		gResp, err := http.DefaultClient.Do(gReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = gResp.Body.Close()
		if gResp.StatusCode != http.StatusOK {
			t.Fatalf("group/coding call status = %d, want 200", gResp.StatusCode)
		}
	}
	resetOut, _ := runBin("", "cooldown", "reset", "--json")
	if !strings.Contains(resetOut, `"cleared":`) {
		t.Fatalf("cooldown reset unexpected output: %s", resetOut)
	}

	stopOut, _ := runBin("", "daemon", "stop", "--json")
	if !strings.Contains(stopOut, `"stopped": true`) {
		t.Fatalf("daemon stop unexpected output: %s", stopOut)
	}
}

func TestCLIDaemonStartWrongPassphraseFailsImmediatelyWithExitSecurity(t *testing.T) {
	home := t.TempDir()
	goodPass := filepath.Join(t.TempDir(), "good.pass")
	badPass := filepath.Join(t.TempDir(), "bad.pass")
	if err := os.WriteFile(goodPass, []byte("right-secret-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badPass, []byte("wrong-secret-pass\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	envFor := func(pf string) func(string) string {
		return func(k string) string {
			switch k {
			case "TEA_AI_HOME":
				return home
			case "TEA_AI_CREDENTIAL_STORE":
				return "encrypted-file"
			case "TEA_AI_VAULT_PASSPHRASE_FILE":
				return pf
			default:
				return ""
			}
		}
	}
	var out, errBuf bytes.Buffer
	code := cli.Run(context.Background(), []string{"provider", "add", "deepseek", "--api-key-stdin", "--json"}, cli.IO{
		Stdin:  strings.NewReader("sk-test-key-999999\n"),
		Stdout: &out,
		Stderr: &errBuf,
		Getenv: envFor(goodPass),
	})
	if code != foundation.ExitOK {
		t.Fatalf("provider add failed: code=%d stderr=%s", code, errBuf.String())
	}

	// S6: daemon start with wrong passphrase must fail closed immediately with ExitSecurity (4).
	out.Reset()
	errBuf.Reset()
	code = cli.Run(context.Background(), []string{"daemon", "start", "--json"}, cli.IO{
		Stdout: &out,
		Stderr: &errBuf,
		Getenv: envFor(badPass),
	})
	if code != foundation.ExitSecurity || out.Len() != 0 {
		t.Fatalf("daemon start wrong passphrase: code=%d stdout=%q stderr=%q, want ExitSecurity (4)", code, out.String(), errBuf.String())
	}
}

func TestCLIKeyManagementAndUsageJSON(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "TEA_AI_HOME" {
			return home
		}
		return ""
	}
	var out, errBuf bytes.Buffer
	code := cli.Run(context.Background(), []string{
		"key", "create", "dev-team",
		"--role", "user",
		"--allow-model", "group/*",
		"--alias", "fast=group/daily",
		"--max-concurrency", "3",
		"--day-tokens", "100000",
		"--day-usd", "2.5",
		"--json",
	}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK {
		t.Fatalf("key create exit=%d stderr=%s", code, errBuf.String())
	}
	var created struct {
		Key struct {
			ID string `json:"id"`
		} `json:"key"`
		APIKey string `json:"api_key"`
	}
	if err := json.Unmarshal(out.Bytes(), &created); err != nil || created.Key.ID == "" || !strings.HasPrefix(created.APIKey, "tea_sk_") {
		t.Fatalf("unexpected key create output: %s", out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = cli.Run(context.Background(), []string{"key", "list", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK || !strings.Contains(out.String(), created.Key.ID) || strings.Contains(out.String(), created.APIKey) {
		t.Fatalf("key list invalid or leaked secret: code=%d out=%s", code, out.String())
	}

	out.Reset()
	errBuf.Reset()
	code = cli.Run(context.Background(), []string{"key", "limit", created.Key.ID, "--day-tokens", "5000", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK {
		t.Fatalf("key limit failed: code=%d out=%s stderr=%s", code, out.String(), errBuf.String())
	}
	var limOut struct {
		Limits struct {
			MaxConcurrency int     `json:"max_concurrency"`
			DayTokens      int64   `json:"day_tokens"`
			DayUSD         float64 `json:"day_usd"`
		} `json:"limits"`
	}
	if err := json.Unmarshal(out.Bytes(), &limOut); err != nil || limOut.Limits.DayTokens != 5000 || limOut.Limits.MaxConcurrency != 3 || limOut.Limits.DayUSD != 2.5 {
		t.Fatalf("key limit did not preserve unvisited caps: err=%v out=%s", err, out.String())
	}

	// Reject NaN USD and trailing positional arguments.
	out.Reset()
	errBuf.Reset()
	code = cli.Run(context.Background(), []string{"key", "limit", created.Key.ID, "--day-usd", "NaN", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitUsage {
		t.Fatalf("key limit NaN exit=%d, want ExitUsage", code)
	}
	out.Reset()
	errBuf.Reset()
	code = cli.Run(context.Background(), []string{"key", "limit", created.Key.ID, "--day-tokens", "100", "extra-arg", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitUsage {
		t.Fatalf("key limit trailing arg exit=%d, want ExitUsage", code)
	}

	out.Reset()
	errBuf.Reset()
	code = cli.Run(context.Background(), []string{"key", "revoke", created.Key.ID, "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK || !strings.Contains(out.String(), created.Key.ID) {
		t.Fatalf("key revoke failed: code=%d out=%s stderr=%s", code, out.String(), errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	code = cli.Run(context.Background(), []string{"usage", "--range", "24h", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK || !strings.Contains(out.String(), `"range": "24h"`) {
		t.Fatalf("usage --json failed: code=%d out=%s stderr=%s", code, out.String(), errBuf.String())
	}
}

func TestCLITopOnceJSONAndLiveCancel(t *testing.T) {
	baseline := runtime.NumGoroutine()
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "TEA_AI_HOME" {
			return home
		}
		return ""
	}
	sseStarted := make(chan struct{})
	srv, err := daemon.Start(context.Background(), daemon.StartOptions{
		HomeDir:    home,
		ListenAddr: "127.0.0.1:0",
		Version:    "0.6.0-top",
		BuildHandler: func(token string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer "+token {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				if r.URL.Path == "/v1/tea-ai/status" {
					w.Header().Set("Content-Type", "application/json")
					shortUntil := time.Now().UTC().Add(400 * time.Millisecond).Format(time.RFC3339Nano)
					payload := fmt.Sprintf(`{"status":"ok","version":"0.6.0-top","uptime_seconds":12,"mode":"local","providers_count":2,"groups_count":1,"cooldowns":[{"provider":"oa","key_id":"k1","model":"gpt-5","reason":"rate_limited","until":%q},{"provider":"oa","key_id":"k2","model":"gpt-5","reason":"rate_limited","until":"2020-01-01T00:00:00Z"}],"in_flight":[],"usage_24h":{"requests":7,"input_tokens":100,"output_tokens":50,"cost_usd":0.0123}}`, shortUntil)
					_, _ = w.Write([]byte(payload))
					return
				}
				if r.URL.Path == "/v1/tea-ai/events" {
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("event: request_done\ndata: {\"type\":\"request_done\",\"provider\":\"deepseek\",\"model\":\"deepseek-chat\",\"status_code\":200}\n\n"))
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					select {
					case <-sseStarted:
					default:
						close(sseStarted)
					}
					<-r.Context().Done()
					return
				}
				w.WriteHeader(http.StatusNotFound)
			})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Shutdown(context.Background()) }()

	// 1. top --once human readable output (verifies sub-500ms cooldown rounds up to 1s, not 0s)
	var out, errBuf bytes.Buffer
	code := cli.Run(context.Background(), []string{"top", "--once"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK || !strings.Contains(out.String(), "0.6.0-top") || !strings.Contains(out.String(), "$0.0123") || !strings.Contains(out.String(), "oa/k1/gpt-5 (rate_limited, 1s remaining)") {
		t.Fatalf("top --once unexpected: code=%d out=%q stderr=%q", code, out.String(), errBuf.String())
	}

	// 2. top --once --json pure JSON output (active cooldown carries remaining_seconds=1; expired omits remaining_seconds)
	out.Reset()
	errBuf.Reset()
	code = cli.Run(context.Background(), []string{"top", "--once", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK || !strings.Contains(out.String(), `"version": "0.6.0-top"`) || !strings.Contains(out.String(), `"remaining_seconds": 1`) || strings.Contains(out.String(), `"remaining_seconds": 0`) {
		t.Fatalf("top --once --json unexpected: code=%d out=%q stderr=%q", code, out.String(), errBuf.String())
	}

	// 3. live top receives SSE event and exits cleanly when context is canceled.
	out.Reset()
	errBuf.Reset()
	liveCtx, cancel := context.WithCancel(context.Background())
	go func() {
		<-sseStarted
		cancel()
	}()
	code = cli.Run(liveCtx, []string{"top"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK {
		t.Fatalf("live top cancel exit=%d stderr=%q", code, errBuf.String())
	}
	_ = srv.Shutdown(context.Background())
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestHotReloadRejectsAllowRemoteAndListenTopologyChange(t *testing.T) {
	home := t.TempDir()
	cfgPath := filepath.Join(home, "config.yaml")
	initYAML := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: false\n"
	if err := os.WriteFile(cfgPath, []byte(initYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		if k == "TEA_AI_HOME" {
			return home
		}
		return ""
	}
	serveCtx, cancelServe := context.WithCancel(context.Background())
	serveDone := make(chan int, 1)
	go func() {
		serveDone <- cli.Run(serveCtx, []string{"serve"}, cli.IO{
			Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, Getenv: getenv, Version: "0.6.1-test",
		})
	}()
	defer func() {
		cancelServe()
		<-serveDone
	}()

	var meta *daemon.Meta
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, m, err := daemon.Probe(context.Background(), home); err == nil && m != nil {
			meta = m
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if meta == nil {
		t.Fatalf("serve daemon did not become ready within 5s")
	}

	base := "http://" + meta.Addr
	getReq, _ := http.NewRequest(http.MethodGet, base+"/_internal/config", nil)
	getReq.Header.Set("Authorization", "Bearer "+meta.Token)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = getResp.Body.Close()
	etag := getResp.Header.Get("ETag")

	// 1. Hot-reloading server.allow_remote false -> true must be rejected (requires daemon restart).
	flipRemote := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: true\n"
	putReq, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(flipRemote))
	putReq.Header.Set("Authorization", "Bearer "+meta.Token)
	putReq.Header.Set("If-Match", etag)
	putResp, err := http.DefaultClient.Do(putReq)
	if err != nil {
		t.Fatal(err)
	}
	putBody, _ := io.ReadAll(putResp.Body)
	_ = putResp.Body.Close()
	if putResp.StatusCode != http.StatusBadRequest || !strings.Contains(string(putBody), "daemon restart") {
		t.Fatalf("hot-reload allow_remote flip = %d body=%s, want 400 daemon restart", putResp.StatusCode, string(putBody))
	}

	// 2. Hot-reloading server.listen change must also be rejected (requires daemon restart).
	flipListen := "version: 1\nserver:\n  listen: 127.0.0.1:3999\n  allow_remote: false\n"
	putListen, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(flipListen))
	putListen.Header.Set("Authorization", "Bearer "+meta.Token)
	putListen.Header.Set("If-Match", etag)
	listenResp, err := http.DefaultClient.Do(putListen)
	if err != nil {
		t.Fatal(err)
	}
	_ = listenResp.Body.Close()
	if listenResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("hot-reload listen change = %d, want 400", listenResp.StatusCode)
	}

	// 3. Hot-reloading non-topology fields (trusted_proxies) succeeds with 200.
	validUpdate := "version: 1\nserver:\n  listen: 127.0.0.1:0\n  allow_remote: false\n  trusted_proxies:\n    - 127.0.0.1/32\n"
	putOK, _ := http.NewRequest(http.MethodPut, base+"/_internal/config", strings.NewReader(validUpdate))
	putOK.Header.Set("Authorization", "Bearer "+meta.Token)
	putOK.Header.Set("If-Match", etag)
	okResp, err := http.DefaultClient.Do(putOK)
	if err != nil {
		t.Fatal(err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("hot-reload trusted_proxies = %d, want 200", okResp.StatusCode)
	}
}

func TestCLIDoctorDetectsReverseProxyAndPassthroughRiskWarnings(t *testing.T) {
	home := t.TempDir()
	riskyYAML := `version: 1
server:
  listen: 127.0.0.1:3435
  allow_remote: true
providers:
  cpa-raw:
    api_key: none
    endpoints:
      responses: http://127.0.0.1:8317/v1
      anthropic: http://127.0.0.1:8317
  magpie:
    passthrough_only: true
    api_key: none
    endpoints:
      anthropic: http://127.0.0.1:8787
    payload:
      default:
        max_tokens: 4096
  zhipu-coding:
    preset: zhipu-coding
    keys:
      - id: k1
        api_key: ${Z1}
      - id: k2
        api_key: ${Z2}
      - id: k3
        api_key: ${Z3}
groups:
  risky-group:
    strategy: rotate
    bootstrap_timeout_seconds: 15
    members:
      - magpie/claude-sonnet-4-6
  churn-plan:
    strategy: rotate
    affinity:
      mode: off
    members:
      - zhipu-coding/glm-5
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(riskyYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		if k == "TEA_AI_HOME" {
			return home
		}
		return ""
	}
	var out, errBuf bytes.Buffer
	code := cli.Run(context.Background(), []string{"doctor", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK {
		t.Fatalf("doctor --json exited %d stderr=%q", code, errBuf.String())
	}
	var rep struct {
		Warnings []struct {
			Code  string `json:"code"`
			Scope string `json:"scope"`
		} `json:"warnings"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode doctor JSON: %v (%s)", err, out.String())
	}
	codes := make(map[string]bool, len(rep.Warnings))
	for _, w := range rep.Warnings {
		codes[w.Code] = true
	}
	for _, want := range []string{
		"reverse_proxy_missing_trusted_proxies",
		"remote_safe_mode_auto",
		"aggregator_missing_passthrough_only",
		"passthrough_with_payload_rules",
		"coding_plan_multi_key_shared_egress",
		"passthrough_group_session_churn",
		"passthrough_group_short_bootstrap",
		"coding_plan_group_session_churn",
	} {
		if !codes[want] {
			t.Fatalf("doctor missing expected warning %q (got %+v)", want, rep.Warnings)
		}
	}

	// Clean Scenario A config produces zero warnings.
	cleanYAML := `version: 1
server:
  listen: 127.0.0.1:3435
  allow_remote: true
  trusted_proxies:
    - 127.0.0.1/32
  management_secret: ${MGMT_SECRET}
providers:
  cpa:
    passthrough_only: true
    api_key: none
    endpoints:
      responses: http://127.0.0.1:8317/v1
      anthropic: http://127.0.0.1:8317
groups:
  safe-group:
    strategy: order
    bootstrap_timeout_seconds: -1
    members:
      - cpa/gpt-5.4
`
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cleanYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = cli.Run(context.Background(), []string{"doctor", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK {
		t.Fatalf("clean doctor --json exited %d stderr=%q", code, errBuf.String())
	}
	var cleanRep struct {
		Warnings []any `json:"warnings"`
	}
	if err := json.Unmarshal(out.Bytes(), &cleanRep); err != nil {
		t.Fatal(err)
	}
	if len(cleanRep.Warnings) != 0 {
		t.Fatalf("clean Scenario A config emitted unexpected doctor warnings: %+v", cleanRep.Warnings)
	}
}

func TestCLIDoctorCatchesDualVaultMissingSecretAndRemotePresetNone(t *testing.T) {
	// 1. Remote preset + api_key: none without opt-in must be rejected by doctor AND provider key add.
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "TEA_AI_HOME" {
			return home
		}
		return ""
	}
	badPresetYAML := "version: 1\nproviders:\n  openai:\n    preset: openai\n    api_key: none\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(badPresetYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := cli.Run(context.Background(), []string{"doctor", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv}); code != foundation.ExitSecurity {
		t.Fatalf("doctor on remote preset+none exited %d (want ExitSecurity 4), stderr=%q", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.Run(context.Background(), []string{"models", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv}); code != foundation.ExitSecurity {
		t.Fatalf("offline models on remote preset+none exited %d (want ExitSecurity 4), stderr=%q", code, errBuf.String())
	}

	// provider key add --no-auth on remote preset with omitted endpoints must also fail.
	validPresetYAML := "version: 1\nproviders:\n  openai:\n    preset: openai\n    api_key: ${OPENAI_API_KEY}\n"
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(validPresetYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.Run(context.Background(), []string{"provider", "key", "add", "openai", "k2", "--no-auth"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv}); code != foundation.ExitSecurity {
		t.Fatalf("provider key add --no-auth on remote preset exited %d (want ExitSecurity 4), stderr=%q", code, errBuf.String())
	}

	// 2. Dual vault conflict must be detected by doctor even if config.yaml has no vault: refs.
	if err := os.WriteFile(filepath.Join(home, "credentials.enc"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.Run(context.Background(), []string{"doctor", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv}); code != foundation.ExitSecurity {
		t.Fatalf("doctor on conflicting credentials.enc under keychain mode exited %d (want ExitSecurity 4), stderr=%q", code, errBuf.String())
	}

	// 3. Missing vault secret referenced by enabled provider must fail doctor (not report vault: ok).
	home2 := t.TempDir()
	passFile := filepath.Join(home2, "pass.txt")
	if err := os.WriteFile(passFile, []byte("test-pass-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv2 := func(k string) string {
		switch k {
		case "TEA_AI_HOME":
			return home2
		case "TEA_AI_CREDENTIAL_STORE":
			return "encrypted-file"
		case "TEA_AI_VAULT_PASSPHRASE_FILE":
			return passFile
		default:
			return ""
		}
	}
	missingSecretYAML := "version: 1\nproviders:\n  openai:\n    preset: openai\n    api_key: vault:openai/missing\n"
	if err := os.WriteFile(filepath.Join(home2, "config.yaml"), []byte(missingSecretYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.Run(context.Background(), []string{"doctor", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv2}); code != foundation.ExitNotFound {
		t.Fatalf("doctor on missing vault secret exited %d (want ExitNotFound 3), stderr=%q", code, errBuf.String())
	}
}

func TestDisabledProviderVaultRefDoesNotUnlockVault(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" && r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"llama3.2"}]}`)
	}))
	defer upstream.Close()

	home := t.TempDir()
	cfgYAML := fmt.Sprintf(`version: 1
providers:
  ollama:
    api_key: none
    endpoints:
      chat: %s
  disabled-remote:
    enabled: false
    api_key: vault:missing_secret
    endpoints:
      chat: https://api.example.com/v1
`, upstream.URL)
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	// Encrypted-file mode with NO passphrase configured: any attempt to unlock
	// the vault for the disabled provider fails closed with ExitSecurity.
	getenv := func(k string) string {
		switch k {
		case "TEA_AI_HOME":
			return home
		case "TEA_AI_CREDENTIAL_STORE":
			return "encrypted-file"
		default:
			return ""
		}
	}

	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), []string{"provider", "test", "ollama"}, cli.IO{
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: getenv,
	})
	if code != foundation.ExitOK {
		t.Fatalf("provider test ollama exited %d (want 0); stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}

func TestDisabledProviderVaultRefSkipsDoctorModelsAndServeUnlock(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"llama3.2"}]}`)
	}))
	defer upstream.Close()

	home := t.TempDir()
	cfgYAML := fmt.Sprintf(`version: 1
server:
  listen: 127.0.0.1:0
providers:
  ollama:
    api_key: none
    endpoints:
      chat: %s
  disabled-remote:
    enabled: false
    api_key: vault:missing_secret
    endpoints:
      chat: https://api.example.com/v1
`, upstream.URL)
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), []byte(cfgYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		switch k {
		case "TEA_AI_HOME":
			return home
		case "TEA_AI_CREDENTIAL_STORE":
			return "encrypted-file"
		default:
			return ""
		}
	}

	var out, errBuf bytes.Buffer
	if code := cli.Run(context.Background(), []string{"doctor", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv}); code != foundation.ExitOK {
		t.Fatalf("doctor exited %d (want 0); stderr=%q", code, errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := cli.Run(context.Background(), []string{"models", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv}); code != foundation.ExitOK {
		t.Fatalf("models exited %d (want 0); stderr=%q", code, errBuf.String())
	}

	serveCtx, cancelServe := context.WithCancel(context.Background())
	serveDone := make(chan int, 1)
	go func() {
		serveDone <- cli.Run(serveCtx, []string{"serve"}, cli.IO{
			Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: io.Discard, Getenv: getenv, Version: "0.6.1-test",
		})
	}()
	defer func() {
		cancelServe()
		<-serveDone
	}()

	var ready bool
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, meta, err := daemon.Probe(context.Background(), home); err == nil && meta != nil {
			ready = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("serve failed to start with disabled vault provider and no passphrase")
	}
}

func TestDetachedDaemonRejectsMalformedBootstrapFrame(t *testing.T) {
	home := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := cli.Run(context.Background(), []string{"__daemon", "--home", home, "--json"}, cli.IO{
		Stdin:  strings.NewReader("{bad json"),
		Stdout: &stdout,
		Stderr: &stderr,
		Getenv: func(string) string { return "" },
	})
	if code != foundation.ExitUsage || stdout.Len() != 0 {
		t.Fatalf("malformed bootstrap frame exit=%d stdout=%q stderr=%q, want ExitUsage", code, stdout.String(), stderr.String())
	}
}

func TestCLIProviderOutOfBoxAntiBanGuardrailsAndKeyLimitFlags(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "TEA_AI_HOME" {
			return home
		}
		return ""
	}
	run := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		code := cli.Run(context.Background(), args, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
		if code != foundation.ExitOK {
			t.Fatalf("tea-ai %v exited %d stderr=%q", args, code, errBuf.String())
		}
		return out.String()
	}

	run("init", "--json")

	// 1. Coding Plan preset automatically gets safe defaults (conc=2, accounts_at_once=1, min_interval_ms=300).
	kimiJSON := run("provider", "add", "kimi-code", "--api-key-env", "KIMI_KEY", "--json")
	if !strings.Contains(kimiJSON, `"max_concurrency": 2`) || !strings.Contains(kimiJSON, `"accounts_at_once": 1`) || !strings.Contains(kimiJSON, `"min_interval_ms": 300`) {
		t.Fatalf("kimi-code add missing out-of-box guardrails: %s", kimiJSON)
	}

	// 2. Local aggregator proxy auto-enables passthrough_only: true unless explicitly disabled.
	cpaJSON := run("provider", "add", "cpa", "--no-auth", "--responses-url", "http://127.0.0.1:8317/v1", "--anthropic-url", "http://127.0.0.1:8317", "--json")
	if !strings.Contains(cpaJSON, `"passthrough_only": true`) || !strings.Contains(cpaJSON, `"auto_passthrough_only": true`) {
		t.Fatalf("local aggregator add did not auto-enable passthrough_only: %s", cpaJSON)
	}
	cpaOffJSON := run("provider", "add", "cpa-off", "--no-auth", "--passthrough-only=false", "--responses-url", "http://127.0.0.1:8317/v1", "--json")
	if !strings.Contains(cpaOffJSON, `"passthrough_only": false`) {
		t.Fatalf("explicit --passthrough-only=false was not respected: %s", cpaOffJSON)
	}

	// 3. provider key add supports tri-state --max-concurrency, --max-rpm, and --min-interval-ms.
	run("provider", "key", "add", "kimi-code", "k2", "--api-key-env", "KIMI_KEY_2", "--max-concurrency", "1", "--max-rpm", "10", "--min-interval-ms", "500", "--json")
	run("provider", "key", "add", "kimi-code", "k3", "--api-key-env", "KIMI_KEY_3", "--min-interval-ms", "0", "--json")

	cfg, err := config.LoadFile(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if !cfg.Providers["cpa"].PassthroughOnly || cfg.Providers["cpa-off"].PassthroughOnly {
		t.Fatalf("persisted passthrough_only mismatch: cpa=%v cpa-off=%v", cfg.Providers["cpa"].PassthroughOnly, cfg.Providers["cpa-off"].PassthroughOnly)
	}
	keys := cfg.Providers["kimi-code"].Effective().EffectiveKeys()
	if len(keys) != 3 {
		t.Fatalf("kimi-code keys = %+v, want 3", keys)
	}
	if keys[1].MaxConcurrency != 1 || keys[1].MaxRPM != 10 || keys[1].MinIntervalMs != 500 {
		t.Fatalf("k2 tri-state limits mismatch: %+v", keys[1])
	}
	if keys[2].MaxConcurrency != 2 || keys[2].MinIntervalMs != 0 {
		t.Fatalf("k3 tri-state override (inherit conc=2, disable min_interval_ms=0) mismatch: %+v", keys[2])
	}

	// 4. Optional 5h/24h quota guard and uTLS fingerprint flags on provider add & provider key add.
	subJSON := run("provider", "add", "subguard", "--preset", "deepseek", "--api-key-env", "SUB_K1",
		"--max-5h-requests", "80", "--max-rpd", "300", "--max-day-tokens", "250000", "--tls-fingerprint", "chrome", "--json")
	if !strings.Contains(subJSON, `"max_5h_requests": 80`) || !strings.Contains(subJSON, `"tls_fingerprint": "chrome"`) {
		t.Fatalf("provider add quota/tls JSON mismatch: %s", subJSON)
	}
	run("provider", "key", "add", "subguard", "k2", "--api-key-env", "SUB_K2",
		"--max-5h-requests", "40", "--max-rpd", "0", "--max-day-tokens", "100000", "--tls-fingerprint", "firefox", "--json")

	var badOut, badErr bytes.Buffer
	if badCode := cli.Run(context.Background(), []string{"provider", "add", "badtls", "--preset", "openai", "--api-key-env", "K", "--tls-fingerprint", "bogus"}, cli.IO{Stdout: &badOut, Stderr: &badErr, Getenv: getenv}); badCode != foundation.ExitUsage {
		t.Fatalf("invalid --tls-fingerprint exit=%d, want ExitUsage", badCode)
	}

	cfg2, err := config.LoadFile(filepath.Join(home, "config.yaml"))
	if err != nil {
		t.Fatalf("LoadFile after subguard: %v", err)
	}
	subKeys := cfg2.Providers["subguard"].Effective().EffectiveKeys()
	if len(subKeys) != 2 || subKeys[0].Max5hRequests != 80 || subKeys[0].TLSFingerprint != "chrome" ||
		subKeys[1].Max5hRequests != 40 || subKeys[1].MaxRPD != 0 || subKeys[1].MaxDayTokens != 100000 || subKeys[1].TLSFingerprint != "firefox" {
		t.Fatalf("subguard persisted keys mismatch: %+v", subKeys)
	}
}

func TestCLIDaemonLogsReadOnlyFollowRotationAndSanitization(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "TEA_AI_HOME" {
			return home
		}
		return ""
	}

	// 1. Missing log returns exists=false in JSON mode without error.
	var out, errBuf bytes.Buffer
	code := cli.Run(context.Background(), []string{"daemon", "logs", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
	if code != foundation.ExitOK {
		t.Fatalf("daemon logs missing exited %d stderr=%q", code, errBuf.String())
	}
	var emptyResp struct {
		Path   string   `json:"path"`
		Exists bool     `json:"exists"`
		Lines  []string `json:"lines"`
	}
	if err := json.Unmarshal(out.Bytes(), &emptyResp); err != nil || emptyResp.Exists || len(emptyResp.Lines) != 0 {
		t.Fatalf("unexpected missing log JSON: %s (err=%v)", out.String(), err)
	}

	// 2. Combining --follow and --json must fail with ExitUsage.
	out.Reset()
	errBuf.Reset()
	if code := cli.Run(context.Background(), []string{"daemon", "logs", "--follow", "--json"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv}); code != foundation.ExitUsage {
		t.Fatalf("daemon logs --follow --json = %d, want ExitUsage (%d)", code, foundation.ExitUsage)
	}

	// 3. Hold daemon.lock to prove `daemon logs` is strictly read-only and never acquires lock.
	lock, err := paths.AcquireFileLock(filepath.Join(home, "daemon.lock"), true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Unlock() }()

	logPath := paths.LogPath(home)
	if err := paths.AppendPrivateLogLine(logPath, []byte("line-1 \x1b[31mred\x1b[0m")); err != nil {
		t.Fatal(err)
	}
	if err := paths.AppendPrivateLogLine(logPath, []byte("line-2 clean")); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	if code := cli.Run(context.Background(), []string{"daemon", "logs", "--lines", "1"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv}); code != foundation.ExitOK {
		t.Fatalf("daemon logs --lines 1 exited %d stderr=%q", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "line-2 clean" {
		t.Fatalf("daemon logs --lines 1 = %q, want 'line-2 clean'", out.String())
	}

	out.Reset()
	errBuf.Reset()
	if code := cli.Run(context.Background(), []string{"daemon", "logs", "--lines", "5"}, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv}); code != foundation.ExitOK {
		t.Fatalf("daemon logs --lines 5 exited %d stderr=%q", code, errBuf.String())
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Fatalf("daemon logs text mode failed to strip ANSI control char: %q", out.String())
	}

	// 4. --follow must detect rotation (inode change) and keep tailing the new file.
	followCtx, cancel := context.WithCancel(context.Background())
	var followOut syncBuffer
	done := make(chan int, 1)
	go func() {
		done <- cli.Run(followCtx, []string{"daemon", "logs", "--lines", "1", "--follow"}, cli.IO{Stdout: &followOut, Stderr: &errBuf, Getenv: getenv})
	}()

	time.Sleep(180 * time.Millisecond)
	if err := os.Rename(logPath, logPath+".1"); err != nil {
		t.Fatal(err)
	}
	if err := paths.AppendPrivateLogLine(logPath, []byte("after-rotation-entry")); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(followOut.String(), "after-rotation-entry") {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	cancel()
	if gotCode := <-done; gotCode != foundation.ExitOK {
		t.Fatalf("daemon logs --follow exited %d", gotCode)
	}
	if !strings.Contains(followOut.String(), "after-rotation-entry") {
		t.Fatalf("daemon logs --follow missed post-rotation line: %q", followOut.String())
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCLIUsagePruneDryRunDisabledAndLegacyQueryCompat(t *testing.T) {
	home := t.TempDir()
	getenv := func(k string) string {
		if k == "TEA_AI_HOME" {
			return home
		}
		return ""
	}
	cfgPath := filepath.Join(home, "config.yaml")
	if err := paths.AtomicWriteFile(cfgPath, []byte("version: 1\nserver:\n  usage_retention_days: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(store.DBPath(home))
	if err != nil {
		t.Fatal(err)
	}
	ck, _, err := st.CreateClientKey(store.CreateKeyInput{Name: "cli-prune", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	st.RecordUsageAsync(store.UsageRecord{Timestamp: now.AddDate(0, 0, -100).Unix(), ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 600, CostUSD: 0.60})
	st.RecordUsageAsync(store.UsageRecord{Timestamp: now.Add(-1 * time.Hour).Unix(), ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 100, CostUSD: 0.10})
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	runJSON := func(args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		code := cli.Run(context.Background(), args, cli.IO{Stdout: &out, Stderr: &errBuf, Getenv: getenv})
		if code != foundation.ExitOK {
			t.Fatalf("tea-ai %v exited %d stderr=%q", args, code, errBuf.String())
		}
		return out.String()
	}

	// 1. Retention=0 with no --older-than skips cleanly.
	skipOut := runJSON("usage", "prune", "--json")
	if !strings.Contains(skipOut, `"skipped": true`) || !strings.Contains(skipOut, `"retention_disabled"`) {
		t.Fatalf("expected skipped JSON when retention=0, got: %s", skipOut)
	}

	// 2. --older-than < 35d rejected with ExitUsage.
	var badOut, badErr bytes.Buffer
	if code := cli.Run(context.Background(), []string{"usage", "prune", "--older-than", "10d"}, cli.IO{Stdout: &badOut, Stderr: &badErr, Getenv: getenv}); code != foundation.ExitUsage {
		t.Fatalf("usage prune --older-than 10d = %d, want ExitUsage", code)
	}

	// 3. Dry-run reports 1 row without deleting.
	dryOut := runJSON("usage", "prune", "--older-than", "90d", "--dry-run", "--json")
	if !strings.Contains(dryOut, `"dry_run": true`) || !strings.Contains(dryOut, `"deleted_rows": 1`) {
		t.Fatalf("unexpected dry-run JSON: %s", dryOut)
	}

	// 4. Actual prune deletes 100d row and archives lifetime tokens; plain numeric days also accepted.
	pruneOut := runJSON("usage", "prune", "--older-than", "90", "--json")
	if !strings.Contains(pruneOut, `"deleted_rows": 1`) || !strings.Contains(pruneOut, `"archived_tokens": 600`) {
		t.Fatalf("unexpected prune JSON: %s", pruneOut)
	}

	// 5. Legacy `tea-ai usage --range 24h --json` stays fully compatible.
	queryOut := runJSON("usage", "--range", "24h", "--json")
	if !strings.Contains(queryOut, `"range": "24h"`) || !strings.Contains(queryOut, `"input_tokens": 100`) {
		t.Fatalf("legacy usage query broken: %s", queryOut)
	}

	// 6. Pre-lock startup failure writes one-shot redacted ERROR line to daemon.log.
	badHome := t.TempDir()
	const leaked = "sk-ant-prelock-secret-987654321"
	if err := paths.AtomicWriteFile(filepath.Join(badHome, "config.yaml"), []byte("version: 1\nserver:\n  log_level: bad-"+leaked+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var sOut, sErr bytes.Buffer
	code := cli.Run(context.Background(), []string{"serve"}, cli.IO{
		Stdout: &sOut, Stderr: &sErr,
		Getenv: func(k string) string {
			if k == "TEA_AI_HOME" {
				return badHome
			}
			return ""
		},
	})
	if code == foundation.ExitOK {
		t.Fatalf("expected serve with invalid config to fail")
	}
	rawLog, err := os.ReadFile(paths.LogPath(badHome))
	if err != nil {
		t.Fatalf("expected pre-lock startup error to write daemon.log: %v", err)
	}
	if !strings.Contains(string(rawLog), "daemon startup failed") || !strings.Contains(string(rawLog), "[REDACTED]") || strings.Contains(string(rawLog), leaked) {
		t.Fatalf("pre-lock startup log missing redaction or entry: %s", string(rawLog))
	}
}
