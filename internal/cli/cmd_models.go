package cli

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/daemon"
	"github.com/futuretea/tea-ai/internal/foundation"
)

func runModels(ctx context.Context, args []string, jsonMode bool, ioCfg IO) error {
	const usage = "tea-ai models [refresh] [--json]"
	const examples = "  tea-ai models\n  tea-ai models refresh"
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, usage, nil, examples)
	}
	forceRefresh := false
	if len(args) == 1 && args[0] == "refresh" {
		forceRefresh = true
	} else if len(args) > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(args, " "))).
			WithHint("Run `tea-ai models --help` for usage.")
	}
	home, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if client, err := daemon.NewClientFromHome(home, ioCfg.Redactor); err == nil {
		if models, err := client.FetchModels(ctx, forceRefresh); err == nil {
			cfg, _ := loadOrDefaultConfig(cfgPath)
			return renderModels(ioCfg.Stdout, jsonMode, models, cfg)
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
	return renderModels(ioCfg.Stdout, jsonMode, models, cfg)
}

func renderModels(w io.Writer, jsonMode bool, models []catalog.ModelEntry, cfg *config.Config) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]any{"object": "list", "data": models})
	}
	if len(models) == 0 {
		if _, err := fmt.Fprintln(w, "No models available."); err != nil {
			return err
		}
	} else {
		for _, m := range models {
			if _, err := fmt.Fprintf(w, "%-36s ctx=%-7d native=%s\n", m.ID, m.ContextLength, strings.Join(m.NativeEndpoints, ",")); err != nil {
				return err
			}
		}
	}
	if missing := emptyEnabledProviders(cfg, models); len(missing) > 0 {
		_, err := fmt.Fprintf(w, "Note: enabled provider(s) returned 0 models: %s (run 'tea-ai provider test <id>' or 'tea-ai models refresh' to check connectivity)\n", strings.Join(missing, ", "))
		return err
	}
	return nil
}

func emptyEnabledProviders(cfg *config.Config, models []catalog.ModelEntry) []string {
	if cfg == nil || len(cfg.Providers) == 0 {
		return nil
	}
	present := make(map[string]struct{})
	for _, m := range models {
		if prov, _, ok := strings.Cut(m.ID, "/"); ok && prov != "group" {
			present[prov] = struct{}{}
		}
	}
	var missing []string
	for id, p := range cfg.Providers {
		if !p.IsEnabled() {
			continue
		}
		if _, ok := present[id]; !ok {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	return missing
}
