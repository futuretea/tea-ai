package vault_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/vault"
)

type memKeyStore struct {
	mu    sync.Mutex
	key   []byte
	err   error
	delay time.Duration
}

func (m *memKeyStore) GetMasterKey(ctx context.Context) ([]byte, error) {
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return nil, m.err
	}
	if len(m.key) == 0 {
		return nil, vault.ErrMasterKeyMissing
	}
	out := make([]byte, len(m.key))
	copy(out, m.key)
	return out, nil
}

func (m *memKeyStore) SetMasterKey(ctx context.Context, key []byte) error {
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.key = append([]byte(nil), key...)
	return nil
}

func TestVaultKeychainRoundTripAndFailsClosedWithoutMasterKey(t *testing.T) {
	home := t.TempDir()
	ks := &memKeyStore{}
	ctx := context.Background()

	v, err := vault.Open(ctx, vault.Options{HomeDir: home, Mode: vault.ModeKeychain, KeychainStore: ks})
	if err != nil {
		t.Fatalf("Open keychain vault failed: %v", err)
	}
	if err := v.Set(ctx, "deepseek/default", "sk-secret-deepseek-12345"); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(home, "keychain-vault.enc"))
	if err != nil {
		t.Fatalf("read vault file: %v", err)
	}
	if strings.Contains(string(raw), "sk-secret-deepseek-12345") {
		t.Fatalf("vault file contains plaintext secret")
	}

	got, err := v.Get(ctx, "deepseek/default")
	if err != nil || got != "sk-secret-deepseek-12345" {
		t.Fatalf("Get = %q (err=%v), want secret", got, err)
	}

	// Simulate master key missing while keychain-vault.enc already exists -> must Fail-Closed (exit 4).
	lostKS := &memKeyStore{}
	_, err = vault.Open(ctx, vault.Options{HomeDir: home, Mode: vault.ModeKeychain, KeychainStore: lostKS})
	if err == nil {
		t.Fatalf("Open succeeded despite missing master key for existing vault")
	}
	if foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("exit code = %d, want %d (err=%v)", foundation.ExitCode(err), foundation.ExitSecurity, err)
	}
}

func TestVaultFailsClosedOnBackendConflict(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	v, err := vault.Open(ctx, vault.Options{
		HomeDir:    home,
		Mode:       vault.ModeEncryptedFile,
		Passphrase: "test-passphrase-123",
	})
	if err != nil {
		t.Fatalf("Open encrypted-file failed: %v", err)
	}
	if err := v.Set(ctx, "openai/default", "sk-openai-test-12345"); err != nil {
		t.Fatalf("Set failed: %v", err)
	}

	// Attempting to open as keychain mode when credentials.enc exists must fail closed.
	_, err = vault.Open(ctx, vault.Options{
		HomeDir:       home,
		Mode:          vault.ModeKeychain,
		KeychainStore: &memKeyStore{},
	})
	if !errors.Is(err, vault.ErrBackendConflict) || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("expected ErrBackendConflict with exit 4, got %v (code=%d)", err, foundation.ExitCode(err))
	}
}

func TestKeychainTimeoutNeverHangs(t *testing.T) {
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()

	slowKS := &memKeyStore{delay: 2 * time.Second}
	_, err := vault.Open(ctx, vault.Options{HomeDir: home, Mode: vault.ModeKeychain, KeychainStore: slowKS})
	if err == nil {
		t.Fatalf("expected timeout error from slow keychain")
	}
	if foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("exit code = %d, want %d", foundation.ExitCode(err), foundation.ExitSecurity)
	}
}

func TestVaultConcurrentWritePreservesMode0600(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	ks := &memKeyStore{}
	v, err := vault.Open(ctx, vault.Options{HomeDir: home, Mode: vault.ModeKeychain, KeychainStore: ks})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := fmt.Sprintf("p%d/default", idx)
			if err := v.Set(ctx, id, fmt.Sprintf("sk-concurrent-%02d", idx)); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Set error: %v", err)
	}

	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("p%d/default", i)
		got, err := v.Get(ctx, id)
		want := fmt.Sprintf("sk-concurrent-%02d", i)
		if err != nil || got != want {
			t.Fatalf("Get(%s) = %q (err=%v), want %q", id, got, err, want)
		}
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(home, "keychain-vault.enc"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("vault file mode = %o, want 0600", info.Mode().Perm())
		}
	}
}

func TestResolvePassphraseFileEnforcesPermissions(t *testing.T) {
	dir := t.TempDir()
	passFile := filepath.Join(dir, "pass.txt")
	if err := os.WriteFile(passFile, []byte("file-pass-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	getenv := func(k string) string {
		if k == "TEA_AI_VAULT_PASSPHRASE_FILE" {
			return passFile
		}
		return ""
	}
	got, err := vault.ResolvePassphrase("", getenv)
	if err != nil || got != "file-pass-secret" {
		t.Fatalf("ResolvePassphrase = %q (err=%v), want file-pass-secret", got, err)
	}

	if runtime.GOOS != "windows" {
		if err := os.Chmod(passFile, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := vault.ResolvePassphrase("", getenv); err == nil {
			t.Fatalf("expected error on world-readable passphrase file")
		}
	}
}

func TestVaultOpenFailsClosedOnWrongPassphraseAndCorruptFile(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	v, err := vault.Open(ctx, vault.Options{
		HomeDir:    home,
		Mode:       vault.ModeEncryptedFile,
		Passphrase: "correct-passphrase",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := v.Set(ctx, "openai/default", "sk-cached-secret-999"); err != nil {
		t.Fatal(err)
	}
	// Warm cache hit works repeatedly.
	for i := 0; i < 3; i++ {
		if got, err := v.Get(ctx, "openai/default"); err != nil || got != "sk-cached-secret-999" {
			t.Fatalf("cached Get #%d = %q (err=%v)", i, got, err)
		}
	}

	// Wrong passphrase fails closed immediately during Open (exit 4).
	if _, err := vault.Open(ctx, vault.Options{
		HomeDir:    home,
		Mode:       vault.ModeEncryptedFile,
		Passphrase: "wrong-passphrase",
	}); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("expected ExitSecurity on wrong passphrase, got err=%v code=%d", err, foundation.ExitCode(err))
	}

	// Corrupt vault file fails closed during Open (exit 4).
	if err := os.WriteFile(filepath.Join(home, "credentials.enc"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Open(ctx, vault.Options{
		HomeDir:    home,
		Mode:       vault.ModeEncryptedFile,
		Passphrase: "correct-passphrase",
	}); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("expected ExitSecurity on corrupt file, got err=%v code=%d", err, foundation.ExitCode(err))
	}
}
