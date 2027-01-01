package config_test

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
)

func TestParseKeyRefWhitelistRejectsAllPlaintextFormats(t *testing.T) {
	valid := []struct {
		raw  string
		kind config.KeyRefKind
		name string
	}{
		{"${OPENAI_API_KEY}", config.KeyRefEnv, "OPENAI_API_KEY"},
		{"vault:deepseek/default", config.KeyRefVault, "deepseek/default"},
		{"none", config.KeyRefNone, ""},
	}
	for _, tc := range valid {
		got, err := config.ParseKeyRef(tc.raw)
		if err != nil {
			t.Fatalf("ParseKeyRef(%q) unexpected error: %v", tc.raw, err)
		}
		if got.Kind != tc.kind || got.Name != tc.name {
			t.Fatalf("ParseKeyRef(%q) = %+v, want {%s %s}", tc.raw, got, tc.kind, tc.name)
		}
	}

	plaintext := []string{
		"",
		"sk-1234567890abcdef",
		"AIzaSyDemoPlaintextKey123456",
		"550e8400-e29b-41d4-a716-446655440000",
		"eyJhbGciOiJIUzI1NiJ9" + ".eyJzdWIiOiIxIn0" + ".sig",
		"vault:../escape",
		"${BAD-VAR}",
		"$OPENAI_API_KEY",
	}
	for _, raw := range plaintext {
		if _, err := config.ParseKeyRef(raw); err == nil {
			t.Fatalf("ParseKeyRef(%q) accepted plaintext or invalid syntax", raw)
		} else if foundation.ExitCode(err) != foundation.ExitSecurity {
			t.Fatalf("ParseKeyRef(%q) exit code = %d, want %d", raw, foundation.ExitCode(err), foundation.ExitSecurity)
		}
	}
}

