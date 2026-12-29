package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
)

func runGroup(_ context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai group <add|list|show|remove> ...")
	}
	switch args[0] {
	case "add":
		return runGroupAdd(args[1:], jsonMode, ioCfg)
	case "list":
		return runGroupList(jsonMode, ioCfg)
	case "show":
		return runGroupShow(args[1:], jsonMode, ioCfg)
	case "remove", "rm":
		return runGroupRemove(args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown group subcommand %q", args[0]))
	}
}

type stringListFlag []string

func (s *stringListFlag) String() string { return strings.Join(*s, ",") }
func (s *stringListFlag) Set(v string) error {
	for _, part := range strings.Split(v, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			*s = append(*s, trimmed)
		}
	}
	return nil
}

func runGroupAdd(args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai group add <id> --member <provider/model[#key]> [--strategy <strat>]")
	}
	id := strings.ToLower(strings.TrimSpace(args[0]))
	var members stringListFlag
	fs := flag.NewFlagSet("group add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "display name for route group")
	strategy := fs.String("strategy", "order", "routing strategy (order|rotate|weight|usage|cheapest|fastest|drain)")
	affMode := fs.String("affinity-mode", "", "affinity mode (auto|session|turn|off)")
	rebindOn := fs.String("rebind-on", "", "affinity rebind policy (quota|any|never)")
	affTTL := fs.Int("affinity-ttl", 0, "affinity TTL in seconds")
	bootTimeout := fs.Int("bootstrap-timeout", 0, "bootstrap failover timeout in seconds")
	fs.Var(&members, "member", "group member <provider>/<model>[#<key_id>] (repeatable or comma-separated)")
	fs.Var(&members, "members", "alias for --member")
	if err := fs.Parse(args[1:]); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}

	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if err := requireConfigExists(cfgPath); err != nil {
		return err
	}
	grp := config.RouteGroupConfig{
		Name:                    strings.TrimSpace(*name),
		Strategy:                strings.TrimSpace(*strategy),
		Members:                 members,
		BootstrapTimeoutSeconds: *bootTimeout,
		Affinity: config.AffinityConfig{
			Mode:       strings.TrimSpace(*affMode),
			RebindOn:   strings.TrimSpace(*rebindOn),
			TTLSeconds: *affTTL,
		},
	}
	if _, err := config.UpdateFile(cfgPath, func(cfg *config.Config) error {
		cfg.Groups[id] = grp
		return nil
	}); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{
			"id":       id,
			"strategy": grp.Strategy,
			"members":  grp.Members,
		})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Saved group group/%s (strategy=%s, members=%d)\n", id, grp.Strategy, len(grp.Members))
	return err
}

func runGroupList(jsonMode bool, ioCfg IO) error {
	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return err
	}
	ids := make([]string, 0, len(cfg.Groups))
	for id := range cfg.Groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	type row struct {
		ID       string   `json:"id"`
		Name     string   `json:"name,omitempty"`
		Strategy string   `json:"strategy"`
		Members  []string `json:"members"`
	}
	rows := make([]row, 0, len(ids))
	for _, id := range ids {
		g := cfg.Groups[id]
		strat := g.Strategy
		if strat == "" {
			strat = "order"
		}
		rows = append(rows, row{ID: id, Name: g.Name, Strategy: strat, Members: g.Members})
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"groups": rows})
	}
	if len(rows) == 0 {
		_, err = fmt.Fprintln(ioCfg.Stdout, "No route groups configured.")
		return err
	}
	for _, r := range rows {
		_, err = fmt.Fprintf(ioCfg.Stdout, "group/%-16s strategy=%-10s members=%s\n", r.ID, r.Strategy, strings.Join(r.Members, ","))
		if err != nil {
			return err
		}
	}
	return nil
}

func runGroupShow(args []string, jsonMode bool, ioCfg IO) error {
	if len(args) != 1 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai group show <id>")
	}
	id := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(args[0])), "group/")
	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		return err
	}
	g, exists := cfg.Groups[id]
	if !exists {
		return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("group %q not found", id))
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"id": id, "group": g})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "group/%s\n  strategy: %s\n  members:  %s\n", id, g.Strategy, strings.Join(g.Members, ", "))
	return err
}

func runGroupRemove(args []string, jsonMode bool, ioCfg IO) error {
	if len(args) != 1 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai group remove <id>")
	}
	id := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(args[0])), "group/")
	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if err := requireConfigExists(cfgPath); err != nil {
		return err
	}
	if _, err := config.UpdateFile(cfgPath, func(cfg *config.Config) error {
		if _, exists := cfg.Groups[id]; !exists {
			return foundation.NewError(foundation.ExitNotFound, foundation.CategoryNotFound, fmt.Sprintf("group %q not found", id))
		}
		delete(cfg.Groups, id)
		return nil
	}); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"removed": id})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Removed group group/%s\n", id)
	return err
}
