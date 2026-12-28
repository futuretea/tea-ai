//go:build darwin

package vault

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const (
	keychainService = "tea-ai"
	keychainAccount = "vault-master-key-v1"
	keychainTimeout = 5 * time.Second
)

type darwinKeychainStore struct{}

func defaultKeychainStore() MasterKeyStore { return darwinKeychainStore{} }

func (darwinKeychainStore) GetMasterKey(ctx context.Context) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, keychainTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "/usr/bin/security", "find-generic-password", "-s", keychainService, "-a", keychainAccount, "-w")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("%w: keychain read timed out", ErrKeychainUnavailable)
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 44 {
			return nil, ErrMasterKeyMissing
		}
		return nil, fmt.Errorf("%w: security exit %v", ErrKeychainUnavailable, err)
	}
	raw := strings.TrimSpace(stdout.String())
	key, err := hex.DecodeString(raw)
	if err != nil || len(key) != masterKeyBytes {
		return nil, fmt.Errorf("%w: malformed master key in keychain", ErrKeychainUnavailable)
	}
	return key, nil
}

// SetMasterKey writes the hex-encoded 256-bit key through `security -i` stdin
// so the key never appears in process argv.
func (darwinKeychainStore) SetMasterKey(ctx context.Context, key []byte) error {
	runCtx, cancel := context.WithTimeout(ctx, keychainTimeout)
	defer cancel()

	encoded := hex.EncodeToString(key)
	script := fmt.Sprintf("add-generic-password -U -s %s -a %s -w %s\n", keychainService, keychainAccount, encoded)
	cmd := exec.CommandContext(runCtx, "/usr/bin/security", "-i")
	cmd.Stdin = strings.NewReader(script)
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil {
			return fmt.Errorf("%w: keychain write timed out", ErrKeychainUnavailable)
		}
		return fmt.Errorf("%w: security -i failed", ErrKeychainUnavailable)
	}
	return nil
}
