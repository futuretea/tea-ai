//go:build linux

package vault

import (
	"bytes"
	"context"
	"encoding/hex"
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

type linuxKeychainStore struct{}

func defaultKeychainStore() MasterKeyStore { return linuxKeychainStore{} }

func (linuxKeychainStore) GetMasterKey(ctx context.Context) ([]byte, error) {
	bin, err := exec.LookPath("secret-tool")
	if err != nil {
		return nil, fmt.Errorf("%w: secret-tool not installed", ErrKeychainUnavailable)
	}
	runCtx, cancel := context.WithTimeout(ctx, keychainTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, "lookup", "service", keychainService, "account", keychainAccount)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("%w: secret-tool timed out", ErrKeychainUnavailable)
		}
		if strings.TrimSpace(stdout.String()) == "" && strings.TrimSpace(stderr.String()) == "" {
			return nil, ErrMasterKeyMissing
		}
		return nil, fmt.Errorf("%w: secret-tool lookup failed", ErrKeychainUnavailable)
	}
	raw := strings.TrimSpace(stdout.String())
	if raw == "" {
		return nil, ErrMasterKeyMissing
	}
	key, err := hex.DecodeString(raw)
	if err != nil || len(key) != masterKeyBytes {
		return nil, fmt.Errorf("%w: malformed master key in secret-tool", ErrKeychainUnavailable)
	}
	return key, nil
}

func (linuxKeychainStore) SetMasterKey(ctx context.Context, key []byte) error {
	bin, err := exec.LookPath("secret-tool")
	if err != nil {
		return fmt.Errorf("%w: secret-tool not installed", ErrKeychainUnavailable)
	}
	runCtx, cancel := context.WithTimeout(ctx, keychainTimeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, bin, "store", "--label=tea-ai vault master key", "service", keychainService, "account", keychainAccount)
	cmd.Stdin = strings.NewReader(hex.EncodeToString(key))
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: secret-tool store failed", ErrKeychainUnavailable)
	}
	return nil
}
