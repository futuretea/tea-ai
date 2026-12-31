package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"

	"go.yaml.in/yaml/v3"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	CurrentVersion            = 1
	DefaultListenAddr         = "127.0.0.1:3435"
	DefaultUsageRetentionDays = 90
	MinUsageRetentionDays     = 35
	MaxUsageRetentionDays     = 36500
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
	Version   int                         `yaml:"version"`
	Server    ServerConfig                `yaml:"server,omitempty"`
	Routing   RoutingConfig               `yaml:"routing,omitempty"`
	Providers map[string]ProviderConfig   `yaml:"providers,omitempty"`
	Groups    map[string]RouteGroupConfig `yaml:"groups,omitempty"`
}

type ServerConfig struct {
	Listen             string   `yaml:"listen,omitempty"`
	AllowRemote        bool     `yaml:"allow_remote,omitempty"`
	ManagementSecret   string   `yaml:"management_secret,omitempty"`
	SafeMode           bool     `yaml:"safe_mode,omitempty"`
	TrustedProxies     []string `yaml:"trusted_proxies,omitempty"`
	LogLevel           string   `yaml:"log_level,omitempty"`
	UsageRetentionDays *int     `yaml:"usage_retention_days,omitempty"`
}

type RoutingConfig struct {
	CooldownBaseSeconds          int               `yaml:"cooldown_base_seconds,omitempty"`
	TransientCooldownSeconds     int               `yaml:"transient_cooldown_seconds,omitempty"`
	ResponseHeaderTimeoutSeconds int               `yaml:"response_header_timeout_seconds,omitempty"`
	QueueTimeoutSeconds          int               `yaml:"queue_timeout_seconds,omitempty"`
	RequestScopedErrors          []ErrorActionRule `yaml:"request_scoped_errors,omitempty"`
}

type ErrorActionRule struct {
	Status       int    `yaml:"status,omitempty"`
	BodyContains string `yaml:"body_contains,omitempty"`
	BodyRegex    string `yaml:"body_regex,omitempty"`
	Action       string `yaml:"action"`
}

type AffinityConfig struct {
	Mode       string `yaml:"mode,omitempty" json:"mode,omitempty"`             // auto (default) | session | turn | off
	RebindOn   string `yaml:"rebind_on,omitempty" json:"rebind_on,omitempty"`   // quota (default) | any | never
	TTLSeconds int    `yaml:"ttl_seconds,omitempty" json:"ttl_seconds,omitempty"`
}

type RouteGroupConfig struct {
	Name                    string         `yaml:"name,omitempty" json:"name,omitempty"`
	Strategy                string         `yaml:"strategy,omitempty" json:"strategy,omitempty"` // order | rotate | weight | usage | cheapest | fastest | drain
	Members                 []string       `yaml:"members" json:"members"`
	Affinity                AffinityConfig `yaml:"affinity,omitempty" json:"affinity,omitempty"`
	BootstrapTimeoutSeconds int            `yaml:"bootstrap_timeout_seconds,omitempty" json:"bootstrap_timeout_seconds,omitempty"`
}

