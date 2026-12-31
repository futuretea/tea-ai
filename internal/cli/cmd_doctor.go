package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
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
	ServerMode    string          `json:"server_mode,omitempty"`
	SafeMode      bool            `json:"safe_mode"`
	VaultOK       bool            `json:"vault_ok"`
	VaultMode     string          `json:"vault_mode,omitempty"`
	VaultPath     string          `json:"vault_path,omitempty"`
	VaultExists   bool            `json:"vault_exists"`
	DaemonRunning bool            `json:"daemon_running"`
	DaemonAddr    string          `json:"daemon_addr,omitempty"`
	DaemonPID     int             `json:"daemon_pid,omitempty"`
	Warnings      []doctorWarning `json:"warnings,omitempty"`
}

func runDoctor(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai doctor [--json]", nil, "  tea-ai doctor\n  tea-ai doctor --json")
	}
	if len(args) > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(args, " ")))
	}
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
	mode, vaultPath, vaultExists, err := inspectVaultFile(home, ioCfg)
	if err != nil {
		return err
	}
	report.VaultMode = string(mode)
	report.VaultPath = vaultPath
	report.VaultExists = vaultExists
	cfg, exists, err := inspectConfig(cfgPath)
	if err != nil {
		return err
	}
	report.ConfigExists = exists
	if cfg == nil {
		return nil
	}
	report.ProviderCount = len(cfg.Providers)
	report.ServerMode = "local"
	if cfg.Server.AllowRemote {
		report.ServerMode = "remote"
	}
	report.SafeMode = cfg.Server.SafeMode || (cfg.Server.AllowRemote && strings.TrimSpace(cfg.Server.ManagementSecret) == "")
	report.Warnings = collectDoctorWarnings(cfg, ioCfg.Getenv)
	resolver := newSecretResolver(home, "", ioCfg)
	return resolver.EnsureReady(ctx, cfg)
}

func collectDoctorWarnings(cfg *config.Config, getenv func(string) string) []doctorWarning {
	var out []doctorWarning
	out = append(out, checkServerDoctorWarnings(cfg)...)
	out = append(out, checkProviderDoctorWarnings(cfg)...)
	out = append(out, checkGroupDoctorWarnings(cfg)...)
	out = append(out, checkUnsetEnvDoctorWarnings(cfg, getenv)...)
	return out
}

func checkUnsetEnvDoctorWarnings(cfg *config.Config, getenv func(string) string) []doctorWarning {
	if cfg == nil || getenv == nil {
		return nil
	}
	var out []doctorWarning
	if ref, err := config.ParseKeyRef(cfg.Server.ManagementSecret); err == nil && ref.Kind == config.KeyRefEnv && strings.TrimSpace(getenv(ref.Name)) == "" {
		out = append(out, unsetEnvWarning("server", "server.management_secret", ref.Name))
	}
	ids := make([]string, 0, len(cfg.Providers))
	for id := range cfg.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		out = append(out, checkProviderUnsetEnvWarnings(id, cfg.Providers[id], getenv)...)
	}
	return out
}

func checkProviderUnsetEnvWarnings(id string, p config.ProviderConfig, getenv func(string) string) []doctorWarning {
	if !p.IsEnabled() {
		return nil
	}
	var out []doctorWarning
	seen := make(map[string]struct{})
	for _, k := range p.EffectiveKeys() {
		ref, err := config.ParseKeyRef(k.APIKey)
		if err != nil || ref.Kind != config.KeyRefEnv {
			continue
		}
		if _, dup := seen[ref.Name]; dup {
			continue
		}
		seen[ref.Name] = struct{}{}
		if strings.TrimSpace(getenv(ref.Name)) == "" {
			out = append(out, unsetEnvWarning("providers."+id, fmt.Sprintf("provider %q", id), ref.Name))
		}
	}
	return out
}

func unsetEnvWarning(scope, owner, envName string) doctorWarning {
	return doctorWarning{
		Code:    "env_var_unset",
		Scope:   scope,
		Message: fmt.Sprintf("environment variable %s referenced by %s is not set in current environment", envName, owner),
		Hint:    "Export this variable before running 'tea-ai daemon start'/'restart' (ignore if injected via systemd EnvironmentFile).",
	}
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
		if !p.IsEnabled() {
			continue
		}
		if w, ok := checkAggregatorPassthroughWarning(id, p); ok {
			out = append(out, w)
		}
		if p.PassthroughOnly && !p.Payload.IsEmpty() {
			out = append(out, doctorWarning{
				Code:    "passthrough_with_payload_rules",
				Scope:   "providers." + id,
				Message: fmt.Sprintf("passthrough_only provider %q also configures payload mutation rules", id),
				Hint:    "Remove payload.default/override/filter on passthrough_only providers so JSON key order and native client fingerprints (CPA/magpie) stay byte-identical.",
			})
		}
		if w, ok := checkSharedEgressWarning(id, p); ok {
			out = append(out, w)
		}
	}
	return out
}

