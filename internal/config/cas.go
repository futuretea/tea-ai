package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

// ErrConfigConflict indicates an optimistic concurrency (If-Match ETag) mismatch.
var ErrConfigConflict = errors.New("config.yaml was modified concurrently (ETag mismatch)")

// ComputeETag returns a strong quoted SHA-256 ETag for raw YAML bytes.
func ComputeETag(raw []byte) string {
	sum := sha256.Sum256(raw)
	return fmt.Sprintf(`"sha256:%s"`, hex.EncodeToString(sum[:]))
}

// ReadRawWithETag reads raw config.yaml bytes and computes its strong ETag.
// If config.yaml does not exist yet, it serializes DefaultConfig() without creating the file.
func ReadRawWithETag(path string) ([]byte, string, error) {
	if err := paths.RefuseSymlink(path); err != nil {
		return nil, "", foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return nil, "", foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("read config.yaml: %v", err)).WithCause(err)
		}
		raw, err = yaml.Marshal(DefaultConfig())
		if err != nil {
			return nil, "", foundation.NewError(foundation.ExitInternal, foundation.CategoryConfig, fmt.Sprintf("marshal default config: %v", err)).WithCause(err)
		}
	}
	return raw, ComputeETag(raw), nil
}

func prepareRawCAS(expectedETag string, rawYAML []byte) (string, *Config, error) {
	want := strings.TrimSpace(expectedETag)
	if want == "" || want == "*" {
		return "", nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "exact If-Match ETag is required")
	}
	if len(strings.TrimSpace(string(rawYAML))) == 0 {
		return "", nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "config.yaml body must not be empty")
	}
	next, err := DecodeBytes(rawYAML)
	if err != nil {
		return "", nil, err
	}
	return want, next, nil
}

func writeRawWithNewline(path string, rawYAML []byte) (string, error) {
	toWrite := append([]byte(nil), rawYAML...)
	if len(toWrite) > 0 && toWrite[len(toWrite)-1] != '\n' {
		toWrite = append(toWrite, '\n')
	}
	if err := paths.AtomicWriteFile(path, toWrite, 0o600); err != nil {
		return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("write config.yaml: %v", err)).WithCause(err)
	}
	return ComputeETag(toWrite), nil
}

func prepareAndLockConfig(path string) (*paths.FileLock, error) {
	if err := paths.RefuseSymlink(path); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	if err := paths.EnsurePrivateDir(filepath.Dir(filepath.Clean(path))); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	lock, err := paths.AcquireFileLock(path+".lock", false)
	if err != nil {
		return nil, foundation.NewError(foundation.ExitDaemon, foundation.CategoryConfig, fmt.Sprintf("lock config file: %v", err)).WithCause(err)
	}
	return lock, nil
}

// SaveRawCAS validates rawYAML strictly (rejecting unknown fields and plaintext secrets),
// enforces expectedETag match under an exclusive file lock, runs optional pre-write
// validation (e.g. vault readiness), and atomically writes rawYAML with 0600 permissions.
func SaveRawCAS(
	path string,
	expectedETag string,
	rawYAML []byte,
	validateBeforeSave func(*Config) error,
) (*Config, string, error) {
	want, next, err := prepareRawCAS(expectedETag, rawYAML)
	if err != nil {
		return nil, "", err
	}
	lock, err := prepareAndLockConfig(path)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = lock.Unlock() }()

	_, currentETag, err := ReadRawWithETag(path)
	if err != nil {
		return nil, "", err
	}
	if currentETag != want {
		return nil, "", foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, ErrConfigConflict.Error()).WithCause(ErrConfigConflict)
	}
	if validateBeforeSave != nil {
		if err := validateBeforeSave(next); err != nil {
			return nil, "", err
		}
	}
	newETag, err := writeRawWithNewline(path, rawYAML)
	if err != nil {
		return nil, "", err
	}
	return next, newETag, nil
}

// UpdateFile serializes a read-modify-write config update under config.yaml.lock,
// loading the current file (or DefaultConfig when not yet present), running mutate,
// strictly validating the resulting config (including effective presets), preserving
// YAML comments/formatting, and atomically writing 0600.
func UpdateFile(path string, mutate func(*Config) error) (*Config, error) {
	if mutate == nil {
		return nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "config mutation callback must not be nil")
	}
	lock, err := prepareAndLockConfig(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = lock.Unlock() }()

	cfg, err := loadOrDefaultUnderLock(path)
	if err != nil {
		return nil, err
	}
	if err := mutate(cfg); err != nil {
		return nil, err
	}
	normalizeConfigDefaults(cfg)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	out, err := marshalPreservingComments(path, cfg)
	if err != nil {
		return nil, foundation.NewError(foundation.ExitInternal, foundation.CategoryConfig, fmt.Sprintf("marshal config.yaml: %v", err)).WithCause(err)
	}
	if err := paths.AtomicWriteFile(path, out, 0o600); err != nil {
		return nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("write config.yaml: %v", err)).WithCause(err)
	}
	return cfg, nil
}

func loadOrDefaultUnderLock(path string) (*Config, error) {
	cfg, err := LoadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultConfig(), nil
		}
		return nil, err
	}
	return cfg, nil
}

func normalizeConfigDefaults(cfg *Config) {
	if cfg.Version == 0 {
		cfg.Version = CurrentVersion
	}
	if cfg.Providers == nil {
		cfg.Providers = map[string]ProviderConfig{}
	}
	if cfg.Groups == nil {
		cfg.Groups = map[string]RouteGroupConfig{}
	}
}
