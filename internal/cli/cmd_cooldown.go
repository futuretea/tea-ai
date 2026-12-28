package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
)

func runCooldown(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 || args[0] != "reset" {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai cooldown reset [--provider P] [--key K] [--model M]")
	}
	fs := flag.NewFlagSet("cooldown reset", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "", "filter by provider ID")
	keyID := fs.String("key", "", "filter by key slot ID")
	model := fs.String("model", "", "filter by upstream model ID")
	if err := fs.Parse(args[1:]); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cleared, err := daemon.ResetCooldown(ctx, home, strings.TrimSpace(*provider), strings.TrimSpace(*keyID), strings.TrimSpace(*model))
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"cleared": cleared})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Cleared %d active cooldown entries\n", cleared)
	return err
}
