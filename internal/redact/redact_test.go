package redact_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/futuretea/tea-ai/internal/redact"
)

func TestTextRedactsTokensHeadersPEMAndCustomLiterals(t *testing.T) {
	pemLabel := "PRIVATE" + " KEY"
	pem := strings.Join([]string{
		"-----BEGIN " + pemLabel + "-----",
		"FAKE_TEST_PEM_PAYLOAD_FOR_REDACTION_UNIT_TEST_ONLY",
		"-----END " + pemLabel + "-----",
	}, "\n")
	input := strings.Join([]string{
		"Authorization: Bearer tok_live_9876543210",
		"x-api-key: sk-ant-api03-abcdef1234567890",
		"x-goog-api-key: AIzaSyD-ExampleKey1234567890",
		"https://generativelanguage.googleapis.com/v1beta/models/x?key=AIzaQuerySecret999&alt=sse",
		`{"api_key":"custom-vendor-secret-xyz","ok":true}`,
		pem,
		"plain custom literal: my-internal-token-abcdef",
	}, "\n")

	out := redact.Text(input, "my-internal-token-abcdef")
	for _, secret := range []string{
		"tok_live_9876543210",
		"sk-ant-api03-abcdef1234567890",
		"AIzaSyD-ExampleKey1234567890",
		"AIzaQuerySecret999",
		"custom-vendor-secret-xyz",
		"FAKE_TEST_PEM_PAYLOAD_FOR_REDACTION_UNIT_TEST_ONLY",
		"my-internal-token-abcdef",
	} {
		if strings.Contains(out, secret) {
			t.Fatalf("redacted output leaked %q:\n%s", secret, out)
		}
	}
	if !strings.Contains(out, "alt=sse") {
		t.Fatalf("redaction corrupted unrelated query param:\n%s", out)
	}
}

func TestSecretStringMasksFormatVerbs(t *testing.T) {
	sec := redact.SecretString("sk-never-print-this")
	for _, formatted := range []string{fmt.Sprint(sec), fmt.Sprintf("v=%s", sec), fmt.Sprintf("%#v", sec)} {
		if strings.Contains(formatted, "sk-never-print-this") || !strings.Contains(formatted, "REDACTED") {
			t.Fatalf("SecretString leaked or unmasked: %q", formatted)
		}
	}
	if sec.Value() != "sk-never-print-this" {
		t.Fatalf("SecretString.Value() did not return underlying value")
	}
}

func TestRegistryMasksRegisteredSecrets(t *testing.T) {
	reg := redact.NewRegistry()
	reg.Add("custom-key-0123456789")
	got := reg.Text("upstream failed with custom-key-0123456789 on retry")
	if strings.Contains(got, "custom-key-0123456789") {
		t.Fatalf("Registry leaked secret: %q", got)
	}
}

func FuzzRedactText(f *testing.F) {
	f.Add("Authorization: Bearer abcdef123456", "my-secret-value")
	f.Add("https://example.com?key=secret123456&alt=sse", "secret123456")
	f.Fuzz(func(t *testing.T, input, secret string) {
		if len(secret) < 6 || strings.TrimSpace(secret) != secret || strings.Contains("[REDACTED]", secret) {
			return
		}
		out := redact.Text(input, secret)
		if strings.Contains(input, secret) && strings.Contains(out, secret) {
			t.Fatalf("secret %q leaked in %q", secret, out)
		}
	})
}
