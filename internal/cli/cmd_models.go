package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
)

func runModels(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	forceRefresh := len(args) > 0 && args[0] == "refresh"
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if client, err := daemon.NewClientFromHome(home, ioCfg.Redactor); err == nil {
		if models, err := client.FetchModels(ctx, forceRefresh); err == nil {
			return renderModels(ioCfg.Stdout, jsonMode, models)
		}
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return err
	}
	resolver := newSecretResolver(home, "", ioCfg)
	if err := resolver.EnsureReady(ctx, cfg); err != nil {
		return err
	}
	svc := catalog.NewService(home, nil)
	defer svc.CloseIdleConnections()
	models := svc.ListModels(ctx, cfg, func(_ string, p config.ProviderConfig) (string, error) {
		return resolver.ResolveProviderKey(ctx, p)
	}, forceRefresh)
	return renderModels(ioCfg.Stdout, jsonMode, models)
}

func renderModels(w io.Writer, jsonMode bool, models []catalog.ModelEntry) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]any{"object": "list", "data": models})
	}
	if len(models) == 0 {
		_, err := fmt.Fprintln(w, "No models available.")
		return err
	}
	for _, m := range models {
		_, err := fmt.Fprintf(w, "%-36s ctx=%-7d native=%s\n", m.ID, m.ContextLength, strings.Join(m.NativeEndpoints, ","))
		if err != nil {
			return err
		}
	}
	return nil
}
