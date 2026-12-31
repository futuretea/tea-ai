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

const groupHelpUsage = `tea-ai group <add|list|show|remove> [flags]

Subcommands:
  add <id>      Create or update a strategy route group (exposed as group/<id>)
  list          List configured route groups
  show <id>     Show details for a route group
  remove <id>   Remove a route group`

func runGroup(_ context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai group <add|list|show|remove> ...").
			WithHint("Run `tea-ai group --help` for subcommand details.")
	}
	if isHelpArg(args[0]) {
		return printSubcommandHelp(ioCfg.Stdout, groupHelpUsage, nil, "  tea-ai group add coding --strategy rotate --member deepseek/deepseek-chat#default --member deepseek/deepseek-chat#backup\n  tea-ai group list")
	}
	switch args[0] {
	case "add":
		return runGroupAdd(args[1:], jsonMode, ioCfg)
	case "list":
		return runGroupList(args[1:], jsonMode, ioCfg)
	case "show":
		return runGroupShow(args[1:], jsonMode, ioCfg)
	case "remove", "rm":
		return runGroupRemove(args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown group subcommand %q", args[0])).
			WithHint("Run `tea-ai group --help` to see available subcommands.")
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
	id, grp, shown, err := parseGroupAddArgs(args, ioCfg.Stdout)
	if err != nil || shown {
		return err
	}
	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	if err := requireConfigExists(cfgPath); err != nil {
		return err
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

func parseGroupAddArgs(args []string, out io.Writer) (string, config.RouteGroupConfig, bool, error) {
	const usage = "tea-ai group add <id> --member <provider/model[#key]> [--strategy <strat>] [flags]"
	const examples = "  tea-ai group add coding --strategy rotate --member deepseek/deepseek-chat#default --member deepseek/deepseek-chat#backup"
	var members stringListFlag
	fs := flag.NewFlagSet("group add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "display name for route group")
	strategy := fs.String("strategy", "order", "routing strategy (order|rotate|weight|usage|cheapest|fastest|drain; drain aliases order)")
	affMode := fs.String("affinity-mode", "", "affinity mode (auto|session|turn|off)")
	rebindOn := fs.String("rebind-on", "", "affinity rebind policy (quota|any|never)")
	affTTL := fs.Int("affinity-ttl", 0, "affinity TTL in seconds")
	bootTimeout := fs.Int("bootstrap-timeout", 0, "bootstrap failover timeout in seconds (-1=hold until first token)")
	fs.Var(&members, "member", "group member <provider>/<model>[#<key_id>] (repeatable or comma-separated)")
	fs.Var(&members, "members", "alias for --member")
	if hasLeadingHelpFlag(args, 1) {
		return "", config.RouteGroupConfig{}, true, printSubcommandHelp(out, usage, fs, examples)
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", config.RouteGroupConfig{}, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: "+usage)
	}
	if shown, err := parseNoArgFlagSet(fs, args[1:], usage, examples, out); err != nil || shown {
		return "", config.RouteGroupConfig{}, shown, err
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
	return strings.ToLower(strings.TrimSpace(args[0])), grp, false, nil
}

func runGroupList(args []string, jsonMode bool, ioCfg IO) error {
	if shown, err := handleNoArgHelp(args, "tea-ai group list [--json]", "  tea-ai group list", ioCfg.Stdout); err != nil || shown {
		return err
	}
	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return err
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return err
	}
	return emitGroupList(ioCfg.Stdout, jsonMode, buildGroupListRows(cfg))
}

type groupListRow struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	Strategy string   `json:"strategy"`
	Members  []string `json:"members"`
}

func buildGroupListRows(cfg *config.Config) []groupListRow {
	ids := make([]string, 0, len(cfg.Groups))
	for id := range cfg.Groups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rows := make([]groupListRow, 0, len(ids))
	for _, id := range ids {
		g := cfg.Groups[id]
		strat := g.Strategy
		if strat == "" {
			strat = "order"
		}
		rows = append(rows, groupListRow{ID: id, Name: g.Name, Strategy: strat, Members: g.Members})
	}
	return rows
}

func emitGroupList(w io.Writer, jsonMode bool, rows []groupListRow) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]any{"groups": rows})
	}
	if len(rows) == 0 {
		_, err := fmt.Fprintln(w, "No route groups configured.")
		return err
	}
	for _, r := range rows {
		if _, err := fmt.Fprintf(w, "group/%-16s strategy=%-10s members=%s\n", r.ID, r.Strategy, strings.Join(r.Members, ",")); err != nil {
			return err
		}
	}
	return nil
}

func runGroupShow(args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai group show <id> [--json]", nil, "  tea-ai group show coding")
	}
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
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai group remove <id> [--json]", nil, "  tea-ai group remove coding")
	}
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
