package paths_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/futuretea/tea-ai/internal/paths"
)

func TestResolveHomeAndConfigPath(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{
		"TEA_AI_HOME":   dir,
		"TEA_AI_CONFIG": filepath.Join(dir, "custom.yaml"),
	}
	getenv := func(k string) string { return env[k] }

	home, err := paths.ResolveHome(getenv)
	if err != nil {
		t.Fatalf("ResolveHome failed: %v", err)
	}
	if home != dir {
		t.Fatalf("ResolveHome = %q, want %q", home, dir)
	}
	if got := paths.ConfigPath(home, getenv); got != filepath.Join(dir, "custom.yaml") {
		t.Fatalf("ConfigPath = %q, want custom path", got)
	}
	if got := paths.ConfigPath(home, func(string) string { return "" }); got != filepath.Join(dir, "config.yaml") {
		t.Fatalf("default ConfigPath = %q, want config.yaml", got)
	}
}

func TestScrubSensitiveEnvRemovesVaultSecrets(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"TEA_AI_VAULT_PASSPHRASE=super-secret",
		"tea_ai_vault_passphrase_file=/tmp/pass",
		"TEA_AI_API_KEY=sk-test",
		"TEA_AI_HOME=/tmp/home",
	}
	out := paths.ScrubSensitiveEnv(in)
	joined := strings.Join(out, "\n")
	for _, forbidden := range []string{"super-secret", "/tmp/pass", "sk-test"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("ScrubSensitiveEnv leaked %q in %v", forbidden, out)
		}
	}
	if !strings.Contains(joined, "TEA_AI_HOME=/tmp/home") {
		t.Fatalf("ScrubSensitiveEnv dropped non-sensitive env: %v", out)
	}
}

func TestScrubSensitiveEnvStripsClientManagementSecretOnly(t *testing.T) {
	in := []string{
		"PATH=/usr/bin",
		"TEA_AI_MANAGEMENT_SECRET=client-mgmt-secret-upper",
		"tea_ai_management_secret=client-mgmt-secret-lower",
		"TEA_AI_SERVER_MANAGEMENT_SECRET=server-mgmt-secret-keep",
	}
	out := paths.ScrubSensitiveEnv(in)
	joined := strings.Join(out, "\n")
	for _, forbidden := range []string{
		"TEA_AI_MANAGEMENT_SECRET=",
		"tea_ai_management_secret=",
		"client-mgmt-secret-upper",
		"client-mgmt-secret-lower",
	} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("ScrubSensitiveEnv leaked %q in %v", forbidden, out)
		}
	}
	if !strings.Contains(joined, "TEA_AI_SERVER_MANAGEMENT_SECRET=server-mgmt-secret-keep") {
		t.Fatalf("ScrubSensitiveEnv dropped TEA_AI_SERVER_MANAGEMENT_SECRET: %v", out)
	}
}

func TestAtomicWriteRejectsSymlinkAndPartialFailure(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "sub", "secret.dat")
	if err := paths.EnsurePrivateDir(filepath.Dir(target)); err != nil {
		t.Fatalf("EnsurePrivateDir failed: %v", err)
	}
	if err := paths.AtomicWriteFile(target, []byte("v1"), 0o600); err != nil {
		t.Fatalf("AtomicWriteFile v1 failed: %v", err)
	}
	if err := paths.AtomicWriteFile(target, []byte("v2"), 0o600); err != nil {
		t.Fatalf("AtomicWriteFile overwrite v2 failed: %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "v2" {
		t.Fatalf("read back = %q (err=%v), want v2", string(got), err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatalf("stat failed: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("file mode = %o, want 0600", info.Mode().Perm())
		}
		dirInfo, err := os.Stat(filepath.Dir(target))
		if err != nil {
			t.Fatalf("dir stat failed: %v", err)
		}
		if dirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("dir mode = %o, want 0700", dirInfo.Mode().Perm())
		}
	}

	// Reject symlink destination.
	realFile := filepath.Join(base, "real.txt")
	if err := os.WriteFile(realFile, []byte("orig"), 0o600); err != nil {
		t.Fatalf("setup realFile: %v", err)
	}
	linkPath := filepath.Join(base, "link.txt")
	if err := os.Symlink(realFile, linkPath); err == nil {
		err = paths.AtomicWriteFile(linkPath, []byte("overwrite"), 0o600)
		if !errors.Is(err, paths.ErrSymlink) {
			t.Fatalf("AtomicWriteFile on symlink = %v, want ErrSymlink", err)
		}
		after, _ := os.ReadFile(realFile)
		if string(after) != "orig" {
			t.Fatalf("symlink target modified to %q", string(after))
		}
	}

	// Verify read-only directory failure leaves no stray temp files and preserves existing file.
	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		roDir := filepath.Join(base, "ro")
		if err := paths.EnsurePrivateDir(roDir); err != nil {
			t.Fatalf("EnsurePrivateDir ro: %v", err)
		}
		existing := filepath.Join(roDir, "keep.yaml")
		if err := paths.AtomicWriteFile(existing, []byte("keep"), 0o600); err != nil {
			t.Fatalf("seed keep.yaml: %v", err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatalf("chmod ro: %v", err)
		}
		defer os.Chmod(roDir, 0o700)
		if err := paths.AtomicWriteFile(existing, []byte("corrupt"), 0o600); err == nil {
			t.Fatalf("expected error writing in read-only dir")
		}
		after, err := os.ReadFile(existing)
		if err != nil || string(after) != "keep" {
			t.Fatalf("existing file altered after failed write: %q (%v)", string(after), err)
		}
	}
}

func TestFileLockNonBlockingContentionAndRelease(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "daemon.lock")
	l1, err := paths.AcquireFileLock(lockPath, true)
	if err != nil {
		t.Fatalf("AcquireFileLock #1 failed: %v", err)
	}
	if _, err := paths.AcquireFileLock(lockPath, true); !errors.Is(err, paths.ErrLockHeld) {
		_ = l1.Unlock()
		t.Fatalf("AcquireFileLock #2 while held = %v, want ErrLockHeld", err)
	}
	if err := l1.Unlock(); err != nil {
		t.Fatalf("Unlock #1 failed: %v", err)
	}
	// Idempotent second unlock.
	if err := l1.Unlock(); err != nil {
		t.Fatalf("Unlock #1 second call failed: %v", err)
	}
	l2, err := paths.AcquireFileLock(lockPath, true)
	if err != nil {
		t.Fatalf("AcquireFileLock after unlock failed: %v", err)
	}
	if err := l2.Unlock(); err != nil {
		t.Fatalf("Unlock #2 failed: %v", err)
	}
}
