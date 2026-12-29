package config_test

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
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