type EndpointsConfig struct {
	Chat      string `yaml:"chat,omitempty" json:"chat,omitempty"`
	Responses string `yaml:"responses,omitempty" json:"responses,omitempty"`
	Anthropic string `yaml:"anthropic,omitempty" json:"anthropic,omitempty"`
	Gemini    string `yaml:"gemini,omitempty" json:"gemini,omitempty"`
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

// KeyAccountConfig defines an individual pooled key slot under a provider,
// supporting tri-state inheritance (nil inherits provider-level settings).
type KeyAccountConfig struct {
	ID             string  `yaml:"id"`
	APIKey         string  `yaml:"api_key"`
	Enabled        *bool   `yaml:"enabled,omitempty"`
	Weight         int     `yaml:"weight,omitempty"`
	Priority       *int    `yaml:"priority,omitempty"`
	ProxyURL       *string `yaml:"proxy_url,omitempty"`
	DisableCooling *bool   `yaml:"disable_cooling,omitempty"`
	MaxConcurrency *int    `yaml:"max_concurrency,omitempty"`
	MaxRPM         *int    `yaml:"max_rpm,omitempty"`
	MinIntervalMs  *int    `yaml:"min_interval_ms,omitempty"`
	Max5hRequests  *int    `yaml:"max_5h_requests,omitempty"`
	MaxRPD         *int    `yaml:"max_rpd,omitempty"`
	MaxDayTokens   *int64  `yaml:"max_day_tokens,omitempty"`
	TLSFingerprint *string `yaml:"tls_fingerprint,omitempty"`
}

func (k KeyAccountConfig) IsEnabled() bool { return k.Enabled == nil || *k.Enabled }

// EffectiveKey represents a resolved key slot after applying provider-level defaults.
type EffectiveKey struct {
	ID             string `json:"id"`
	APIKey         string `json:"api_key"`
	Weight         int    `json:"weight"`
	Priority       int    `json:"priority"`
	ProxyURL       string `json:"proxy_url,omitempty"`
	DisableCooling bool   `json:"disable_cooling,omitempty"`
	MaxConcurrency int    `json:"max_concurrency,omitempty"`
	MaxRPM         int    `json:"max_rpm,omitempty"`
	MinIntervalMs  int    `json:"min_interval_ms,omitempty"`
	Max5hRequests  int    `json:"max_5h_requests,omitempty"`
	MaxRPD         int    `json:"max_rpd,omitempty"`
	MaxDayTokens   int64  `json:"max_day_tokens,omitempty"`
	TLSFingerprint string `json:"tls_fingerprint,omitempty"`
}

// PayloadRulesConfig defines lightweight final outbound JSON body mutations.
type PayloadRulesConfig struct {
	Default  map[string]any `yaml:"default,omitempty" json:"default,omitempty"`
	Override map[string]any `yaml:"override,omitempty" json:"override,omitempty"`
	Filter   []string       `yaml:"filter,omitempty" json:"filter,omitempty"`
}

func (p PayloadRulesConfig) IsEmpty() bool {
	return len(p.Default) == 0 && len(p.Override) == 0 && len(p.Filter) == 0
}

type ProviderConfig struct {
	Preset                     string                   `yaml:"preset,omitempty"`
	Enabled                    *bool                    `yaml:"enabled,omitempty"`
	APIKey                     string                   `yaml:"api_key,omitempty"`
	Keys                       []KeyAccountConfig       `yaml:"keys,omitempty"`
	Priority                   int                      `yaml:"priority,omitempty"`
	ProxyURL                   string                   `yaml:"proxy_url,omitempty"`
	DisableCooling             bool                     `yaml:"disable_cooling,omitempty"`
	PassthroughOnly            bool                     `yaml:"passthrough_only,omitempty"`
	AllowUnauthenticatedRemote bool                     `yaml:"allow_unauthenticated_remote,omitempty"`
	MaxConcurrency             int                      `yaml:"max_concurrency,omitempty"`
	MaxRPM                     int                      `yaml:"max_rpm,omitempty"`
	AccountsAtOnce             int                      `yaml:"accounts_at_once,omitempty"`
	MinIntervalMs              int                      `yaml:"min_interval_ms,omitempty"`
	Max5hRequests              int                      `yaml:"max_5h_requests,omitempty"`
	MaxRPD                     int                      `yaml:"max_rpd,omitempty"`
	MaxDayTokens               int64                    `yaml:"max_day_tokens,omitempty"`
	TLSFingerprint             string                   `yaml:"tls_fingerprint,omitempty"`
	AuthHeader                 string                   `yaml:"auth_header,omitempty"`
	Endpoints                  EndpointsConfig          `yaml:"endpoints,omitempty"`
	Headers                    map[string]string        `yaml:"headers,omitempty"`
	Payload                    PayloadRulesConfig       `yaml:"payload,omitempty"`
	Models                     map[string]ModelOverride `yaml:"models,omitempty"`
}

func (p ProviderConfig) IsEnabled() bool { return p.Enabled == nil || *p.Enabled }

func DefaultConfig() *Config {
	return &Config{
		Version:   CurrentVersion,
		Server:    ServerConfig{Listen: DefaultListenAddr},
		Providers: map[string]ProviderConfig{},
		Groups:    map[string]RouteGroupConfig{},
	}
}

// EffectiveListen returns the configured listen address or DefaultListenAddr.
func (c *Config) EffectiveListen() string {
	if c != nil && strings.TrimSpace(c.Server.Listen) != "" {
		return strings.TrimSpace(c.Server.Listen)
	}
	return DefaultListenAddr
}

// EffectiveLogLevel returns the resolved slog.Level (defaults to info).
func (c *Config) EffectiveLogLevel() slog.Level {
	if c == nil {
		return slog.LevelInfo
	}
	lvl, err := foundation.ParseLogLevel(c.Server.LogLevel)
	if err != nil {
		return slog.LevelInfo
	}
	return lvl
}

// EffectiveUsageRetentionDays returns the effective usage retention days
// (nil -> 90 default, 0 -> disabled, >= 35 -> configured value).
func (c *Config) EffectiveUsageRetentionDays() int {
	if c == nil || c.Server.UsageRetentionDays == nil {
		return DefaultUsageRetentionDays
	}
	return *c.Server.UsageRetentionDays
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
	return DecodeBytes(raw)
}

// DecodeBytes strictly decodes and validates YAML config bytes without env expansion.
func DecodeBytes(raw []byte) (*Config, error) {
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
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "config.yaml must contain a single YAML document")
	}
	if cfg.Providers == nil {
		cfg.Providers = map[string]ProviderConfig{}
	}
	if cfg.Groups == nil {
		cfg.Groups = map[string]RouteGroupConfig{}
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// SaveFile validates and atomically writes cfg to path under an exclusive lock,
// preserving existing YAML comments when updating an existing file.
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
	lock, err := prepareAndLockConfig(path)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Unlock() }()

	out, err := marshalPreservingComments(path, cfg)
	if err != nil {
		return foundation.NewError(foundation.ExitInternal, foundation.CategoryConfig, fmt.Sprintf("marshal config.yaml: %v", err)).WithCause(err)
	}
	if err := paths.AtomicWriteFile(path, out, 0o600); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, fmt.Sprintf("write config.yaml: %v", err)).WithCause(err)
	}
	return nil
}

