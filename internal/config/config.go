package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"

	"go.yaml.in/yaml/v3"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	CurrentVersion    = 1
	DefaultListenAddr = "127.0.0.1:3435"
)

type KeyRefKind string

const (
	KeyRefEnv   KeyRefKind = "env"
	KeyRefVault KeyRefKind = "vault"
	KeyRefNone  KeyRefKind = "none"
)

type ParsedKeyRef struct {
	Kind KeyRefKind
	Name string
}

type Config struct {
	Version   int                       `yaml:"version"`
	Server    ServerConfig              `yaml:"server,omitempty"`
	Providers map[string]ProviderConfig `yaml:"providers,omitempty"`
}

type ServerConfig struct {
	Listen string `yaml:"listen,omitempty"`
}

type EndpointsConfig struct {
	Chat      string `yaml:"chat,omitempty"`
	Responses string `yaml:"responses,omitempty"`
	Anthropic string `yaml:"anthropic,omitempty"`
	Gemini    string `yaml:"gemini,omitempty"`
}

type ModelPricingOverride struct {
	Input      *float64 `yaml:"input,omitempty"`
	Output     *float64 `yaml:"output,omitempty"`
	CacheRead  *float64 `yaml:"cache_read,omitempty"`
	CacheWrite *float64 `yaml:"cache_write,omitempty"`
}

type ModelOverride struct {
	DisplayName     string                `yaml:"display_name,omitempty"`
	ContextLength   int                   `yaml:"context_length,omitempty"`
	MaxOutputTokens int                   `yaml:"max_output_tokens,omitempty"`
	Reasoning       *bool                 `yaml:"reasoning,omitempty"`
	ReasoningLevels []string              `yaml:"reasoning_levels,omitempty"`
	InputModalities []string              `yaml:"input_modalities,omitempty"`
	Pricing         *ModelPricingOverride `yaml:"pricing,omitempty"`
}

type ProviderConfig struct {
	Preset                     string                   `yaml:"preset,omitempty"`
	Enabled                    *bool                    `yaml:"enabled,omitempty"`
	APIKey                     string                   `yaml:"api_key"`
	AllowUnauthenticatedRemote bool                     `yaml:"allow_unauthenticated_remote,omitempty"`
	AuthHeader                 string                   `yaml:"auth_header,omitempty"`
	Endpoints                  EndpointsConfig          `yaml:"endpoints,omitempty"`
	Headers                    map[string]string        `yaml:"headers,omitempty"`
	Models                     map[string]ModelOverride `yaml:"models,omitempty"`
}

func (p ProviderConfig) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

func DefaultConfig() *Config {
	return &Config{
		Version:   CurrentVersion,
		Server:    ServerConfig{Listen: DefaultListenAddr},
		Providers: map[string]ProviderConfig{},
	}
}

// EffectiveListen returns the configured listen address or DefaultListenAddr.
func (c *Config) EffectiveListen() string {
	if c != nil && strings.TrimSpace(c.Server.Listen) != "" {
		return strings.TrimSpace(c.Server.Listen)
	}
	return DefaultListenAddr
}

// LoadFile reads and strictly validates config.yaml without expanding env vars.
func LoadFile(path string) (*Config, error) {
	if err := paths.RefuseSymlink(path); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, foundation.NewError(foundation.ExitNotFound, foundation.CategoryConfig, fmt.Sprintf("config file not found: %s", path)).WithCause(err)
		}
		return nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("read config file: %v", err)).WithCause(err)
	}
	return decodeYAML(raw)
}

func decodeYAML(raw []byte) (*Config, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return DefaultConfig(), nil
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("invalid config.yaml: %v", err)).WithCause(err)
	}
	if cfg.Providers == nil {
		cfg.Providers = map[string]ProviderConfig{}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// SaveFile validates and atomically writes cfg to path under an exclusive lock.
func SaveFile(path string, cfg *Config) error {
	if cfg == nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "config must not be nil")
	}
	if cfg.Version == 0 {
		cfg.Version = CurrentVersion
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return foundation.NewError(foundation.ExitInternal, foundation.CategoryConfig, fmt.Sprintf("marshal config.yaml: %v", err)).WithCause(err)
	}
	lock, err := paths.AcquireFileLock(path+".lock", false)
	if err != nil {
		return foundation.NewError(foundation.ExitDaemon, foundation.CategoryConfig, fmt.Sprintf("lock config file: %v", err)).WithCause(err)
	}
	defer func() { _ = lock.Unlock() }()
	if err := paths.AtomicWriteFile(path, out, 0o600); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("write config.yaml: %v", err)).WithCause(err)
	}
	return nil
}

// ResolveProviderKey resolves a provider's runtime secret strictly via its
// explicit KeyRef without ever falling back across providers or env vars.
func ResolveProviderKey(
	p ProviderConfig,
	getenv func(string) string,
	vaultGet func(string) (string, error),
) (string, error) {
	if !p.IsEnabled() {
		return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "provider is disabled")
	}
	ref, err := ParseKeyRef(p.APIKey)
	if err != nil {
		return "", err
	}
	switch ref.Kind {
	case KeyRefNone:
		return "", nil
	case KeyRefEnv:
		if getenv == nil {
			getenv = os.Getenv
		}
		val := strings.TrimSpace(getenv(ref.Name))
		if val == "" {
			return "", foundation.NewError(foundation.ExitSecurity, foundation.CategoryConfig, fmt.Sprintf("environment variable %s is empty", ref.Name))
		}
		return val, nil
	case KeyRefVault:
		if vaultGet == nil {
			return "", foundation.NewError(foundation.ExitSecurity, foundation.CategoryVault, "vault resolver is unavailable")
		}
		return vaultGet(ref.Name)
	default:
		return "", foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, "unsupported api_key reference")
	}
}

// Snapshot stores an immutable Config pointer for lock-free reads.
type Snapshot struct {
	ptr atomic.Pointer[Config]
}

func NewSnapshot(cfg *Config) *Snapshot {
	s := &Snapshot{}
	s.ptr.Store(cfg)
	return s
}

func (s *Snapshot) Load() *Config     { return s.ptr.Load() }
func (s *Snapshot) Store(cfg *Config) { s.ptr.Store(cfg) }