func TestLoadFileRejectsUnknownKeysAndUnauthenticatedRemote(t *testing.T) {
	dir := t.TempDir()
	unknownPath := filepath.Join(dir, "unknown.yaml")
	if err := os.WriteFile(unknownPath, []byte("version: 1\nunknown_field: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadFile(unknownPath); err == nil {
		t.Fatalf("LoadFile accepted unknown field")
	}

	remoteNonePath := filepath.Join(dir, "remote-none.yaml")
	remoteNone := `version: 1
providers:
  remote:
    api_key: none
    endpoints:
      chat: https://api.example.com/v1
`
	if err := os.WriteFile(remoteNonePath, []byte(remoteNone), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.LoadFile(remoteNonePath); err == nil {
		t.Fatalf("LoadFile accepted remote api_key:none without allow_unauthenticated_remote")
	} else if foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("exit code = %d, want %d", foundation.ExitCode(err), foundation.ExitSecurity)
	}

	// Allowed when allow_unauthenticated_remote: true or loopback.
	okRemote := `version: 1
providers:
  lan:
    api_key: none
    allow_unauthenticated_remote: true
    endpoints:
      chat: http://192.168.1.50:11434/v1
    models:
      qwen3:
        context_length: 32768
        pricing:
          input: 0
          output: 0
  local:
    api_key: none
    endpoints:
      chat: http://127.0.0.1:11434/v1
`
	okPath := filepath.Join(dir, "ok.yaml")
	if err := os.WriteFile(okPath, []byte(okRemote), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(okPath)
	if err != nil {
		t.Fatalf("LoadFile valid config failed: %v", err)
	}
	if cfg.Providers["lan"].Models["qwen3"].ContextLength != 32768 {
		t.Fatalf("expected model override context_length 32768, got %+v", cfg.Providers["lan"].Models)
	}
}

func TestConfigSaveNeverPersistsEnvOrPlaintext(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	t.Setenv("OPENAI_API_KEY", "sk-env-never-persist-99999")

	cfg := config.DefaultConfig()
	cfg.Providers = map[string]config.ProviderConfig{
		"openai": {
			Preset: "openai",
			APIKey: "${OPENAI_API_KEY}",
			Endpoints: config.EndpointsConfig{
				Chat: "https://api.openai.com/v1",
			},
		},
	}
	if err := config.SaveFile(path, cfg); err != nil {
		t.Fatalf("SaveFile failed: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "sk-env-never-persist-99999") {
		t.Fatalf("config.yaml persisted expanded env secret:\n%s", string(raw))
	}
	if !strings.Contains(string(raw), "${OPENAI_API_KEY}") {
		t.Fatalf("config.yaml lost env reference:\n%s", string(raw))
	}

	// Reject saving plaintext key directly.
	bad := config.DefaultConfig()
	bad.Providers = map[string]config.ProviderConfig{
		"bad": {APIKey: "sk-plaintext-secret-123456"},
	}
	if err := config.SaveFile(path, bad); err == nil {
		t.Fatalf("SaveFile accepted plaintext api_key")
	}
}

func TestResolveProviderKeyRespectsDisabledAndNeverCrossBorrows(t *testing.T) {
	disabled := false
	pDisabled := config.ProviderConfig{
		Enabled: &disabled,
		APIKey:  "${OPENAI_API_KEY}",
	}
	if _, err := config.ResolveProviderKey(pDisabled, func(string) string { return "sk-123" }, nil); err == nil {
		t.Fatalf("ResolveProviderKey succeeded for disabled provider")
	}

	pNone := config.ProviderConfig{APIKey: "none"}
	key, err := config.ResolveProviderKey(pNone, func(string) string { return "sk-env-should-not-leak" }, nil)
	if err != nil {
		t.Fatalf("ResolveProviderKey(none) failed: %v", err)
	}
	if key != "" {
		t.Fatalf("ResolveProviderKey(none) leaked %q", key)
	}
}

func TestConfigRejectsCredentialHeadersAndEndpointQueryKey(t *testing.T) {
	for _, hdr := range []string{"Authorization", "x-api-key", "x-goog-api-key", "Accept-Encoding"} {
		cfg := config.DefaultConfig()
		cfg.Providers["p"] = config.ProviderConfig{
			APIKey: "none",
			Endpoints: config.EndpointsConfig{
				Chat: "http://127.0.0.1:8080/v1",
			},
			Headers: map[string]string{hdr: "bad"},
		}
		if err := cfg.Validate(); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
			t.Fatalf("Validate accepted forbidden header %q: err=%v", hdr, err)
		}
	}

	cfg := config.DefaultConfig()
	cfg.Providers["g"] = config.ProviderConfig{
		APIKey: "${G_KEY}",
		Endpoints: config.EndpointsConfig{
			Gemini: "https://generativelanguage.googleapis.com/v1beta?key=secret-in-url",
		},
	}
	if err := cfg.Validate(); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("Validate accepted ?key= in endpoint URL: err=%v", err)
	}
}

func TestConfigMultiKeyRejectsPlaintextAndProxyCredentials(t *testing.T) {
	// Plaintext api_key inside keys[] must fail with ExitSecurity.
	cfg := config.DefaultConfig()
	cfg.Providers["openai"] = config.ProviderConfig{
		Endpoints: config.EndpointsConfig{Chat: "https://api.openai.com/v1"},
		Keys: []config.KeyAccountConfig{
			{ID: "k1", APIKey: "sk-plain" + "text-key-slot-999"},
		},
	}
	if err := cfg.Validate(); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("expected ExitSecurity for plaintext keys[].api_key, got %v", err)
	}

	// Proxy URL with embedded userinfo must fail with ExitSecurity (both provider & key level).
	cfg.Providers["openai"] = config.ProviderConfig{
		APIKey:    "${OPENAI_API_KEY}",
		ProxyURL:  "http://user:" + "pass@proxy.example.com:8080",
		Endpoints: config.EndpointsConfig{Chat: "https://api.openai.com/v1"},
	}
	if err := cfg.Validate(); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("expected ExitSecurity for provider proxy_url credentials, got %v", err)
	}

	badKeyProxy := "socks5://alice:" + "pw@127.0.0.1:1080"
	cfg.Providers["openai"] = config.ProviderConfig{
		Endpoints: config.EndpointsConfig{Chat: "https://api.openai.com/v1"},
		Keys: []config.KeyAccountConfig{
			{ID: "k1", APIKey: "${OPENAI_API_KEY}", ProxyURL: &badKeyProxy},
		},
	}
	if err := cfg.Validate(); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("expected ExitSecurity for key proxy_url credentials, got %v", err)
	}

	// Malformed credential-bearing proxy_url must reject with ExitSecurity AND never echo password.
	cfg.Providers["openai"] = config.ProviderConfig{
		APIKey:    "${OPENAI_API_KEY}",
		ProxyURL:  "http://alice:supersecret" + "pass99@bad:port",
		Endpoints: config.EndpointsConfig{Chat: "https://api.openai.com/v1"},
	}
	if err := cfg.Validate(); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("expected ExitSecurity for malformed proxy_url credentials, got %v", err)
	} else if strings.Contains(err.Error(), "supersecret"+"pass99") {
		t.Fatalf("error echoed plaintext proxy password: %s", err.Error())
	}

	// Valid multi-key tri-state inheritance + direct proxy + groups + request_scoped_errors.
	prioZero := 0
	directProxy := "direct"
	disableFalse := false
	enabledFalse := false
	cfg.Providers["openai"] = config.ProviderConfig{
		Priority:       10,
		ProxyURL:       "http://127.0.0.1:7890",
		DisableCooling: true,
		Endpoints:      config.EndpointsConfig{Chat: "https://api.openai.com/v1"},
		Keys: []config.KeyAccountConfig{
			{ID: "k1", APIKey: "${OPENAI_KEY_1}", Weight: 2},
			{ID: "k2", APIKey: "${OPENAI_KEY_2}", Priority: &prioZero, ProxyURL: &directProxy, DisableCooling: &disableFalse},
			{ID: "k3", APIKey: "${OPENAI_KEY_3}", Enabled: &enabledFalse},
		},
	}
	cfg.Groups["daily"] = config.RouteGroupConfig{
		Name:     "Daily Pool",
		Strategy: "weight",
		Members:  []string{"openai/gpt-5#k1", "openai/gpt-5#k2"},
		Affinity: config.AffinityConfig{Mode: "auto", RebindOn: "quota", TTLSeconds: 300},
	}
	cfg.Routing = config.RoutingConfig{
		CooldownBaseSeconds:      10,
		TransientCooldownSeconds: 5,
		RequestScopedErrors: []config.ErrorActionRule{
			{Status: 400, BodyContains: "context_length_exceeded", Action: "stop"},
		},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid multi-key + group config rejected: %v", err)
	}
	eff := cfg.Providers["openai"].EffectiveKeys()
	if len(eff) != 2 {
		t.Fatalf("EffectiveKeys len = %d, want 2 (k3 disabled)", len(eff))
	}
	if eff[0].ID != "k1" || eff[0].Priority != 10 || eff[0].ProxyURL != "http://127.0.0.1:7890" || !eff[0].DisableCooling || eff[0].Weight != 2 {
		t.Fatalf("k1 inheritance broken: %+v", eff[0])
	}
	if eff[1].ID != "k2" || eff[1].Priority != 0 || eff[1].ProxyURL != "direct" || eff[1].DisableCooling || eff[1].Weight != 1 {
		t.Fatalf("k2 tri-state override broken: %+v", eff[1])
	}

	// Reject unknown key selector in group member and nested groups.
	cfg.Groups["bad"] = config.RouteGroupConfig{Members: []string{"openai/gpt-5#missing"}}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("Validate accepted unknown #key selector in group member")
	}
	cfg.Groups["bad"] = config.RouteGroupConfig{Members: []string{"group/daily"}}
	if err := cfg.Validate(); err == nil {
		t.Fatalf("Validate accepted nested group member")
	}
}

