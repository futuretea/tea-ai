package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

func runInit(args []string, jsonMode bool, ioCfg IO) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	listen := fs.String("listen", config.DefaultListenAddr, "loopback listen address")
	force := fs.Bool("force", false, "overwrite existing config.yaml")
	if err := fs.Parse(args); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	if !daemon.IsLoopbackListenAddr(*listen) {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("listen address %q must be loopback unless server.allow_remote is enabled", *listen))
	}

	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if err := paths.EnsurePrivateDir(home); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategoryConfig, err.Error()).WithCause(err)
	}
	if !*force {
		if _, err := os.Lstat(cfgPath); err == nil {
			return emitInitResult(ioCfg.Stdout, jsonMode, home, cfgPath, false)
		} else if !errors.Is(err, os.ErrNotExist) {
			return foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, err.Error()).WithCause(err)
		}
	}
	cfg := config.DefaultConfig()
	cfg.Server.Listen = *listen
	if err := config.SaveFile(cfgPath, cfg); err != nil {
		return err
	}
	return emitInitResult(ioCfg.Stdout, jsonMode, home, cfgPath, true)
}

func emitInitResult(w io.Writer, jsonMode bool, home, cfgPath string, created bool) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]any{
			"home":        home,
			"config_path": cfgPath,
			"created":     created,
		})
	}
	if created {
		_, err := fmt.Fprintf(w, "Initialized tea-ai config at %s\n", cfgPath)
		return err
	}
	_, err := fmt.Fprintf(w, "tea-ai config already exists at %s\n", cfgPath)
	return err
}
