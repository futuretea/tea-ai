package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
	"github.com/futuretea/tea-ai/internal/vault"
)

type doctorWarning struct {
	Code    string `json:"code"`
	Scope   string `json:"scope"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

type doctorReport struct {
	HomeDir       string          `json:"home_dir"`
	ConfigPath    string          `json:"config_path"`
	ConfigExists  bool            `json:"config_exists"`
	ProviderCount int             `json:"provider_count"`
	VaultOK       bool            `json:"vault_ok"`
	DaemonRunning bool            `json:"daemon_running"`
	DaemonAddr    string          `json:"daemon_addr,omitempty"`
	DaemonPID     int             `json:"daemon_pid,omitempty"`
	Warnings      []doctorWarning `json:"warnings,omitempty"`
}

func runDoctor(ctx context.Context, _ []string, jsonMode bool, ioCfg IO) error {
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if err := paths.RefuseSymlink(home); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	report := doctorReport{HomeDir: home, ConfigPath: cfgPath, VaultOK: true}
	if err := populateConfigAndVaultHealth(ctx, home, cfgPath, ioCfg, &report); err != nil {
		return err
	}
	if err := populateDaemonHealth(ctx, home, &report); err != nil {
		return err
	}
	return renderDoctorReport(ioCfg, jsonMode, report)
}

func populateConfigAndVaultHealth(ctx context.Context, home, cfgPath string, ioCfg IO, report *doctorReport) error {
	mode, err := vault.ResolveMode(ioCfg.Getenv)
	if err != nil {
		return err
	}
	if err := vault.CheckBackendConflict(home, mode); err != nil {
		return err
	}
	cfg, exists, err := inspectConfig(cfgPath)
	if err != nil {
		return err
	}
	report.ConfigExists = exists
	if cfg == nil {
		return nil
	}
	report.ProviderCount = len(cfg.Providers)
	report.Warnings = collectDoctorWarnings(cfg)
	if configUsesVault(cfg) {
		v, vErr := openVaultReadOnlyForCLI(ctx, home, "", ioCfg)
		if vErr != nil {
			return vErr
		}
		for _, secretID := range collectEnabledVaultIDs(cfg) {
			sec, getErr := v.Get(ctx, secretID)
			if getErr != nil {
				return getErr
			}
			ioCfg.Redactor.Add(sec)
		}
	}
	return nil
}

func collectDoctorWarnings(cfg *config.Config) []doctorWarning {
	var out []doctorWarning
	out = append(out, checkServerDoctorWarnings(cfg)...)
	out = append(out, checkProviderDoctorWarnings(cfg)...)
	out = append(out, checkGroupDoctorWarnings(cfg)...)
	return out
}

func checkServerDoctorWarnings(cfg *config.Config) []doctorWarning {
	var out []doctorWarning
	if cfg.Server.AllowRemote && daemon.IsLoopbackListenAddr(cfg.EffectiveListen()) && len(cfg.Server.TrustedProxies) == 0 {
		out = append(out, doctorWarning{
			Code:    "reverse_proxy_missing_trusted_proxies",
			Scope:   "server",
			Message: "server.allow_remote is enabled on a loopback listen address without server.trusted_proxies",
			Hint:    `Add server.trusted_proxies (e.g. ["127.0.0.1/32", "::1/128"]) so IP bans isolate external clients behind Nginx/Caddy.`,
		})
	}
	if cfg.Server.AllowRemote && !cfg.Server.SafeMode && strings.TrimSpace(cfg.Server.ManagementSecret) == "" {
		out = append(out, doctorWarning{
			Code:    "remote_safe_mode_auto",
			Scope:   "server",
			Message: "server.allow_remote is enabled without server.management_secret; remote /_internal/* mutations are locked in safe_mode",
			Hint:    "Set server.management_secret via vault:<id> or ${ENV_VAR} if remote config/reload management is needed.",
		})
	}
	return out
}

func checkProviderDoctorWarnings(cfg *config.Config) []doctorWarning {
	ids := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var out []doctorWarning
	for _, id := range ids {
		p := cfg.Providers[id]
		if !p.IsEnabled() || p.PassthroughOnly || strings.TrimSpace(p.Preset) != "" {
			continue
		}
		if hasLoopbackEndpoint(p.Endpoints) && len(catalog.NativeEndpointsFor(p.Endpoints)) >= 2 {
			out = append(out, doctorWarning{
				Code:    "aggregator_missing_passthrough_only",
				Scope:   "providers." + id,
				Message: fmt.Sprintf("custom loopback multi-protocol provider %q does not set passthrough_only: true", id),
				Hint:    "Enable passthrough_only: true if this points to a local subscription/aggregator proxy (e.g. CPA/magpie) to block cross-protocol mutation, 20s bootstrap aborts, and retry amplification.",
			})
		}
	}
	return out
}

func checkGroupDoctorWarnings(cfg *config.Config) []doctorWarning {
	ids := make([]string, 0, len(cfg.Groups))
	for id := range cfg.Groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	var out []doctorWarning
	for _, id := range ids {
		g := cfg.Groups[id]
		if !groupHasPassthroughMember(g, cfg.Providers) {
			continue
		}
		strat := strings.ToLower(strings.TrimSpace(g.Strategy))
		aff := strings.ToLower(strings.TrimSpace(g.Affinity.Mode))
		if strat == "rotate" || strat == "weight" || aff == "off" {
			out = append(out, doctorWarning{
				Code:    "passthrough_group_session_churn",
				Scope:   "groups." + id,
				Message: fmt.Sprintf("group %q includes a passthrough_only provider with strategy=%q affinity.mode=%q", id, g.Strategy, g.Affinity.Mode),
				Hint:    "Use strategy: order and affinity.mode: auto (or session) to preserve upstream session stickiness and prompt cache.",
			})
		}
		if g.BootstrapTimeoutSeconds > 0 && g.BootstrapTimeoutSeconds < 60 {
			out = append(out, doctorWarning{
				Code:    "passthrough_group_short_bootstrap",
				Scope:   "groups." + id,
				Message: fmt.Sprintf("group %q sets bootstrap_timeout_seconds=%d on a passthrough_only upstream", id, g.BootstrapTimeoutSeconds),
				Hint:    "Use bootstrap_timeout_seconds: -1 (disabled) or >= 60 to avoid aborting slow reasoning turns mid-flight.",
			})
		}
	}
	return out
}

func hasLoopbackEndpoint(ep config.EndpointsConfig) bool {
	for _, raw := range []string{ep.Chat, ep.Responses, ep.Anthropic, ep.Gemini} {
		if strings.TrimSpace(raw) != "" && config.IsLoopbackEndpoint(raw) {
			return true
		}
	}
	return false
}

func groupHasPassthroughMember(g config.RouteGroupConfig, providers map[string]config.ProviderConfig) bool {
	for _, member := range g.Members {
		base, _, _ := strings.Cut(strings.TrimSpace(member), "#")
		provID, _, ok := strings.Cut(base, "/")
		if !ok {
			continue
		}
		if p, exists := providers[provID]; exists && p.IsEnabled() && p.PassthroughOnly {
			return true
		}
	}
	return false
}

func populateDaemonHealth(ctx context.Context, home string, report *doctorReport) error {
	health, _, probeErr := daemon.Probe(ctx, home)
	if probeErr == nil && health != nil {
		report.DaemonRunning = true
		report.DaemonAddr = health.Addr
		report.DaemonPID = health.PID
		return nil
	}
	if probeErr != nil && !errors.Is(probeErr, daemon.ErrNotRunning) {
		return probeErr
	}
	return nil
}

func renderDoctorReport(ioCfg IO, jsonMode bool, report doctorReport) error {
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, report)
	}
	_, err := fmt.Fprintf(
		ioCfg.Stdout,
		"home: %s\nconfig: %s (exists=%v, providers=%d)\nvault: ok\ndaemon: running=%v %s\n",
		report.HomeDir, report.ConfigPath, report.ConfigExists, report.ProviderCount, report.DaemonRunning, report.DaemonAddr,
	)
	if err != nil {
		return err
	}
	for _, w := range report.Warnings {
		if _, err := fmt.Fprintf(ioCfg.Stdout, "warning [%s] (%s): %s\n", w.Code, w.Scope, w.Message); err != nil {
			return err
		}
		if w.Hint != "" {
			if _, err := fmt.Fprintf(ioCfg.Stdout, "  hint: %s\n", w.Hint); err != nil {
				return err
			}
		}
	}
	return nil
}

func inspectConfig(cfgPath string) (*config.Config, bool, error) {
	if _, err := os.Lstat(cfgPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, err.Error()).WithCause(err)
	}
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		return nil, true, err
	}
	if err := catalog.ValidateEffectiveProviders(cfg); err != nil {
		return nil, true, err
	}
	return cfg, true, nil
}
