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

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/redact"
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

type countingKeyStore struct {
	memKeyStore
	setCalls int
}

func (c *countingKeyStore) SetMasterKey(ctx context.Context, key []byte) error {
	c.mu.Lock()
	c.setCalls++
	c.mu.Unlock()
	return c.memKeyStore.SetMasterKey(ctx, key)
}

func TestVaultKeychainConcurrentFirstOpenSingleMasterKey(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	ks := &countingKeyStore{memKeyStore: memKeyStore{delay: 15 * time.Millisecond}}

	const workers = 8
	var wg sync.WaitGroup
	vaults := make([]*vault.Vault, workers)
	errs := make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			vaults[idx], errs[idx] = vault.Open(ctx, vault.Options{
				HomeDir:       home,
				Mode:          vault.ModeKeychain,
				KeychainStore: ks,
			})
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d Open failed: %v", i, err)
		}
	}
	ks.mu.Lock()
	calls := ks.setCalls
	ks.mu.Unlock()
	if calls != 1 {
		t.Fatalf("SetMasterKey called %d times on concurrent first open, want 1", calls)
	}
	if err := vaults[0].Set(ctx, "openai/default", "sk-shared-master"); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	for i := 1; i < workers; i++ {
		if got, err := vaults[i].Get(ctx, "openai/default"); err != nil || got != "sk-shared-master" {
			t.Fatalf("worker %d Get = (%q, %v), want sk-shared-master", i, got, err)
		}
	}
}

func TestVaultCacheDetectsSameSizeInodeSwapAndSymlink(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	ks := &memKeyStore{}

	v1, err := vault.Open(ctx, vault.Options{HomeDir: home, Mode: vault.ModeKeychain, KeychainStore: ks})
	if err != nil {
		t.Fatal(err)
	}
	if err := v1.Set(ctx, "openai/default", "sk-version-1111"); err != nil {
		t.Fatal(err)
	}
	if got, err := v1.Get(ctx, "openai/default"); err != nil || got != "sk-version-1111" {
		t.Fatalf("initial Get = (%q, %v)", got, err)
	}
	vaultFile := filepath.Join(home, "keychain-vault.enc")
	origInfo, err := os.Lstat(vaultFile)
	if err != nil {
		t.Fatal(err)
	}

	// Second handle writes a same-length secret and we reset mtime back to origInfo.ModTime()
	// so only the inode (os.SameFile) differs.
	v2, err := vault.Open(ctx, vault.Options{HomeDir: home, Mode: vault.ModeKeychain, KeychainStore: ks})
	if err != nil {
		t.Fatal(err)
	}
	if err := v2.Set(ctx, "openai/default", "sk-version-2222"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(vaultFile, origInfo.ModTime(), origInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got, err := v1.Get(ctx, "openai/default"); err != nil || got != "sk-version-2222" {
		t.Fatalf("cached handle missed same-size/same-mtime inode swap: got (%q, %v), want sk-version-2222", got, err)
	}

	// Replacing vault file with a symlink must fail closed even if cache was warm.
	if runtime.GOOS != "windows" {
		other := filepath.Join(t.TempDir(), "other.enc")
		raw, err := os.ReadFile(vaultFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(other, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(vaultFile); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, vaultFile); err != nil {
			t.Fatal(err)
		}
		if _, err := v1.Get(ctx, "openai/default"); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
			t.Fatalf("expected ExitSecurity on symlink vault replacement, got %v", err)
		}
	}
}

func TestVaultReadOnlyNeverCreatesMasterKeyAndBlocksMutations(t *testing.T) {
	home := t.TempDir()
	ctx := context.Background()
	ks := &countingKeyStore{}

	_, err := vault.Open(ctx, vault.Options{
		HomeDir:       home,
		Mode:          vault.ModeKeychain,
		ReadOnly:      true,
		KeychainStore: ks,
	})
	if !errors.Is(err, vault.ErrMasterKeyMissing) {
		t.Fatalf("ReadOnly Open on empty keychain = %v, want ErrMasterKeyMissing", err)
	}
	if ks.setCalls != 0 {
		t.Fatalf("ReadOnly Open called SetMasterKey %d times, want 0", ks.setCalls)
	}

	// Seed vault then verify ReadOnly handle can read but refuses Set.
	rw, err := vault.Open(ctx, vault.Options{HomeDir: home, Mode: vault.ModeKeychain, KeychainStore: ks})
	if err != nil {
		t.Fatal(err)
	}
	if err := rw.Set(ctx, "openai/default", "sk-ro-test"); err != nil {
		t.Fatal(err)
	}
	ro, err := vault.Open(ctx, vault.Options{HomeDir: home, Mode: vault.ModeKeychain, ReadOnly: true, KeychainStore: ks})
	if err != nil {
		t.Fatalf("ReadOnly Open on existing vault failed: %v", err)
	}
	if got, err := ro.Get(ctx, "openai/default"); err != nil || got != "sk-ro-test" {
		t.Fatalf("ReadOnly Get = (%q, %v)", got, err)
	}
	if err := ro.Set(ctx, "openai/default", "sk-mutated"); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("ReadOnly Set = %v, want ExitSecurity", err)
	}
	if err := ro.Delete(ctx, "openai/default"); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("ReadOnly Delete = %v, want ExitSecurity", err)
	}
}

