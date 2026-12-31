package vault

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

// ResolveMode returns the requested credential store mode (defaults to keychain).
func ResolveMode(getenv func(string) string) (StoreMode, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.ToLower(strings.TrimSpace(getenv("TEA_AI_CREDENTIAL_STORE")))
	switch raw {
	case "", string(ModeKeychain):
		return ModeKeychain, nil
	case string(ModeEncryptedFile):
		return ModeEncryptedFile, nil
	default:
		return "", foundation.NewError(
			foundation.ExitSecurity,
			foundation.CategoryVault,
			fmt.Sprintf("unsupported TEA_AI_CREDENTIAL_STORE %q (expected keychain or encrypted-file)", raw),
		)
	}
}

// ResolvePassphrase retrieves the passphrase for encrypted-file mode from an
// explicit override, TEA_AI_VAULT_PASSPHRASE_FILE (0600), or TEA_AI_VAULT_PASSPHRASE.
// Trailing CR/LF line endings are trimmed consistently across all sources while
// preserving intentional leading/trailing spaces in non-empty passphrases.
func ResolvePassphrase(explicit string, getenv func(string) string) (string, error) {
	if pass := strings.TrimRight(explicit, "\r\n"); strings.TrimSpace(pass) != "" {
		return pass, nil
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if filePath := strings.TrimSpace(getenv("TEA_AI_VAULT_PASSPHRASE_FILE")); filePath != "" {
		return readPassphraseFile(filePath)
	}
	if raw := strings.TrimRight(getenv("TEA_AI_VAULT_PASSPHRASE"), "\r\n"); strings.TrimSpace(raw) != "" {
		return raw, nil
	}
	return "", foundation.NewError(
		foundation.ExitSecurity,
		foundation.CategoryVault,
		"encrypted-file vault requires a passphrase via TEA_AI_VAULT_PASSPHRASE_FILE or TEA_AI_VAULT_PASSPHRASE",
	)
}

func readPassphraseFile(filePath string) (string, error) {
	if err := paths.RefuseSymlink(filePath); err != nil {
		return "", foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return "", foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, fmt.Sprintf("stat passphrase file: %v", err)).WithCause(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return "", foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "passphrase file must have 0600 permissions (no group/other access)")
	}
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return "", foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, fmt.Sprintf("read passphrase file: %v", err)).WithCause(err)
	}
	pass := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(pass) == "" {
		return "", foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "passphrase file is empty")
	}
	return pass, nil
}

// FilePath returns the encrypted vault file path in homeDir for mode.
func FilePath(homeDir string, mode StoreMode) string {
	if mode == ModeEncryptedFile {
		return filepath.Join(homeDir, encryptedFileVaultFile)
	}
	return filepath.Join(homeDir, keychainVaultFile)
}

// CheckBackendConflict fails closed if homeDir is a symlink or if an encrypted
// vault file from the opposite backend exists in homeDir, preventing silent
// dual-vault splits or symlink escapes on read-only vault operations.
func CheckBackendConflict(homeDir string, mode StoreMode) error {
	if err := paths.RefuseSymlink(homeDir); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	otherFile := encryptedFileVaultFile
	if mode == ModeEncryptedFile {
		otherFile = keychainVaultFile
	}
	otherPath := filepath.Join(homeDir, otherFile)
	if _, err := os.Lstat(otherPath); err == nil {
		return foundation.NewError(
			foundation.ExitSecurity,
			foundation.CategoryVault,
			fmt.Sprintf("vault backend conflict: %s exists while opening %s mode", otherFile, mode),
		).WithHint("Set TEA_AI_CREDENTIAL_STORE to match the existing vault backend.").WithCause(ErrBackendConflict)
	}
	return nil
}