func TestSavePreserveCommentsAtomicAnd0600(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	initial := `# top-level user comment
version: 1
server:
  # keep listen comment
  listen: 127.0.0.1:3435 # inline listen note
providers:
  openai:
    # primary openai provider
    preset: openai
    api_key: ${OPENAI_API_KEY}
`
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	cfg.Groups["coding"] = config.RouteGroupConfig{
		Strategy: "rotate",
		Members:  []string{"openai/gpt-5"},
	}
	if err := config.SaveFile(path, cfg); err != nil {
		t.Fatalf("SaveFile failed: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, wantComment := range []string{"# top-level user comment", "# keep listen comment", "# inline listen note", "# primary openai provider"} {
		if !strings.Contains(text, wantComment) {
			t.Fatalf("SaveFile dropped comment %q:\n%s", wantComment, text)
		}
	}
	reloaded, err := config.LoadFile(path)
	if err != nil {
		t.Fatalf("reloaded config invalid: %v\n%s", err, text)
	}
	if reloaded.Groups["coding"].Strategy != "rotate" {
		t.Fatalf("reloaded group missing: %+v", reloaded.Groups)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("config.yaml perm = %o, want 0600", perm)
		}
	}
}

func TestConfigSaveRawCASConflictAndPreWriteRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := config.SaveFile(path, config.DefaultConfig()); err != nil {
		t.Fatal(err)
	}
	origRaw, etag, err := config.ReadRawWithETag(path)
	if err != nil || etag == "" {
		t.Fatalf("ReadRawWithETag failed: etag=%q err=%v", etag, err)
	}

	// Pre-write validation failure must leave disk untouched.
	nextYAML := []byte("version: 1\nproviders:\n  oa:\n    preset: openai\n    api_key: ${OA_KEY}\n")
	if _, _, err := config.SaveRawCAS(path, etag, nextYAML, func(*config.Config) error {
		return errors.New("vault secret missing")
	}); err == nil {
		t.Fatalf("expected pre-write validator error")
	}
	afterRaw, afterETag, err := config.ReadRawWithETag(path)
	if err != nil || afterETag != etag || string(afterRaw) != string(origRaw) {
		t.Fatalf("pre-write validation failure mutated disk: etag=%q want %q", afterETag, etag)
	}

	// Concurrent writers sharing the same ETag: exactly 1 wins, the rest fail with ErrConfigConflict.
	var wins, conflicts atomic.Int32
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			payload := []byte("version: 1\n# writer\nproviders:\n  oa:\n    preset: openai\n    api_key: ${OA_KEY}\n")
			if idx%2 == 1 {
				payload = []byte("version: 1\n# writer-odd\nproviders:\n  ds:\n    preset: deepseek\n    api_key: ${DS_KEY}\n")
			}
			_, _, err := config.SaveRawCAS(path, etag, payload, nil)
			if err == nil {
				wins.Add(1)
			} else if errors.Is(err, config.ErrConfigConflict) {
				conflicts.Add(1)
			} else {
				t.Errorf("unexpected CAS error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if wins.Load() != 1 || conflicts.Load() != 5 {
		t.Fatalf("CAS concurrency violated: wins=%d conflicts=%d, want 1 and 5", wins.Load(), conflicts.Load())
	}

	// Multi-document YAML must be rejected so trailing documents cannot bypass strict validation or smuggle plaintext secrets.
	_, curETag, err := config.ReadRawWithETag(path)
	if err != nil {
		t.Fatal(err)
	}
	multiDoc := []byte("version: 1\n---\nproviders:\n  x:\n    api_key: sk-raw-plaintext-smuggle\n")
	if _, _, err := config.SaveRawCAS(path, curETag, multiDoc, nil); err == nil {
		t.Fatalf("SaveRawCAS accepted multi-document YAML")
	}

	// Verify README.md Quickstart config.yaml example parses cleanly under strict DecodeBytes.
	readmeRaw, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	const yamlFence = "```yaml\n"
	start := strings.Index(string(readmeRaw), yamlFence)
	if start < 0 {
		t.Fatalf("README.md missing yaml example block")
	}
	rest := string(readmeRaw)[start+len(yamlFence):]
	end := strings.Index(rest, "\n```")
	if end < 0 {
		t.Fatalf("README.md unterminated yaml example block")
	}
	if _, err := config.DecodeBytes([]byte(rest[:end])); err != nil {
		t.Fatalf("README.md config.yaml example failed strict DecodeBytes: %v", err)
	}
}

