package paths

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

var (
	ErrSymlink  = errors.New("symbolic link refused")
	ErrLockHeld = errors.New("file lock is held by another process")
)

// SensitiveEnvVars lists environment variables that must be stripped before
// spawning detached child processes.
var SensitiveEnvVars = []string{
	"TEA_AI_VAULT_PASSPHRASE",
	"TEA_AI_VAULT_PASSPHRASE_FILE",
	"TEA_AI_API_KEY",
	"TEA_AI_MANAGEMENT_SECRET",
}

// ResolveHome returns the effective tea-ai home directory ($TEA_AI_HOME or ~/.tea-ai).
func ResolveHome(getenv func(string) string) (string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	if raw := strings.TrimSpace(getenv("TEA_AI_HOME")); raw != "" {
		if strings.ContainsRune(raw, 0) {
			return "", errors.New("TEA_AI_HOME contains invalid NUL byte")
		}
		return filepath.Clean(raw), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory: %w", err)
	}
	return filepath.Join(home, ".tea-ai"), nil
}

// ConfigPath returns $TEA_AI_CONFIG if set, otherwise <home>/config.yaml.
func ConfigPath(home string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if raw := strings.TrimSpace(getenv("TEA_AI_CONFIG")); raw != "" {
		return filepath.Clean(raw)
	}
	return filepath.Join(home, "config.yaml")
}

// ScrubSensitiveEnv returns a copy of env with all SensitiveEnvVars removed
// (case-insensitive key match for cross-platform safety).
func ScrubSensitiveEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if isSensitiveEnvKey(key) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func isSensitiveEnvKey(key string) bool {
	for _, sensitive := range SensitiveEnvVars {
		if strings.EqualFold(key, sensitive) {
			return true
		}
	}
	return false
}

// RefuseSymlink returns ErrSymlink when path exists and is a symlink or reparse point.
func RefuseSymlink(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if isReparsePoint(info) {
		return fmt.Errorf("%w: %s", ErrSymlink, path)
	}
	return nil
}

// EnsurePrivateDir creates dir (and missing descendants) without following
// symlinks at dir or its newly created components, enforcing 0700/owner checks.
func EnsurePrivateDir(dir string) error {
	clean := filepath.Clean(dir)
	if clean == "" || clean == "." {
		return errors.New("directory path must not be empty")
	}
	if err := createMissingDirs(clean); err != nil {
		return err
	}
	return verifyPrivateDir(clean)
}

func createMissingDirs(clean string) error {
	if err := RefuseSymlink(clean); err != nil {
		return err
	}
	missing, err := collectMissingDirs(clean)
	if err != nil {
		return err
	}
	for i := len(missing) - 1; i >= 0; i-- {
		cur := missing[i]
		if err := RefuseSymlink(cur); err != nil {
			return err
		}
		if err := os.Mkdir(cur, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create private dir %s: %w", cur, err)
		}
	}
	return nil
}

func verifyPrivateDir(clean string) error {
	info, err := os.Lstat(clean)
	if err != nil {
		return err
	}
	if isReparsePoint(info) {
		return fmt.Errorf("%w: %s", ErrSymlink, clean)
	}
	if !info.IsDir() {
		return fmt.Errorf("path exists and is not a directory: %s", clean)
	}
	return hardenPrivateDir(clean, info)
}

func collectMissingDirs(dir string) ([]string, error) {
	var missing []string
	cur := dir
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if isReparsePoint(info) && cur == dir {
				return nil, fmt.Errorf("%w: %s", ErrSymlink, cur)
			}
			if !info.IsDir() && !isReparsePoint(info) {
				return nil, fmt.Errorf("ancestor is not a directory: %s", cur)
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return missing, nil
}

// AtomicWriteFile writes data to a 0600 temp file in the destination directory,
// fsyncs it, enforces perm, and atomically replaces path after refusing symlinks.
func AtomicWriteFile(path string, data []byte, perm fs.FileMode) error {
	clean := filepath.Clean(path)
	dir := filepath.Dir(clean)
	if err := refuseDirAndTargetSymlinks(dir, clean); err != nil {
		return err
	}
	tmpPath, err := writeTempSynced(dir, data, perm)
	if err != nil {
		return err
	}
	if err := replaceTargetAtomically(tmpPath, clean); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func refuseDirAndTargetSymlinks(dir, target string) error {
	if err := RefuseSymlink(dir); err != nil {
		return err
	}
	return RefuseSymlink(target)
}

func writeTempSynced(dir string, data []byte, perm fs.FileMode) (string, error) {
	tmp, err := os.CreateTemp(dir, ".tea-ai-tmp-*")
	if err != nil {
		return "", fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	if err := flushAndClose(tmp, data); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	if err := hardenFilePerm(tmpPath, perm); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return tmpPath, nil
}

func flushAndClose(f *os.File, data []byte) error {
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	return nil
}

func replaceTargetAtomically(tmpPath, destPath string) error {
	if err := RefuseSymlink(destPath); err != nil {
		return err
	}
	if err := atomicReplaceFile(tmpPath, destPath); err != nil {
		return fmt.Errorf("replace %s: %w", destPath, err)
	}
	return nil
}