func checkAggregatorPassthroughWarning(id string, p config.ProviderConfig) (doctorWarning, bool) {
	if p.PassthroughOnly || !config.LooksLikeLocalAggregator(id, p) {
		return doctorWarning{}, false
	}
	return doctorWarning{
		Code:    "aggregator_missing_passthrough_only",
		Scope:   "providers." + id,
		Message: fmt.Sprintf("custom proxy/aggregator provider %q does not set passthrough_only: true", id),
		Hint:    "Enable passthrough_only: true if this points to a subscription/aggregator proxy (e.g. CPA/magpie) to block cross-protocol mutation, premature bootstrap header flushes, and retry amplification.",
	}, true
}

func checkSharedEgressWarning(id string, p config.ProviderConfig) (doctorWarning, bool) {
	if !p.PassthroughOnly && !config.IsCodingPlanPreset(p.Preset) {
		return doctorWarning{}, false
	}
	if p.AccountsAtOnce > 0 && p.AccountsAtOnce <= 2 {
		return doctorWarning{}, false
	}
	egressCounts := make(map[string]int)
	maxShared := 0
	for _, k := range p.EffectiveKeys() {
		egress := foundation.NormalizeProxyKey(k.ProxyURL)
		egressCounts[egress]++
		if egressCounts[egress] > maxShared {
			maxShared = egressCounts[egress]
		}
	}
	if maxShared < 3 {
		return doctorWarning{}, false
	}
	return doctorWarning{
		Code:    "coding_plan_multi_key_shared_egress",
		Scope:   "providers." + id,
		Message: fmt.Sprintf("provider %q has %d enabled keys sharing the same egress IP/proxy", id, maxShared),
		Hint:    "Assign distinct per-key proxy_url values or keep concurrent accounts per IP <= 2 to reduce multi-account IP risk-control bans.",
	}, true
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
		out = append(out, checkSingleGroupDoctorWarnings(id, g, cfg.Providers)...)
	}
	return out
}

func checkSingleGroupDoctorWarnings(id string, g config.RouteGroupConfig, providers map[string]config.ProviderConfig) []doctorWarning {
	strat := strings.ToLower(strings.TrimSpace(g.Strategy))
	aff := strings.ToLower(strings.TrimSpace(g.Affinity.Mode))
	if groupHasPassthroughMember(g, providers) {
		return checkPassthroughGroupWarnings(id, g, strat, aff)
	}
	if groupHasCodingPlanMember(g, providers) && isRotatingStrategy(strat) && aff == "off" {
		return []doctorWarning{{
			Code:    "coding_plan_group_session_churn",
			Scope:   "groups." + id,
			Message: fmt.Sprintf("group %q rotates a Coding Plan provider with affinity.mode=off", id),
			Hint:    "Enable affinity.mode: auto (or session) so multi-turn conversations stay pinned to one key and preserve prompt cache.",
		}}
	}
	return nil
}

func checkPassthroughGroupWarnings(id string, g config.RouteGroupConfig, strat, aff string) []doctorWarning {
	var out []doctorWarning
	if isRotatingStrategy(strat) || aff == "off" {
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
			Hint:    "Use bootstrap_timeout_seconds: -1 (hold until first substantive token) or >= 60 so pre-token errors can still fail over cleanly.",
		})
	}
	return out
}

func isRotatingStrategy(strat string) bool {
	return strat == "rotate" || strat == "weight"
}

func groupHasCodingPlanMember(g config.RouteGroupConfig, providers map[string]config.ProviderConfig) bool {
	for _, member := range g.Members {
		gm, err := config.ParseGroupMember(member)
		if err != nil {
			continue
		}
		if p, exists := providers[gm.ProviderID]; exists && p.IsEnabled() && config.IsCodingPlanPreset(p.Preset) {
			return true
		}
	}
	return false
}

func groupHasPassthroughMember(g config.RouteGroupConfig, providers map[string]config.ProviderConfig) bool {
	for _, member := range g.Members {
		gm, err := config.ParseGroupMember(member)
		if err != nil {
			continue
		}
		if p, exists := providers[gm.ProviderID]; exists && p.IsEnabled() && p.PassthroughOnly {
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
	serverLine := ""
	if report.ServerMode != "" {
		serverLine = fmt.Sprintf("server: mode=%s safe_mode=%v\n", report.ServerMode, report.SafeMode)
	}
	_, err := fmt.Fprintf(
		ioCfg.Stdout,
		"home: %s\nconfig: %s (exists=%v, providers=%d)\n%svault: ok (mode=%s, path=%s, exists=%v)\ndaemon: running=%v %s\n",
		report.HomeDir, report.ConfigPath, report.ConfigExists, report.ProviderCount, serverLine,
		report.VaultMode, report.VaultPath, report.VaultExists, report.DaemonRunning, report.DaemonAddr,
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
	return cfg, true, nil
}