func TestValidateTrustedProxiesPassthroughOnlyAndBootstrapDisable(t *testing.T) {
	validYAML := `
version: 1
server:
  listen: 127.0.0.1:3435
  allow_remote: true
  trusted_proxies:
    - 127.0.0.1/32
    - "::1"
    - 10.0.0.0/8
providers:
  cpa:
    passthrough_only: true
    api_key: ${CPA_KEY}
    endpoints:
      responses: http://127.0.0.1:8317/v1
  cpa-pool:
    passthrough_only: true
    keys:
      - id: k1
        api_key: ${CPA_KEY}
      - id: k2
        api_key: ${CPA_KEY}
        disable_cooling: false
groups:
  codex:
    strategy: order
    bootstrap_timeout_seconds: -1
    members:
      - cpa/gpt-5.4
`
	cfg, err := config.DecodeBytes([]byte(validYAML))
	if err != nil {
		t.Fatalf("valid Scenario A config rejected: %v", err)
	}
	if keys := cfg.Providers["cpa"].EffectiveKeys(); len(keys) != 1 || !keys[0].DisableCooling {
		t.Fatalf("passthrough_only single key should default DisableCooling=true, got %+v", keys)
	}
	poolKeys := cfg.Providers["cpa-pool"].EffectiveKeys()
	if len(poolKeys) != 2 || !poolKeys[0].DisableCooling || poolKeys[1].DisableCooling {
		t.Fatalf("passthrough_only tri-state DisableCooling mismatch: %+v", poolKeys)
	}

	// Wildcard /0 CIDR and broad IPv4-mapped IPv6 CIDRs (<= /96) must fail closed with ExitSecurity.
	for _, bad := range []string{"0.0.0.0/0", "::/0", "::ffff:0.0.0.0/96", "::ffff:0.0.0.0/1", "::ffff:127.0.0.1/32"} {
		badCfg := config.DefaultConfig()
		badCfg.Server.TrustedProxies = []string{bad}
		if err := badCfg.Validate(); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
			t.Fatalf("trusted_proxies %q got err=%v code=%d, want ExitSecurity", bad, err, foundation.ExitCode(err))
		}
	}

	// Valid IPv4-mapped /128 CIDR canonicalizes cleanly to IPv4 /32.
	p4in6, err := config.ParseTrustedProxyPrefix("::ffff:127.0.0.1/128")
	if err != nil || !p4in6.IsValid() || p4in6.String() != "127.0.0.1/32" {
		t.Fatalf("ParseTrustedProxyPrefix(::ffff:127.0.0.1/128) = (%v, %v), want 127.0.0.1/32", p4in6, err)
	}

	// Zone-qualified IPv6 and invalid IPs must fail validation.
	for _, bad := range []string{"not-an-ip", "fe80::1%eth0", "fe80::1%eth0/64"} {
		badIP := config.DefaultConfig()
		badIP.Server.TrustedProxies = []string{bad}
		if err := badIP.Validate(); err == nil {
			t.Fatalf("invalid trusted_proxies entry %q accepted", bad)
		}
	}

	badBoot := config.DefaultConfig()
	badBoot.Providers["p"] = config.ProviderConfig{APIKey: "none", Endpoints: config.EndpointsConfig{Chat: "http://127.0.0.1:8000/v1"}}
	badBoot.Groups["g"] = config.RouteGroupConfig{Members: []string{"p/m"}, BootstrapTimeoutSeconds: -2}
	if err := badBoot.Validate(); err == nil {
		t.Fatalf("bootstrap_timeout_seconds=-2 accepted")
	}
}

func FuzzParseTrustedProxyPrefix(f *testing.F) {
	for _, seed := range []string{
		"127.0.0.1", "::1", "127.0.0.1/32", "10.0.0.0/8", "0.0.0.0/0", "::/0",
		"::ffff:0.0.0.0/96", "::ffff:127.0.0.1/128", "::ffff:0.0.0.0/1",
		"::ffff:10.0.0.0/104", "fe80::1%eth0", "fe80::1%eth0/64", "", "not-an-ip",
	} {
		f.Add(seed)
	}
	v4Zero := netip.MustParseAddr("0.0.0.0")
	v4Max := netip.MustParseAddr("255.255.255.255")
	v6Zero := netip.MustParseAddr("::")
	v6High := netip.MustParseAddr("ffff:ffff::1")
	f.Fuzz(func(t *testing.T, raw string) {
		p, err := config.ParseTrustedProxyPrefix(raw)
		if err != nil {
			return
		}
		if !p.IsValid() {
			t.Fatalf("ParseTrustedProxyPrefix(%q) returned invalid prefix", raw)
		}
		if p.Bits() <= 0 {
			t.Fatalf("ParseTrustedProxyPrefix(%q) accepted /0 wildcard: %v", raw, p)
		}
		if p.Addr().Zone() != "" {
			t.Fatalf("ParseTrustedProxyPrefix(%q) retained IPv6 zone: %v", raw, p)
		}
		if p.Addr().Is4In6() {
			t.Fatalf("ParseTrustedProxyPrefix(%q) failed to canonicalize 4-in-6: %v", raw, p)
		}
		if p != p.Masked() {
			t.Fatalf("ParseTrustedProxyPrefix(%q) not masked: %v", raw, p)
		}
		if (p.Contains(v4Zero) && p.Contains(v4Max)) || (p.Contains(v6Zero) && p.Contains(v6High)) {
			t.Fatalf("ParseTrustedProxyPrefix(%q) trusted entire address space: %v", raw, p)
		}
	})
}

func FuzzParseKeyRef(f *testing.F) {
	f.Add("${OPENAI_API_KEY}")
	f.Add("vault:deepseek/default")
	f.Add("none")
	f.Add("sk-1234567890")
	f.Fuzz(func(t *testing.T, raw string) {
		ref, err := config.ParseKeyRef(raw)
		if err != nil {
			return
		}
		switch ref.Kind {
		case config.KeyRefEnv:
			if !strings.HasPrefix(raw, "${") || !strings.HasSuffix(raw, "}") {
				t.Fatalf("unexpected env acceptance: %q", raw)
			}
		case config.KeyRefVault:
			if !strings.HasPrefix(raw, "vault:") || strings.Contains(ref.Name, "..") {
				t.Fatalf("unexpected vault acceptance: %q", raw)
			}
		case config.KeyRefNone:
			if raw != "none" {
				t.Fatalf("unexpected none acceptance: %q", raw)
			}
		default:
			t.Fatalf("unknown kind %q", ref.Kind)
		}
	})
}

func TestUpdateFileConcurrentNoLostUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	seed := config.DefaultConfig()
	seed.Providers["base"] = config.ProviderConfig{
		Preset: "ollama",
		APIKey: "none",
	}
	if err := config.SaveFile(path, seed); err != nil {
		t.Fatal(err)
	}

	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers+1)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			provID := fmt.Sprintf("p%d", idx)
			_, err := config.UpdateFile(path, func(cfg *config.Config) error {
				cfg.Providers[provID] = config.ProviderConfig{
					Preset: "openai",
					APIKey: fmt.Sprintf("${OPENAI_KEY_%d}", idx),
				}
				cfg.Groups[fmt.Sprintf("g%d", idx)] = config.RouteGroupConfig{
					Strategy: "order",
					Members:  []string{provID + "/gpt-5"},
				}
				return nil
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	// Interleave a SaveRawCAS retry loop against concurrent UpdateFile writers to verify
	// both paths serialize cleanly on config.yaml.lock with zero lost updates.
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 20 {
			raw, etag, err := config.ReadRawWithETag(path)
			if err != nil {
				errCh <- err
				return
			}
			// Re-save untouched bytes with an appended comment to prove CAS sees consistent snapshots.
			_, _, err = config.SaveRawCAS(path, etag, append(raw, []byte("# cas-note\n")...), nil)
			if err == nil {
				return
			}
			if !errors.Is(err, config.ErrConfigConflict) {
				errCh <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent update failed: %v", err)
	}

	final, err := config.LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile after concurrent UpdateFile failed: %v", err)
	}
	if _, ok := final.Providers["base"]; !ok {
		t.Fatalf("lost initial provider 'base'")
	}
	for i := range workers {
		provID := fmt.Sprintf("p%d", i)
		if _, ok := final.Providers[provID]; !ok {
			t.Fatalf("lost concurrent provider %q", provID)
		}
		grpID := fmt.Sprintf("g%d", i)
		if _, ok := final.Groups[grpID]; !ok {
			t.Fatalf("lost concurrent group %q", grpID)
		}
	}
}

func TestUpdateFileRejectsInvalidEffectivePreset(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	seed := config.DefaultConfig()
	seed.Providers["ollama"] = config.ProviderConfig{
		Preset: "ollama",
		APIKey: "none",
	}
	if err := config.SaveFile(path, seed); err != nil {
		t.Fatal(err)
	}
	origRaw, origETag, err := config.ReadRawWithETag(path)
	if err != nil {
		t.Fatal(err)
	}

	// Non-loopback preset with api_key: none (and omitted endpoints) must fail before disk write.
	_, err = config.UpdateFile(path, func(cfg *config.Config) error {
		cfg.Providers["openai"] = config.ProviderConfig{
			Preset: "openai",
			APIKey: "none",
		}
		return nil
	})
	if err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("UpdateFile remote preset + none = %v (code=%d), want ExitSecurity", err, foundation.ExitCode(err))
	}

	afterRaw, afterETag, err := config.ReadRawWithETag(path)
	if err != nil {
		t.Fatal(err)
	}
	if afterETag != origETag || string(afterRaw) != string(origRaw) {
		t.Fatalf("rejected UpdateFile mutated disk: etag=%q want %q", afterETag, origETag)
	}

	// Unknown preset remains tolerated when API key is valid.
	updated, err := config.UpdateFile(path, func(cfg *config.Config) error {
		cfg.Providers["custom"] = config.ProviderConfig{
			Preset: "future-vendor",
			APIKey: "${FUTURE_KEY}",
		}
		return nil
	})
	if err != nil {
		t.Fatalf("unknown preset rejected: %v", err)
	}
	if updated.Providers["custom"].Effective().Preset != "future-vendor" {
		t.Fatalf("unknown preset altered unexpectedly")
	}
}

func TestConfigVaultSecretIDsEnvRefsGroupMemberAndHelpers(t *testing.T) {
	disabled := false
	cfg := config.DefaultConfig()
	cfg.Server.ManagementSecret = "vault:mgmt/secret"
	cfg.Providers["enabled-p"] = config.ProviderConfig{
		Preset: "openai",
		APIKey: "vault:openai/default",
		Keys: []config.KeyAccountConfig{
			{ID: "k1", APIKey: "vault:openai/k1"},
			{ID: "k2", APIKey: "vault:openai/disabled-slot", Enabled: &disabled},
			{ID: "k3", APIKey: "${OPENAI_EXTRA}"},
		},
	}
	cfg.Providers["disabled-p"] = config.ProviderConfig{
		Enabled: &disabled,
		Preset:  "anthropic",
		APIKey:  "vault:anthropic/disabled",
		Keys: []config.KeyAccountConfig{
			{ID: "k1", APIKey: "${ANTHROPIC_ENV}"},
		},
	}

	gotEnabled := cfg.VaultSecretIDs(true)
	wantEnabled := []string{"mgmt/secret", "openai/default", "openai/k1"}
	if !slices.Equal(gotEnabled, wantEnabled) {
		t.Fatalf("VaultSecretIDs(true) = %v, want %v", gotEnabled, wantEnabled)
	}
	gotAll := cfg.VaultSecretIDs(false)
	wantAll := []string{"anthropic/disabled", "mgmt/secret", "openai/default", "openai/disabled-slot", "openai/k1"}
	if !slices.Equal(gotAll, wantAll) {
		t.Fatalf("VaultSecretIDs(false) = %v, want %v", gotAll, wantAll)
	}
	gotEnvs := cfg.EnvRefNames()
	wantEnvs := []string{"ANTHROPIC_ENV", "OPENAI_EXTRA"}
	if !slices.Equal(gotEnvs, wantEnvs) {
		t.Fatalf("EnvRefNames() = %v, want %v", gotEnvs, wantEnvs)
	}

	gm, err := config.ParseGroupMember("magpie/anthropic/claude-opus-4-6#k1")
	if err != nil || gm.ProviderID != "magpie" || gm.ModelID != "anthropic/claude-opus-4-6" || gm.KeyID != "k1" {
		t.Fatalf("ParseGroupMember multi-slash = (%+v, %v)", gm, err)
	}
	if _, err := config.ParseGroupMember("badmember"); err == nil {
		t.Fatalf("ParseGroupMember accepted missing slash")
	}
	if _, err := config.ParseGroupMember("p/m#"); err == nil {
		t.Fatalf("ParseGroupMember accepted empty key selector")
	}

	ep := config.EndpointsConfig{
		Chat:      "https://api.example.com/v1/",
		Anthropic: "https://api.anthropic.com/",
		Gemini:    "https://generativelanguage.googleapis.com/v1beta/",
	}
	if got, err := ep.BaseURL("openai-chat"); err != nil || got != "https://api.example.com/v1" {
		t.Fatalf("BaseURL(openai-chat) = (%q, %v)", got, err)
	}
	if got := config.NormalizeAnthropicBaseURL("https://api.anthropic.com/"); got != "https://api.anthropic.com/v1" {
		t.Fatalf("NormalizeAnthropicBaseURL = %q", got)
	}
	if got := config.NormalizeAnthropicBaseURL("https://api.anthropic.com/v1/"); got != "https://api.anthropic.com/v1" {
		t.Fatalf("NormalizeAnthropicBaseURL(/v1) = %q", got)
	}
	if name, val := config.ResolveAuthHeader("anthropic-messages", "auto", "sk-1"); name != "x-api-key" || val != "sk-1" {
		t.Fatalf("ResolveAuthHeader(anthropic) = (%q, %q)", name, val)
	}
	if name, val := config.ResolveAuthHeader("gemini", "", "gk-1"); name != "x-goog-api-key" || val != "gk-1" {
		t.Fatalf("ResolveAuthHeader(gemini) = (%q, %q)", name, val)
	}
	if name, val := config.ResolveAuthHeader("anthropic", "bearer", "bk-1"); name != "Authorization" || val != "Bearer bk-1" {
		t.Fatalf("ResolveAuthHeader(bearer override) = (%q, %q)", name, val)
	}
	if name, val := config.ResolveAuthHeader("openai-chat", "", ""); name != "" || val != "" {
		t.Fatalf("ResolveAuthHeader(empty key) = (%q, %q)", name, val)
	}
}