func TestResolvePassphrasePreservesSpacesAcrossSources(t *testing.T) {
	dir := t.TempDir()
	passFile := filepath.Join(dir, "pass.txt")
	const want = " spaced secret "
	if err := os.WriteFile(passFile, []byte(want+"\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gotExplicit, err := vault.ResolvePassphrase(want+"\n", nil)
	if err != nil || gotExplicit != want {
		t.Fatalf("explicit ResolvePassphrase = %q (err=%v), want %q", gotExplicit, err, want)
	}
	gotFile, err := vault.ResolvePassphrase("", func(k string) string {
		if k == "TEA_AI_VAULT_PASSPHRASE_FILE" {
			return passFile
		}
		return ""
	})
	if err != nil || gotFile != want {
		t.Fatalf("file ResolvePassphrase = %q (err=%v), want %q", gotFile, err, want)
	}
	gotEnv, err := vault.ResolvePassphrase("", func(k string) string {
		if k == "TEA_AI_VAULT_PASSPHRASE" {
			return want + "\n"
		}
		return ""
	})
	if err != nil || gotEnv != want {
		t.Fatalf("env ResolvePassphrase = %q (err=%v), want %q", gotEnv, err, want)
	}
}

func TestVaultDeleteMissingIsNoOpAndOpenReadOnlyAndSecretResolver(t *testing.T) {
	ctx := context.Background()

	// 1. Delete on a fresh home (no vault file on disk yet) must NOT create credentials.enc or vault.lock.
	freshHome := t.TempDir()
	efVault, err := vault.Open(ctx, vault.Options{
		HomeDir:    freshHome,
		Mode:       vault.ModeEncryptedFile,
		Passphrase: "test-delete-noop",
	})
	if err != nil {
		t.Fatalf("Open encrypted-file failed: %v", err)
	}
	if err := efVault.Delete(ctx, "absent/key"); err != nil {
		t.Fatalf("Delete on non-existent vault file failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(freshHome, "credentials.enc")); !os.IsNotExist(err) {
		t.Fatalf("Delete on absent secret created credentials.enc (err=%v)", err)
	}

	// 2. Delete of missing ID on existing vault file must NOT re-encrypt or rewrite disk file.
	if err := efVault.Set(ctx, "kept/key", "sk-keep-me-123456"); err != nil {
		t.Fatal(err)
	}
	vaultFile := filepath.Join(freshHome, "credentials.enc")
	beforeBytes, err := os.ReadFile(vaultFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := efVault.Delete(ctx, "missing/key"); err != nil {
		t.Fatalf("Delete missing key failed: %v", err)
	}
	afterBytes, err := os.ReadFile(vaultFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(beforeBytes) != string(afterBytes) {
		t.Fatalf("Delete of missing secret rewrote credentials.enc")
	}

	// 3. OpenReadOnly reads existing secrets and blocks mutations.
	ro, err := vault.OpenReadOnly(ctx, vault.Options{
		HomeDir:    freshHome,
		Mode:       vault.ModeEncryptedFile,
		Passphrase: "test-delete-noop",
	})
	if err != nil {
		t.Fatalf("OpenReadOnly failed: %v", err)
	}
	if got, err := ro.Get(ctx, "kept/key"); err != nil || got != "sk-keep-me-123456" {
		t.Fatalf("OpenReadOnly.Get = (%q, %v)", got, err)
	}
	if err := ro.Delete(ctx, "missing/key"); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
		t.Fatalf("OpenReadOnly.Delete = %v, want ExitSecurity", err)
	}

	// 4. SecretResolver.EnsureReady skips disabled vault refs, redacts env refs, and lazily opens read-only.
	disabled := false
	redactor := redact.NewRegistry()
	resolver := vault.NewSecretResolver(vault.ResolverOptions{
		HomeDir: freshHome,
		Mode:    vault.ModeEncryptedFile,
		Getenv: func(k string) string {
			if k == "MY_ENV_SECRET" {
				return "sk-env-secret-value-999"
			}
			return ""
		},
		Redactor: redactor,
	})
	cfgNoEnabledVault := config.DefaultConfig()
	cfgNoEnabledVault.Providers["envp"] = config.ProviderConfig{APIKey: "${MY_ENV_SECRET}"}
	cfgNoEnabledVault.Providers["disabledp"] = config.ProviderConfig{Enabled: &disabled, APIKey: "vault:missing/disabled"}
	if err := resolver.EnsureReady(ctx, cfgNoEnabledVault); err != nil {
		t.Fatalf("EnsureReady unlocked vault for disabled provider: %v", err)
	}
	if strings.Contains(redactor.Text("leak sk-env-secret-value-999"), "sk-env-secret-value-999") {
		t.Fatalf("EnsureReady did not register env secret in Redactor")
	}

	// Now with passphrase + enabled vault ref: opens read-only, validates secret, and redacts it.
	redactor2 := redact.NewRegistry()
	resolver2 := vault.NewSecretResolver(vault.ResolverOptions{
		HomeDir:    freshHome,
		Mode:       vault.ModeEncryptedFile,
		Passphrase: "test-delete-noop",
		Redactor:   redactor2,
	})
	cfgEnabledVault := config.DefaultConfig()
	cfgEnabledVault.Providers["kept"] = config.ProviderConfig{APIKey: "vault:kept/key"}
	if err := resolver2.EnsureReady(ctx, cfgEnabledVault); err != nil {
		t.Fatalf("EnsureReady with valid vault secret failed: %v", err)
	}
	if strings.Contains(redactor2.Text("leak sk-keep-me-123456"), "sk-keep-me-123456") {
		t.Fatalf("EnsureReady did not register vault secret in Redactor")
	}

	// 5. DeleteIfPresent on empty keychain home must NOT create a keychain master key or vault file.
	kcHome := t.TempDir()
	kcStore := &countingKeyStore{}
	if err := vault.DeleteIfPresent(ctx, vault.Options{
		HomeDir:       kcHome,
		Mode:          vault.ModeKeychain,
		KeychainStore: kcStore,
	}, "ghost/key"); err != nil {
		t.Fatalf("DeleteIfPresent on empty keychain home failed: %v", err)
	}
	if kcStore.setCalls != 0 {
		t.Fatalf("DeleteIfPresent created keychain master key (%d calls), want 0", kcStore.setCalls)
	}
	if _, err := os.Lstat(filepath.Join(kcHome, "keychain-vault.enc")); !os.IsNotExist(err) {
		t.Fatalf("DeleteIfPresent created keychain-vault.enc (err=%v)", err)
	}
}
