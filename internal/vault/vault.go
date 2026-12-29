package vault

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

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
	ReadOnly      bool
	Getenv        func(string) string
	KeychainStore MasterKeyStore
}

// Vault provides concurrency-safe encrypted storage for provider API keys
// with an in-memory cache keyed on file identity (os.SameFile + size + mtime)
// so hot paths never re-run Argon2id.
type Vault struct {
	mu         sync.RWMutex
	homeDir    string
	mode       StoreMode
	filePath   string
	lockPath   string
	masterKey  []byte
	passphrase string
	readOnly   bool

	cachedSecrets map[string]string
	cachedInfo    os.FileInfo
	cachedMissing bool
	cacheLoaded   bool
}

// OpenReadOnly initializes a read-only Vault handle that never creates a
// keychain master key or writes encrypted files to disk.
func OpenReadOnly(ctx context.Context, opts Options) (*Vault, error) {
	opts.ReadOnly = true
	return Open(ctx, opts)
}

// DeleteIfPresent removes id from the vault file for opts when that vault file
// exists on disk. When no vault file exists yet, it still enforces mode and
// backend-conflict checks and returns nil without creating a keychain master key.
func DeleteIfPresent(ctx context.Context, opts Options, id string) error {
	mode := opts.Mode
	if mode == "" {
		var err error
		mode, err = ResolveMode(opts.Getenv)
		if err != nil {
			return err
		}
	}
	if err := CheckBackendConflict(opts.HomeDir, mode); err != nil {
		return err
	}
	vaultFile := keychainVaultFile
	if mode == ModeEncryptedFile {
		vaultFile = encryptedFileVaultFile
	}
	vaultPath := filepath.Join(opts.HomeDir, vaultFile)
	if err := paths.RefuseSymlink(vaultPath); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	if _, err := os.Lstat(vaultPath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	opts.Mode = mode
	v, err := Open(ctx, opts)
	if err != nil {
		return err
	}
	return v.Delete(ctx, id)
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
	if err := CheckBackendConflict(opts.HomeDir, mode); err != nil {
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

	key, vaultExists, err := resolveKeychainMasterKey(ctx, opts, vaultPath, vaultExists, store)
	if err != nil {
		return nil, err
	}
	v := &Vault{
		homeDir:   opts.HomeDir,
		mode:      ModeKeychain,
		filePath:  vaultPath,
		lockPath:  filepath.Join(opts.HomeDir, vaultLockFile),
		masterKey: key,
		readOnly:  opts.ReadOnly,
	}
	if vaultExists {
		if err := v.warmCacheUnlocked(); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func resolveKeychainMasterKey(ctx context.Context, opts Options, vaultPath string, vaultExists bool, store MasterKeyStore) ([]byte, bool, error) {
	key, err := store.GetMasterKey(ctx)
	if err != nil {
		if !errors.Is(err, ErrMasterKeyMissing) {
			return nil, false, keychainUnavailableError(err)
		}
		if vaultExists {
			return nil, false, foundation.NewError(
				foundation.ExitSecurity,
				foundation.CategoryVault,
				"keychain-vault.enc exists but system keychain master key is missing",
			).WithCause(ErrMasterKeyMissing)
		}
		if opts.ReadOnly {
			return nil, false, foundation.NewError(
				foundation.ExitSecurity,
				foundation.CategoryVault,
				"system keychain master key is missing (read-only check)",
			).WithCause(ErrMasterKeyMissing)
		}
		key, vaultExists, err = initKeychainMasterKeyLocked(ctx, opts.HomeDir, vaultPath, store)
		if err != nil {
			return nil, false, err
		}
	}
	if len(key) != masterKeyBytes {
		return nil, false, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "invalid master key length from keychain")
	}
	return key, vaultExists, nil
}

func keychainUnavailableError(err error) error {
	return foundation.NewError(
		foundation.ExitSecurity,
		foundation.CategoryVault,
		fmt.Sprintf("system keychain unavailable: %v", err),
	).WithHint("Switch to TEA_AI_CREDENTIAL_STORE=encrypted-file with TEA_AI_VAULT_PASSPHRASE_FILE on headless machines.").WithCause(err)
}

func initKeychainMasterKeyLocked(ctx context.Context, homeDir, vaultPath string, store MasterKeyStore) ([]byte, bool, error) {
	if err := paths.EnsurePrivateDir(homeDir); err != nil {
		return nil, false, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	lock, err := paths.AcquireFileLock(filepath.Join(homeDir, vaultLockFile), false)
	if err != nil {
		return nil, false, foundation.NewError(foundation.ExitDaemon, foundation.CategoryVault, fmt.Sprintf("lock vault: %v", err)).WithCause(err)
	}
	defer func() { _ = lock.Unlock() }()

	if err := CheckBackendConflict(homeDir, ModeKeychain); err != nil {
		return nil, false, err
	}
	if err := paths.RefuseSymlink(vaultPath); err != nil {
		return nil, false, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	_, statErr := os.Lstat(vaultPath)
	vaultExists := statErr == nil

	key, err := store.GetMasterKey(ctx)
	if err == nil {
		return key, vaultExists, nil
	}
	if !errors.Is(err, ErrMasterKeyMissing) {
		return nil, false, keychainUnavailableError(err)
	}
	if vaultExists {
		return nil, false, foundation.NewError(
			foundation.ExitSecurity,
			foundation.CategoryVault,
			"keychain-vault.enc exists but system keychain master key is missing",
		).WithCause(ErrMasterKeyMissing)
	}
	key, err = generateMasterKey(ctx, store)
	return key, false, err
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
		readOnly:   opts.ReadOnly,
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
	return v.mutateLocked(func(secrets map[string]string) bool {
		secrets[id] = secret
		return true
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

// Delete removes id from the vault if present. Deleting a missing secret or
// calling Delete before any vault file exists returns nil without creating or
// re-encrypting files on disk.
func (v *Vault) Delete(_ context.Context, id string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.readOnly {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "vault opened in read-only mode")
	}
	if err := paths.RefuseSymlink(v.filePath); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	if _, err := os.Lstat(v.filePath); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return v.mutateLocked(func(secrets map[string]string) bool {
		if _, exists := secrets[id]; !exists {
			return false
		}
		delete(secrets, id)
		return true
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

func (v *Vault) mutateLocked(fn func(map[string]string) bool) error {
	if v.readOnly {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "vault opened in read-only mode")
	}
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
	if !fn(secrets) {
		return nil
	}
	if err := v.writeSecretsUnlocked(secrets); err != nil {
		return err
	}
	info, _ := os.Lstat(v.filePath)
	v.setCacheUnlocked(secrets, info)
	return nil
}