func TestConfigRateLimitInheritanceAndTimeoutValidation(t *testing.T) {
	raw := []byte(`
version: 1
routing:
  response_header_timeout_seconds: 180
  queue_timeout_seconds: 10
providers:
  sub:
    preset: openai
    max_concurrency: 2
    max_rpm: 12
    accounts_at_once: 1
    keys:
      - id: inherit
        api_key: ${K1}
      - id: unlimited
        api_key: ${K2}
        max_concurrency: 0
        max_rpm: 0
      - id: custom
        api_key: ${K3}
        max_concurrency: 4
        max_rpm: 20
`)
	cfg, err := config.DecodeBytes(raw)
	if err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if cfg.Routing.ResponseHeaderTimeoutSeconds != 180 || cfg.Routing.QueueTimeoutSeconds != 10 {
		t.Fatalf("routing timeouts = %+v", cfg.Routing)
	}
	keys := cfg.Providers["sub"].EffectiveKeys()
	if len(keys) != 3 {
		t.Fatalf("EffectiveKeys count = %d, want 3", len(keys))
	}
	if keys[0].MaxConcurrency != 2 || keys[0].MaxRPM != 12 {
		t.Fatalf("inherit slot = %+v, want conc=2 rpm=12", keys[0])
	}
	if keys[1].MaxConcurrency != 0 || keys[1].MaxRPM != 0 {
		t.Fatalf("unlimited override slot = %+v, want conc=0 rpm=0", keys[1])
	}
	if keys[2].MaxConcurrency != 4 || keys[2].MaxRPM != 20 {
		t.Fatalf("custom override slot = %+v, want conc=4 rpm=20", keys[2])
	}

	// Disable response_header_timeout_seconds explicitly via -1.
	disableRaw := []byte("version: 1\nrouting:\n  response_header_timeout_seconds: -1\n")
	if _, err := config.DecodeBytes(disableRaw); err != nil {
		t.Fatalf("response_header_timeout_seconds=-1 rejected: %v", err)
	}

	// Invalid negative values must fail validation.
	invalids := []string{
		"version: 1\nrouting:\n  response_header_timeout_seconds: -2\n",
		"version: 1\nrouting:\n  queue_timeout_seconds: -1\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    api_key: ${K}\n    max_concurrency: -1\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    api_key: ${K}\n    max_rpm: -1\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    api_key: ${K}\n    accounts_at_once: -1\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    keys:\n      - id: k1\n        api_key: ${K}\n        max_concurrency: -1\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    keys:\n      - id: k1\n        api_key: ${K}\n        max_rpm: -1\n",
	}
	for i, bad := range invalids {
		if _, err := config.DecodeBytes([]byte(bad)); err == nil {
			t.Fatalf("invalid config case %d was unexpectedly accepted:\n%s", i, bad)
		}
	}
}