// ResolveKeyRef resolves a single KeyRef string strictly without cross-provider fallbacks.
func ResolveKeyRef(
	rawRef string,
	getenv func(string) string,
	vaultGet func(string) (string, error),
) (string, error) {
	ref, err := ParseKeyRef(rawRef)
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

// ResolveProviderKey resolves a provider's first enabled runtime secret strictly via its
// explicit KeyRef without ever falling back across providers or env vars.
func ResolveProviderKey(
	p ProviderConfig,
	getenv func(string) string,
	vaultGet func(string) (string, error),
) (string, error) {
	if !p.IsEnabled() {
		return "", foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "provider is disabled")
	}
	keys := p.EffectiveKeys()
	if len(keys) == 0 {
		return ResolveKeyRef(p.APIKey, getenv, vaultGet)
	}
	return ResolveKeyRef(keys[0].APIKey, getenv, vaultGet)
}

// LookupModelOverride returns a provider's model override matching modelID
// (preferring exact match, then lexicographically smallest case-insensitive match).
func LookupModelOverride(models map[string]ModelOverride, modelID string) (ModelOverride, bool) {
	if len(models) == 0 {
		return ModelOverride{}, false
	}
	if ov, ok := models[modelID]; ok {
		return ov, true
	}
	var bestKey string
	var bestVal ModelOverride
	for k, ov := range models {
		if strings.EqualFold(k, modelID) && (bestKey == "" || k < bestKey) {
			bestKey = k
			bestVal = ov
		}
	}
	return bestVal, bestKey != ""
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
