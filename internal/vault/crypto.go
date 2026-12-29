package vault

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	vaultFormatVersion = 1
	masterKeyBytes     = 32
	saltBytes          = 16
	kdfRaw256   = "keychain-raw-256"
	kdfArgon2id = "argon2id"

	argonTime      uint32 = 3
	argonMemoryKiB uint32 = 64 * 1024
	argonThreads   uint8  = 4
)

type encryptedEnvelope struct {
	Version        int    `json:"version"`
	KDF            string `json:"kdf"`
	SaltHex        string `json:"salt_hex,omitempty"`
	ArgonTime      uint32 `json:"argon2_time,omitempty"`
	ArgonMemoryKiB uint32 `json:"argon2_memory_kib,omitempty"`
	ArgonThreads   uint8  `json:"argon2_threads,omitempty"`
	NonceHex       string `json:"nonce_hex"`
	CiphertextB64  string `json:"ciphertext_b64"`
}

type secretPayload struct {
	Version int               `json:"version"`
	Secrets map[string]string `json:"secrets"`
}

func (v *Vault) readSecretsUnlocked() (map[string]string, error) {
	if err := paths.RefuseSymlink(v.filePath); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	raw, err := os.ReadFile(v.filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, fmt.Sprintf("read vault file: %v", err)).WithCause(err)
	}
	var env encryptedEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, fmt.Sprintf("corrupt vault envelope: %v", err)).WithCause(err)
	}
	return v.decryptEnvelope(&env)
}

func (v *Vault) decryptEnvelope(env *encryptedEnvelope) (map[string]string, error) {
	if env.Version != vaultFormatVersion {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, fmt.Sprintf("unsupported vault version %d", env.Version))
	}
	key, err := v.deriveReadKey(env)
	if err != nil {
		return nil, err
	}
	nonce, err := hex.DecodeString(env.NonceHex)
	if err != nil || len(nonce) != chacha20poly1305.NonceSizeX {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "corrupt vault nonce")
	}
	ct, err := base64.StdEncoding.DecodeString(env.CiphertextB64)
	if err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "corrupt vault ciphertext")
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, foundation.NewError(foundation.ExitInternal, foundation.CategoryVault, err.Error())
	}
	plain, err := aead.Open(nil, nonce, ct, []byte(env.KDF))
	if err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "failed to decrypt vault (wrong passphrase or master key)")
	}
	var payload secretPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "corrupt vault payload")
	}
	if payload.Secrets == nil {
		return map[string]string{}, nil
	}
	return payload.Secrets, nil
}

func (v *Vault) deriveReadKey(env *encryptedEnvelope) ([]byte, error) {
	switch v.mode {
	case ModeKeychain:
		if env.KDF != kdfRaw256 {
			return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "vault KDF mismatch for keychain mode")
		}
		return v.masterKey, nil
	case ModeEncryptedFile:
		if env.KDF != kdfArgon2id {
			return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "vault KDF mismatch for encrypted-file mode")
		}
		salt, err := hex.DecodeString(env.SaltHex)
		if err != nil || len(salt) != saltBytes {
			return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "corrupt argon2 salt")
		}
		if env.ArgonTime == 0 || env.ArgonMemoryKiB == 0 || env.ArgonThreads == 0 {
			return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "invalid argon2 parameters")
		}
		return argon2.IDKey([]byte(v.passphrase), salt, env.ArgonTime, env.ArgonMemoryKiB, env.ArgonThreads, masterKeyBytes), nil
	default:
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "unsupported vault mode")
	}
}

func (v *Vault) writeSecretsUnlocked(secrets map[string]string) error {
	plain, err := json.Marshal(secretPayload{Version: vaultFormatVersion, Secrets: secrets})
	if err != nil {
		return foundation.NewError(foundation.ExitInternal, foundation.CategoryVault, err.Error())
	}
	env, key, err := v.prepareWriteKey()
	if err != nil {
		return err
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	if _, err := rand.Read(nonce); err != nil {
		return foundation.NewError(foundation.ExitInternal, foundation.CategoryVault, err.Error())
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return foundation.NewError(foundation.ExitInternal, foundation.CategoryVault, err.Error())
	}
	ct := aead.Seal(nil, nonce, plain, []byte(env.KDF))
	env.NonceHex = hex.EncodeToString(nonce)
	env.CiphertextB64 = base64.StdEncoding.EncodeToString(ct)

	encoded, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		return foundation.NewError(foundation.ExitInternal, foundation.CategoryVault, err.Error())
	}
	encoded = append(encoded, '\n')
	if err := paths.AtomicWriteFile(v.filePath, encoded, 0o600); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, fmt.Sprintf("write vault file: %v", err)).WithCause(err)
	}
	return nil
}

func (v *Vault) prepareWriteKey() (encryptedEnvelope, []byte, error) {
	switch v.mode {
	case ModeKeychain:
		return encryptedEnvelope{
			Version: vaultFormatVersion,
			KDF:     kdfRaw256,
		}, v.masterKey, nil
	case ModeEncryptedFile:
		salt := make([]byte, saltBytes)
		if _, err := rand.Read(salt); err != nil {
			return encryptedEnvelope{}, nil, foundation.NewError(foundation.ExitInternal, foundation.CategoryVault, err.Error())
		}
		key := argon2.IDKey([]byte(v.passphrase), salt, argonTime, argonMemoryKiB, argonThreads, masterKeyBytes)
		return encryptedEnvelope{
			Version:        vaultFormatVersion,
			KDF:            kdfArgon2id,
			SaltHex:        hex.EncodeToString(salt),
			ArgonTime:      argonTime,
			ArgonMemoryKiB: argonMemoryKiB,
			ArgonThreads:   argonThreads,
		}, key, nil
	default:
		return encryptedEnvelope{}, nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "unsupported vault mode")
	}
}

func (v *Vault) isCacheFreshLocked() bool {
	if !v.cacheLoaded {
		return false
	}
	if err := paths.RefuseSymlink(v.filePath); err != nil {
		return false
	}
	info, err := os.Lstat(v.filePath)
	if err != nil {
		return errors.Is(err, os.ErrNotExist) && v.cachedMissing
	}
	if info.Mode()&os.ModeSymlink != 0 || v.cachedMissing || v.cachedInfo == nil {
		return false
	}
	return os.SameFile(v.cachedInfo, info) &&
		info.Size() == v.cachedInfo.Size() &&
		info.ModTime().Equal(v.cachedInfo.ModTime())
}

func (v *Vault) warmCacheUnlocked() error {
	if err := paths.RefuseSymlink(v.filePath); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, err.Error()).WithCause(err)
	}
	info, statErr := os.Lstat(v.filePath)
	if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, fmt.Sprintf("stat vault file: %v", statErr)).WithCause(statErr)
	}
	secrets, err := v.readSecretsUnlocked()
	if err != nil {
		return err
	}
	var cachedInfo os.FileInfo
	if statErr == nil {
		cachedInfo = info
	}
	v.setCacheUnlocked(secrets, cachedInfo)
	return nil
}

func (v *Vault) setCacheUnlocked(secrets map[string]string, info os.FileInfo) {
	v.cachedSecrets = cloneSecretsMap(secrets)
	v.cacheLoaded = true
	if info != nil && info.Mode()&os.ModeSymlink == 0 {
		v.cachedInfo = info
		v.cachedMissing = false
		return
	}
	v.cachedInfo = nil
	v.cachedMissing = true
}

func cloneSecretsMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, val := range in {
		out[k] = val
	}
	return out
}