func TestCodingPlanOutOfBoxGuardrailsAndMinIntervalValidation(t *testing.T) {
	raw := []byte(`version: 1
providers:
  kimi-code:
    preset: kimi-code
    api_key: ${K1}
  zhipu-coding:
    preset: zhipu-coding
    max_concurrency: 4
    min_interval_ms: 100
    keys:
      - id: k1
        api_key: ${Z1}
      - id: k2
        api_key: ${Z2}
        min_interval_ms: 0
  openai:
    preset: openai
    api_key: ${O1}
`)
	cfg, err := config.DecodeBytes(raw)
	if err != nil {
		t.Fatalf("DecodeBytes: %v", err)
	}

	kimi := cfg.Providers["kimi-code"].Effective()
	if kimi.MaxConcurrency != 2 || kimi.AccountsAtOnce != 1 || kimi.MinIntervalMs != 300 {
		t.Fatalf("kimi-code out-of-box defaults = (%d, %d, %d), want (2, 1, 300)",
			kimi.MaxConcurrency, kimi.AccountsAtOnce, kimi.MinIntervalMs)
	}
	kimiKeys := kimi.EffectiveKeys()
	if len(kimiKeys) != 1 || kimiKeys[0].MaxConcurrency != 2 || kimiKeys[0].MinIntervalMs != 300 {
		t.Fatalf("kimi-code EffectiveKeys = %+v, want conc=2 min_interval_ms=300", kimiKeys)
	}

	zhipu := cfg.Providers["zhipu-coding"].Effective()
	if zhipu.MaxConcurrency != 4 || zhipu.AccountsAtOnce != 1 || zhipu.MinIntervalMs != 100 {
		t.Fatalf("zhipu-coding overrides = (%d, %d, %d), want (4, 1, 100)",
			zhipu.MaxConcurrency, zhipu.AccountsAtOnce, zhipu.MinIntervalMs)
	}
	zKeys := zhipu.EffectiveKeys()
	if zKeys[0].MinIntervalMs != 100 || zKeys[1].MinIntervalMs != 0 {
		t.Fatalf("zhipu-coding key tri-state min_interval_ms = (%d, %d), want (100, 0)",
			zKeys[0].MinIntervalMs, zKeys[1].MinIntervalMs)
	}

	oa := cfg.Providers["openai"].Effective()
	if oa.MaxConcurrency != 0 || oa.AccountsAtOnce != 0 || oa.MinIntervalMs != 0 {
		t.Fatalf("standard openai preset should not inject coding-plan limits: %+v", oa)
	}

	if !config.IsCodingPlanPreset("ark-coding") || config.IsCodingPlanPreset("openai") {
		t.Fatalf("IsCodingPlanPreset classification mismatch")
	}
	if !config.LooksLikeLocalAggregator("cpa", config.ProviderConfig{Endpoints: config.EndpointsConfig{Chat: "http://127.0.0.1:8317/v1"}}) {
		t.Fatalf("LooksLikeLocalAggregator should detect cpa loopback proxy")
	}
	if !config.LooksLikeLocalAggregator("local-sub", config.ProviderConfig{Endpoints: config.EndpointsConfig{Chat: "http://127.0.0.1:3425/v1"}}) {
		t.Fatalf("LooksLikeLocalAggregator should detect magpie default loopback port 3425")
	}
	if config.LooksLikeLocalAggregator("local-llm", config.ProviderConfig{Endpoints: config.EndpointsConfig{Chat: "http://127.0.0.1:11434/v1"}}) {
		t.Fatalf("LooksLikeLocalAggregator must not misclassify single-endpoint non-aggregator loopback port")
	}
	if config.LooksLikeLocalAggregator("kimi-code", config.ProviderConfig{Preset: "kimi-code", Endpoints: config.EndpointsConfig{Chat: "http://127.0.0.1:8317/v1"}}) {
		t.Fatalf("LooksLikeLocalAggregator must ignore built-in preset providers")
	}

	for _, bad := range []string{
		"version: 1\nproviders:\n  p:\n    preset: openai\n    api_key: ${K}\n    min_interval_ms: -1\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    keys:\n      - id: k1\n        api_key: ${K}\n        min_interval_ms: -5\n",
	} {
		if _, err := config.DecodeBytes([]byte(bad)); err == nil {
			t.Fatalf("expected negative min_interval_ms rejection:\n%s", bad)
		}
	}
}

func TestUpstreamQuotaGuardsAndTLSFingerprintConfig(t *testing.T) {
	raw := []byte(`version: 1
providers:
  sub:
    preset: kimi-code
    max_5h_requests: 50
    max_rpd: 200
    max_day_tokens: 500000
    tls_fingerprint: chrome
    keys:
      - id: k1
        api_key: ${K1}
      - id: k2
        api_key: ${K2}
        max_5h_requests: 0
        max_rpd: 100
        max_day_tokens: 0
        tls_fingerprint: none
`)
	cfg, err := config.DecodeBytes(raw)
	if err != nil {
		t.Fatalf("DecodeBytes: %v", err)
	}
	eff := cfg.Providers["sub"].Effective()
	keys := eff.EffectiveKeys()
	if len(keys) != 2 {
		t.Fatalf("keys = %+v, want 2", keys)
	}
	if keys[0].Max5hRequests != 50 || keys[0].MaxRPD != 200 || keys[0].MaxDayTokens != 500000 || keys[0].TLSFingerprint != "chrome" {
		t.Fatalf("k1 inherited quota/tls mismatch: %+v", keys[0])
	}
	if keys[1].Max5hRequests != 0 || keys[1].MaxRPD != 100 || keys[1].MaxDayTokens != 0 || keys[1].TLSFingerprint != "none" {
		t.Fatalf("k2 tri-state override mismatch: %+v", keys[1])
	}

	// Coding Plan preset must keep 5h/24h soft quota guards off (0) by default.
	defCfg, err := config.DecodeBytes([]byte("version: 1\nproviders:\n  kimi-code:\n    preset: kimi-code\n    api_key: ${K}\n"))
	if err != nil {
		t.Fatal(err)
	}
	defEff := defCfg.Providers["kimi-code"].Effective()
	if defEff.Max5hRequests != 0 || defEff.MaxRPD != 0 || defEff.MaxDayTokens != 0 || defEff.TLSFingerprint != "" {
		t.Fatalf("coding plan preset should default quota/tls to off: %+v", defEff)
	}

	for _, bad := range []string{
		"version: 1\nproviders:\n  p:\n    preset: openai\n    api_key: ${K}\n    max_5h_requests: -1\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    api_key: ${K}\n    max_rpd: -1\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    api_key: ${K}\n    max_day_tokens: -1\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    api_key: ${K}\n    tls_fingerprint: bogus\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    keys:\n      - id: k1\n        api_key: ${K}\n        tls_fingerprint: bogus\n",
		"version: 1\nproviders:\n  p:\n    preset: openai\n    keys:\n      - id: k1\n        api_key: ${K}\n        max_day_tokens: -10\n",
	} {
		if _, err := config.DecodeBytes([]byte(bad)); err == nil {
			t.Fatalf("expected invalid quota/tls config to be rejected:\n%s", bad)
		}
	}
}

