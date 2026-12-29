package vault

import (
	"context"
	"os"
	"strings"
	"sync"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/redact"
)

// ResolverOptions configures a thread-safe lazy read-only SecretResolver.
type ResolverOptions struct {
	HomeDir       string
	Mode          StoreMode
	Passphrase    string
	Getenv        func(string) string
	KeychainStore MasterKeyStore
	Redactor      *redact.Registry
}

// SecretResolver lazily opens the encrypted vault in read-only mode on demand,
// resolves KeyRefs against env/vault/none, and automatically registers every
// resolved secret with Redactor.
type SecretResolver struct {
	opts   ResolverOptions
	mu     sync.Mutex
	opened *Vault
}

// NewSecretResolver constructs a thread-safe lazy read-only SecretResolver.
func NewSecretResolver(opts ResolverOptions) *SecretResolver {
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	r := &SecretResolver{opts: opts}
	if opts.Passphrase != "" {
		r.redact(opts.Passphrase)
	}
	return r
}

// Get retrieves secret id from the read-only vault (opening lazily on first use)
// and registers the resolved value with Redactor.
func (r *SecretResolver) Get(ctx context.Context, id string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	v, err := r.ensureOpen(ctx)
	if err != nil {
		return "", err
	}
	sec, err := v.Get(ctx, id)
	if err != nil {
		return "", err
	}
	r.redact(sec)
	return sec, nil
}

// VaultGetFunc returns a func(string) (string, error) adapter bound to ctx for
// config.ResolveKeyRef, config.ResolveProviderKey, and gateway.Options.VaultGet.
func (r *SecretResolver) VaultGetFunc(ctx context.Context) func(string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	return func(id string) (string, error) {
		return r.Get(ctx, id)
	}
}

// ResolveKeyRef resolves a single KeyRef (env, vault, or none) and registers
// any resolved plaintext secret with Redactor.
func (r *SecretResolver) ResolveKeyRef(ctx context.Context, rawRef string) (string, error) {
	sec, err := config.ResolveKeyRef(rawRef, r.opts.Getenv, r.VaultGetFunc(ctx))
	if err == nil && sec != "" {
		r.redact(sec)
	}
	return sec, err
}

// ResolveProviderKey resolves a provider's first enabled KeyRef and registers
// any resolved plaintext secret with Redactor.
func (r *SecretResolver) ResolveProviderKey(ctx context.Context, p config.ProviderConfig) (string, error) {
	sec, err := config.ResolveProviderKey(p, r.opts.Getenv, r.VaultGetFunc(ctx))
	if err == nil && sec != "" {
		r.redact(sec)
	}
	return sec, err
}

// EnsureReady registers all configured environment secrets with Redactor and,
// ONLY when enabled providers or server.management_secret reference vault:
// secrets, opens the vault read-only and verifies every enabled secret exists.
func (r *SecretResolver) EnsureReady(ctx context.Context, cfg *config.Config) error {
	if cfg == nil {
		return nil
	}
	for _, envName := range cfg.EnvRefNames() {
		if val := strings.TrimSpace(r.opts.Getenv(envName)); val != "" {
			r.redact(val)
		}
	}
	vaultIDs := cfg.VaultSecretIDs(true)
	if len(vaultIDs) == 0 {
		return nil
	}
	v, err := r.ensureOpen(ctx)
	if err != nil {
		return err
	}
	for _, id := range vaultIDs {
		sec, err := v.Get(ctx, id)
		if err != nil {
			return err
		}
		r.redact(sec)
	}
	return nil
}

func (r *SecretResolver) ensureOpen(ctx context.Context) (*Vault, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.opened != nil {
		return r.opened, nil
	}
	v, err := OpenReadOnly(ctx, Options{
		HomeDir:       r.opts.HomeDir,
		Mode:          r.opts.Mode,
		Passphrase:    r.opts.Passphrase,
		Getenv:        r.opts.Getenv,
		KeychainStore: r.opts.KeychainStore,
	})
	if err != nil {
		return nil, err
	}
	r.opened = v
	return v, nil
}

func (r *SecretResolver) redact(secret string) {
	if r.opts.Redactor != nil && secret != "" {
		r.opts.Redactor.Add(secret)
	}
}
