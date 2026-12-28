package config_test

import (
	"os"
	"path/filepath"
	"strings"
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