func TestServerLogLevelAndTriStateUsageRetentionConfig(t *testing.T) {
	// Omitted usage_retention_days defaults to 90; log_level defaults to info.
	omitted, err := config.DecodeBytes([]byte("version: 1\nserver:\n  listen: 127.0.0.1:3435\n"))
	if err != nil {
		t.Fatalf("DecodeBytes omitted: %v", err)
	}
	if omitted.EffectiveUsageRetentionDays() != 90 {
		t.Fatalf("omitted retention = %d, want 90", omitted.EffectiveUsageRetentionDays())
	}
	if omitted.EffectiveLogLevel().String() != "INFO" {
		t.Fatalf("omitted log level = %v, want INFO", omitted.EffectiveLogLevel())
	}

	// Explicit 0 disables retention; debug/warn/error log levels parse properly.
	disabled, err := config.DecodeBytes([]byte("version: 1\nserver:\n  log_level: debug\n  usage_retention_days: 0\n"))
	if err != nil {
		t.Fatalf("DecodeBytes disabled: %v", err)
	}
	if disabled.EffectiveUsageRetentionDays() != 0 {
		t.Fatalf("explicit 0 retention = %d, want 0", disabled.EffectiveUsageRetentionDays())
	}
	if disabled.EffectiveLogLevel().String() != "DEBUG" {
		t.Fatalf("log_level=debug -> %v, want DEBUG", disabled.EffectiveLogLevel())
	}

	// Valid custom retention >= 35 preserves YAML comments on SaveFile round-trip.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	raw := "# top comment\nversion: 1\nserver:\n  # retention comment\n  log_level: warn\n  usage_retention_days: 120\n"
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	custom, err := config.LoadFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadFile custom: %v", err)
	}
	if custom.EffectiveUsageRetentionDays() != 120 || custom.EffectiveLogLevel().String() != "WARN" {
		t.Fatalf("custom server opts mismatch: retention=%d level=%v", custom.EffectiveUsageRetentionDays(), custom.EffectiveLogLevel())
	}
	if err := config.SaveFile(cfgPath, custom); err != nil {
		t.Fatalf("SaveFile custom: %v", err)
	}
	after, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), "# retention comment") {
		t.Fatalf("SaveFile lost YAML comment:\n%s", string(after))
	}

	// Invalid values must be rejected with ExitUsage.
	for _, bad := range []string{
		"version: 1\nserver:\n  usage_retention_days: -1\n",
		"version: 1\nserver:\n  usage_retention_days: 1\n",
		"version: 1\nserver:\n  usage_retention_days: 34\n",
		"version: 1\nserver:\n  usage_retention_days: 999999\n",
		"version: 1\nserver:\n  log_level: verbose\n",
	} {
		_, err := config.DecodeBytes([]byte(bad))
		if err == nil || foundation.ExitCode(err) != foundation.ExitUsage {
			t.Fatalf("expected ExitUsage for:\n%s\ngot err=%v code=%d", bad, err, foundation.ExitCode(err))
		}
	}
}

func TestSaveFileUsesTwoSpaceIndentAndRejectsActionPathSuffixes(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := config.SaveFile(cfgPath, config.DefaultConfig()); err != nil {
		t.Fatalf("SaveFile default config: %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\n  listen: ") || strings.Contains(string(raw), "\n    listen: ") {
		t.Fatalf("expected 2-space YAML indentation, got:\n%s", string(raw))
	}

	// Reject full action path suffixes on base URL endpoint fields.
	badCases := []struct {
		name string
		ep   config.EndpointsConfig
	}{
		{"chat-suffix", config.EndpointsConfig{Chat: "https://relay.example.com/v1/chat/completions"}},
		{"chat-suffix-slash", config.EndpointsConfig{Chat: "https://relay.example.com/v1/Chat/Completions/"}},
		{"responses-suffix", config.EndpointsConfig{Responses: "https://relay.example.com/v1/responses"}},
		{"anthropic-messages", config.EndpointsConfig{Anthropic: "https://api.anthropic.com/v1/messages"}},
		{"anthropic-count", config.EndpointsConfig{Anthropic: "https://api.anthropic.com/v1/messages/count_tokens/"}},
	}
	for _, tc := range badCases {
		err := config.ValidateProvider("relay", config.ProviderConfig{APIKey: "${RELAY_KEY}", Endpoints: tc.ep})
		if err == nil || foundation.ExitCode(err) != foundation.ExitUsage {
			t.Fatalf("%s: expected ExitUsage, got err=%v code=%d", tc.name, err, foundation.ExitCode(err))
		}
	}

	// Accept valid base URLs across all 4 protocol fields.
	good := config.ProviderConfig{
		APIKey: "${RELAY_KEY}",
		Endpoints: config.EndpointsConfig{
			Chat:      "https://relay.example.com/v1",
			Responses: "https://relay.example.com/v1",
			Anthropic: "https://api.anthropic.com/v1",
			Gemini:    "https://generativelanguage.googleapis.com/v1beta",
		},
	}
	if err := config.ValidateProvider("relay", good); err != nil {
		t.Fatalf("expected valid base URLs to pass, got %v", err)
	}
}
