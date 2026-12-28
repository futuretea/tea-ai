package cli

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

type doctorReport struct {
	HomeDir       string `json:"home_dir"`
	ConfigPath    string `json:"config_path"`
	ConfigExists  bool   `json:"config_exists"`
	ProviderCount int    `json:"provider_count"`
	VaultOK       bool   `json:"vault_ok"`
	DaemonRunning bool   `json:"daemon_running"`
	DaemonAddr    string `json:"daemon_addr,omitempty"`
	DaemonPID     int    `json:"daemon_pid,omitempty"`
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
	cfg, exists, err := inspectConfig(cfgPath)
	if err != nil {
		return err
	}
	report.ConfigExists = exists
	if cfg == nil {
		return nil
	}
	report.ProviderCount = len(cfg.Providers)
	if configUsesVault(cfg) {
		if _, vErr := openVaultForCLI(ctx, home, "", ioCfg); vErr != nil {
			return vErr
		}
	}
	return nil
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
	return err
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
