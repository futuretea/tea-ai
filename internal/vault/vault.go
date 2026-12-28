package vault

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

type StoreMode string

const (
	ModeKeychain      StoreMode = "keychain"
	ModeEncryptedFile StoreMode = "encrypted-file"

	keychainVaultFile      = "keychain-vault.enc"
	encryptedFileVaultFile = "credentials.enc"
	vaultLockFile          = "vault.lock"
)

var (
	ErrKeychainUnavailable = errors.New("system keychain unavailable")
	ErrMasterKeyMissing    = errors.New("vault master key missing")
	ErrSecretNotFound      = errors.New("secret not found")
	ErrBackendConflict     = errors.New("vault backend conflict")
)

// MasterKeyStore abstracts the OS Keychain backend storing a single 256-bit
// master key for keychain-vault.enc.
type MasterKeyStore interface {
	GetMasterKey(ctx context.Context) ([]byte, error)
	SetMasterKey(ctx context.Context, key []byte) error
}

type Options struct {
	HomeDir       string
	Mode          StoreMode
	Passphrase    string
	Getenv        func(string) string
	KeychainStore MasterKeyStore
}

// Vault provides concurrency-safe encrypted storage for provider API keys
// with an in-memory cache keyed on file stat so hot paths never re-run Argon2id.
type Vault struct {
	mu         sync.RWMutex
	homeDir    string
	mode       StoreMode
	filePath   string
	lockPath   string
	masterKey  []byte
	passphrase string

	cachedSecrets map[string]string
	cachedModTime time.Time
	cachedSize    int64
	cacheLoaded   bool
}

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
func ResolvePassphrase(explicit string, getenv func(string) string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		return trimmed, nil
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if filePath := strings.TrimSpace(getenv("TEA_AI_VAULT_PASSPHRASE_FILE")); filePath != "" {
		return readPassphraseFile(filePath)
	}
	if raw := strings.TrimSpace(getenv("TEA_AI_VAULT_PASSPHRASE")); raw != "" {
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

// Open initializes a Vault handle, refusing backend conflicts and missing master keys.
func Open(ctx context.Context, opts Options) (*Vault, error) {
	mode := opts.Mode
	if mode == "" {
		var err error
		mode, err = ResolveMode(opts.Getenv)
		if err != nil {
			return nil, err
		}
	}
	if err := checkBackendConflict(opts.HomeDir, mode); err != nil {
		return nil, err
	}
	switch mode {
	case ModeKeychain:
		return openKeychainVault(ctx, opts)
	case ModeEncryptedFile:
		return openEncryptedFileVault(opts)
	default:
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, fmt.Sprintf("unknown vault mode %q", mode))
	}
}

func checkBackendConflict(homeDir string, mode StoreMode) error {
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

func openKeychainVault(ctx context.Context, opts Options) (*Vault, error) {
	store := opts.KeychainStore
	if store == nil {
		store = defaultKeychainStore()
	}
	vaultPath := filepath.Join(opts.HomeDir, keychainVaultFile)
	if err := paths.RefuseSymlink(vaultPath); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	_, statErr := os.Lstat(vaultPath)
	vaultExists := statErr == nil

	key, err := store.GetMasterKey(ctx)
	if err != nil {
		if !errors.Is(err, ErrMasterKeyMissing) {
			return nil, foundation.NewError(
				foundation.ExitSecurity,
				foundation.CategoryVault,
				fmt.Sprintf("system keychain unavailable: %v", err),
			).WithHint("Switch to TEA_AI_CREDENTIAL_STORE=encrypted-file with TEA_AI_VAULT_PASSPHRASE_FILE on headless machines.").WithCause(err)
		}
		if vaultExists {
			return nil, foundation.NewError(
				foundation.ExitSecurity,
				foundation.CategoryVault,
				"keychain-vault.enc exists but system keychain master key is missing",
			).WithCause(ErrMasterKeyMissing)
		}
		key, err = generateMasterKey(ctx, store)
		if err != nil {
			return nil, err
		}
	}
	if len(key) != masterKeyBytes {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "invalid master key length from keychain")
	}
	v := &Vault{
		homeDir:   opts.HomeDir,
		mode:      ModeKeychain,
		filePath:  vaultPath,
		lockPath:  filepath.Join(opts.HomeDir, vaultLockFile),
		masterKey: key,
	}
	if vaultExists {
		if err := v.warmCacheUnlocked(); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func generateMasterKey(ctx context.Context, store MasterKeyStore) ([]byte, error) {
	key := make([]byte, masterKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, foundation.NewError(foundation.ExitInternal, foundation.CategoryVault, fmt.Sprintf("generate master key: %v", err))
	}
	if err := store.SetMasterKey(ctx, key); err != nil {
		return nil, foundation.NewError(
			foundation.ExitSecurity,
			foundation.CategoryVault,
			fmt.Sprintf("persist master key in system keychain: %v", err),
		).WithHint("Switch to TEA_AI_CREDENTIAL_STORE=encrypted-file on headless machines.").WithCause(err)
	}
	return key, nil
}

func openEncryptedFileVault(opts Options) (*Vault, error) {
	pass, err := ResolvePassphrase(opts.Passphrase, opts.Getenv)
	if err != nil {
		return nil, err
	}
	vaultPath := filepath.Join(opts.HomeDir, encryptedFileVaultFile)
	if err := paths.RefuseSymlink(vaultPath); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	v := &Vault{
		homeDir:    opts.HomeDir,
		mode:       ModeEncryptedFile,
		filePath:   vaultPath,
		lockPath:   filepath.Join(opts.HomeDir, vaultLockFile),
		passphrase: pass,
	}
	if _, err := os.Lstat(vaultPath); err == nil {
		if err := v.warmCacheUnlocked(); err != nil {
			return nil, err
		}
	}
	return v, nil
}

// Set stores or overwrites secret under id atomically under an exclusive lock.
func (v *Vault) Set(_ context.Context, id, secret string) error {
	if strings.TrimSpace(id) == "" || strings.TrimSpace(secret) == "" {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryVault, "secret id and value must not be empty")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.mutateLocked(func(secrets map[string]string) {
		secrets[id] = secret
	})
}

// Get returns the decrypted secret stored under id using the stat-validated memory cache.
func (v *Vault) Get(_ context.Context, id string) (string, error) {
	secrets, err := v.getCachedSecrets()
	if err != nil {
		return "", err
	}
	val, ok := secrets[id]
	if !ok {
		return "", foundation.NewError(foundation.ExitNotFound, foundation.CategoryVault, fmt.Sprintf("secret %q not found in vault", id)).WithCause(ErrSecretNotFound)
	}
	return val, nil
}

// Delete removes id from the vault if present.
func (v *Vault) Delete(_ context.Context, id string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.mutateLocked(func(secrets map[string]string) {
		delete(secrets, id)
	})
}

// List returns sorted secret IDs stored in the vault.
func (v *Vault) List(_ context.Context) ([]string, error) {
	secrets, err := v.getCachedSecrets()
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(secrets))
	for k := range secrets {
		ids = append(ids, k)
	}
	sort.Strings(ids)
	return ids, nil
}

func (v *Vault) getCachedSecrets() (map[string]string, error) {
	v.mu.RLock()
	if v.isCacheFreshLocked() {
		snap := cloneSecretsMap(v.cachedSecrets)
		v.mu.RUnlock()
		return snap, nil
	}
	v.mu.RUnlock()

	v.mu.Lock()
	defer v.mu.Unlock()
	if v.isCacheFreshLocked() {
		return cloneSecretsMap(v.cachedSecrets), nil
	}
	if err := v.warmCacheUnlocked(); err != nil {
		return nil, err
	}
	return cloneSecretsMap(v.cachedSecrets), nil
}

func (v *Vault) isCacheFreshLocked() bool {
	if !v.cacheLoaded {
		return false
	}
	info, err := os.Lstat(v.filePath)
	if err != nil {
		return errors.Is(err, os.ErrNotExist) && v.cachedSize == -1
	}
	return info.Size() == v.cachedSize && info.ModTime().Equal(v.cachedModTime)
}

func (v *Vault) warmCacheUnlocked() error {
	secrets, err := v.readSecretsUnlocked()
	if err != nil {
		return err
	}
	v.updateCacheUnlocked(secrets)
	return nil
}

func (v *Vault) updateCacheUnlocked(secrets map[string]string) {
	v.cachedSecrets = cloneSecretsMap(secrets)
	v.cacheLoaded = true
	if info, err := os.Lstat(v.filePath); err == nil {
		v.cachedSize = info.Size()
		v.cachedModTime = info.ModTime()
		return
	}
	v.cachedSize = -1
	v.cachedModTime = time.Time{}
}

func cloneSecretsMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, val := range in {
		out[k] = val
	}
	return out
}

func (v *Vault) mutateLocked(fn func(map[string]string)) error {
	if err := paths.EnsurePrivateDir(v.homeDir); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	lock, err := paths.AcquireFileLock(v.lockPath, false)
	if err != nil {
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryVault, fmt.Sprintf("lock vault: %v", err)).WithCause(err)
	}
	defer func() { _ = lock.Unlock() }()

	secrets, err := v.readSecretsUnlocked()
	if err != nil {
		return err
	}
	fn(secrets)
	if err := v.writeSecretsUnlocked(secrets); err != nil {
		return err
	}
	v.updateCacheUnlocked(secrets)
	return nil
}
