package cli

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/vault"
)

func loadOrDefaultConfig(cfgPath string) (*config.Config, error) {
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || foundation.ExitCode(err) == foundation.ExitNotFound {
			return config.DefaultConfig(), nil
		}
		return nil, err
	}
	return cfg, nil
}

func buildLazyVaultGetter(ctx context.Context, home string, cfg *config.Config, explicitPass string, ioCfg IO) (func(string) (string, error), error) {
	if !configUsesVault(cfg) {
		return nil, nil
	}
	v, err := openVaultReadOnlyForCLI(ctx, home, explicitPass, ioCfg)
	if err != nil {
		return nil, err
	}
	return func(id string) (string, error) {
		sec, err := v.Get(ctx, id)
		if err == nil {
			ioCfg.Redactor.Add(sec)
		}
		return sec, err
	}, nil
}

func configUsesVault(cfg *config.Config) bool {
	if cfg == nil {
		return false
	}
	if isVaultKeyRef(cfg.Server.ManagementSecret) {
		return true
	}
	for _, p := range cfg.Providers {
		if isVaultKeyRef(p.APIKey) {
			return true
		}
		for _, k := range p.Keys {
			if isVaultKeyRef(k.APIKey) {
				return true
			}
		}
	}
	return false
}

func isVaultKeyRef(raw string) bool {
	ref, err := config.ParseKeyRef(raw)
	return err == nil && ref.Kind == config.KeyRefVault
}

func cleanupProviderVaultSecrets(ctx context.Context, home string, cfg *config.Config, p config.ProviderConfig, ioCfg IO) error {
	if p.APIKey != "" {
		if err := cleanupUnusedVaultSecret(ctx, home, cfg, p.APIKey, ioCfg); err != nil {
			return err
		}
	}
	for _, k := range p.Keys {
		if err := cleanupUnusedVaultSecret(ctx, home, cfg, k.APIKey, ioCfg); err != nil {
			return err
		}
	}
	return nil
}

func cleanupUnusedVaultSecret(ctx context.Context, home string, cfg *config.Config, keyRef string, ioCfg IO) error {
	ref, err := config.ParseKeyRef(keyRef)
	if err != nil {
		return err
	}
	if ref.Kind != config.KeyRefVault || vaultRefStillUsed(cfg, ref.Name) {
		return nil
	}
	v, err := openVaultForCLI(ctx, home, "", ioCfg)
	if err != nil {
		return err
	}
	return v.Delete(ctx, ref.Name)
}

func vaultRefStillUsed(cfg *config.Config, secretID string) bool {
	if keyRefMatchesVault(cfg.Server.ManagementSecret, secretID) {
		return true
	}
	for _, other := range cfg.Providers {
		if keyRefMatchesVault(other.APIKey, secretID) {
			return true
		}
		for _, k := range other.Keys {
			if keyRefMatchesVault(k.APIKey, secretID) {
				return true
			}
		}
	}
	return false
}

func keyRefMatchesVault(raw, secretID string) bool {
	ref, err := config.ParseKeyRef(raw)
	return err == nil && ref.Kind == config.KeyRefVault && ref.Name == secretID
}

func openVaultReadOnlyForCLI(ctx context.Context, home, explicitPass string, ioCfg IO) (*vault.Vault, error) {
	mode, err := vault.ResolveMode(ioCfg.Getenv)
	if err != nil {
		return nil, err
	}
	return vault.Open(ctx, vault.Options{
		HomeDir:    home,
		Mode:       mode,
		Passphrase: explicitPass,
		ReadOnly:   true,
		Getenv:     ioCfg.Getenv,
	})
}

func registerConfigEnvSecrets(cfg *config.Config, ioCfg IO) {
	if cfg == nil || ioCfg.Redactor == nil {
		return
	}
	addEnvRef := func(raw string) {
		ref, err := config.ParseKeyRef(raw)
		if err != nil || ref.Kind != config.KeyRefEnv {
			return
		}
		if val := strings.TrimSpace(ioCfg.Getenv(ref.Name)); val != "" {
			ioCfg.Redactor.Add(val)
		}
	}
	addEnvRef(cfg.Server.ManagementSecret)
	for _, p := range cfg.Providers {
		addEnvRef(p.APIKey)
		for _, k := range p.Keys {
			addEnvRef(k.APIKey)
		}
	}
}
