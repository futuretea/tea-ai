package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/store"
)

const keyHelpUsage = `tea-ai key <create|list|revoke|limit> [flags]

Subcommands:
  create <name>   Create a new tea_sk_* client API key (raw secret shown once)
  list            List client API keys, policies, and budgets
  revoke <id>     Revoke a client API key by ID
  limit <id>      Update concurrency or token/USD budgets for a key`

func runKey(_ context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai key <create|list|revoke|limit> ...").
			WithHint("Run `tea-ai key --help` for subcommand details.")
	}
	if isHelpArg(args[0]) {
		return printSubcommandHelp(ioCfg.Stdout, keyHelpUsage, nil, "  tea-ai key create my-app\n  tea-ai key create teammate --allow-model 'group/*' --day-usd 5.0\n  tea-ai key list")
	}
	switch args[0] {
	case "create":
		return runKeyCreate(args[1:], jsonMode, ioCfg)
	case "list":
		return runKeyList(args[1:], jsonMode, ioCfg)
	case "revoke":
		return runKeyRevoke(args[1:], jsonMode, ioCfg)
	case "limit":
		return runKeyLimit(args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown key subcommand %q", args[0])).
			WithHint("Run `tea-ai key --help` to see available subcommands.")
	}
}

func openStoreForCLI(ioCfg IO) (*store.Store, error) {
	home, _, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return nil, err
	}
	return store.Open(store.DBPath(home))
}

func runKeyCreate(args []string, jsonMode bool, ioCfg IO) error {
	in, shown, err := parseKeyCreateArgs(args, ioCfg.Stdout)
	if err != nil || shown {
		return err
	}
	st, err := openStoreForCLI(ioCfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	ck, rawSecret, err := st.CreateClientKey(in)
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{
			"key":        ck,
			"api_key":    rawSecret,
			"shown_once": true,
		})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Created key %s (%s, role=%s)\nAPI Key (shown once): %s\n", ck.ID, ck.Name, ck.Role, rawSecret)
	return err
}

func parseKeyCreateArgs(args []string, out io.Writer) (store.CreateKeyInput, bool, error) {
	const usage = "tea-ai key create <name> [--role user|readonly|admin] [--allow-model M] [--alias A=B] [budget flags]"
	const examples = "  tea-ai key create my-app\n  tea-ai key create teammate --role user --allow-model 'group/*' --day-tokens 200000 --day-usd 5.0"
	fs := flag.NewFlagSet("key create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	role := fs.String("role", "user", "key role (user|readonly|admin; /v1/* only, never /_internal/*)")
	var allowModels stringListFlag
	var rawAliases stringListFlag
	fs.Var(&allowModels, "allow-model", "allowed model pattern (repeatable, e.g. group/*; omitted=all models)")
	fs.Var(&rawAliases, "alias", "model alias mapping src=dst (repeatable)")
	lim := bindLimitFlags(fs)
	if hasLeadingHelpFlag(args, 1) {
		return store.CreateKeyInput{}, true, printSubcommandHelp(out, usage, fs, examples)
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return store.CreateKeyInput{}, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: "+usage)
	}
	name := strings.TrimSpace(args[0])
	if shown, err := parseFlagSet(fs, args[1:], usage, examples, out); err != nil || shown {
		return store.CreateKeyInput{}, shown, err
	}
	if fs.NArg() > 0 {
		return store.CreateKeyInput{}, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected trailing arguments: %s", strings.Join(fs.Args(), " ")))
	}
	aliases, err := parseAliasPairs(rawAliases)
	if err != nil {
		return store.CreateKeyInput{}, false, err
	}
	return store.CreateKeyInput{
		Name: name, Role: *role, AllowedModels: allowModels, ModelAliases: aliases, Limits: lim.toLimits(),
	}, false, nil
}

type limitFlagSet struct {
	maxConc                                       *int
	dayTok, weekTok, monthTok, totalTok           *int64
	dayUSD, weekUSD, monthUSD, totalUSD           *float64
}

func bindLimitFlags(fs *flag.FlagSet) limitFlagSet {
	return limitFlagSet{
		maxConc:  fs.Int("max-concurrency", 0, "maximum concurrent requests"),
		dayTok:   fs.Int64("day-tokens", 0, "daily UTC token cap"),
		weekTok:  fs.Int64("week-tokens", 0, "rolling 7-day token cap"),
		monthTok: fs.Int64("month-tokens", 0, "monthly UTC token cap"),
		totalTok: fs.Int64("total-tokens", 0, "lifetime token cap"),
		dayUSD:   fs.Float64("day-usd", 0, "daily UTC USD cap"),
		weekUSD:  fs.Float64("week-usd", 0, "rolling 7-day USD cap"),
		monthUSD: fs.Float64("month-usd", 0, "monthly UTC USD cap"),
		totalUSD: fs.Float64("total-usd", 0, "lifetime USD cap"),
	}
}

func (l limitFlagSet) toLimits() store.KeyLimits {
	return store.KeyLimits{
		MaxConcurrency: *l.maxConc,
		DayTokens:      *l.dayTok,
		WeekTokens:     *l.weekTok,
		MonthTokens:    *l.monthTok,
		TotalTokens:    *l.totalTok,
		DayUSD:         *l.dayUSD,
		WeekUSD:        *l.weekUSD,
		MonthUSD:       *l.monthUSD,
		TotalUSD:       *l.totalUSD,
	}
}

func parseAliasPairs(raw []string) (map[string]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(raw))
	for _, pair := range raw {
		k, v, ok := strings.Cut(pair, "=")
		if !ok || strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			return nil, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("invalid --alias %q (expected src=dst)", pair))
		}
		out[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return out, nil
}

func runKeyList(args []string, jsonMode bool, ioCfg IO) error {
	if shown, err := handleNoArgHelp(args, "tea-ai key list [--json]", "  tea-ai key list\n  tea-ai key list --json", ioCfg.Stdout); err != nil || shown {
		return err
	}
	st, err := openStoreForCLI(ioCfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	keys, err := st.ListClientKeys()
	if err != nil {
		return err
	}
	return emitKeyList(ioCfg.Stdout, jsonMode, keys)
}

func emitKeyList(w io.Writer, jsonMode bool, keys []store.ClientKey) error {
	if jsonMode {
		return foundation.WriteJSON(w, map[string]any{"keys": keys})
	}
	if len(keys) == 0 {
		_, err := fmt.Fprintln(w, "No client API keys configured.")
		return err
	}
	for _, k := range keys {
		status := "active"
		if !k.Enabled || k.RevokedAt > 0 {
			status = "revoked"
		}
		if _, err := fmt.Fprintf(w, "%-22s %-18s role=%-8s status=%-7s prefix=%s%s\n", k.ID, k.Name, k.Role, status, k.KeyPrefix, formatKeyListExtras(k)); err != nil {
			return err
		}
	}
	return nil
}

func formatKeyListExtras(k store.ClientKey) string {
	var parts []string
	if len(k.AllowedModels) > 0 {
		parts = append(parts, "models="+strings.Join(k.AllowedModels, ","))
	}
	if len(k.ModelAliases) > 0 {
		parts = append(parts, fmt.Sprintf("aliases=%d", len(k.ModelAliases)))
	}
	if lim := formatKeyLimitsSummary(k.Limits); lim != "" {
		parts = append(parts, "limits="+lim)
	}
	if len(parts) == 0 {
		return ""
	}
	return " " + strings.Join(parts, " ")
}

func formatKeyLimitsSummary(l store.KeyLimits) string {
	var parts []string
	if l.MaxConcurrency > 0 {
		parts = append(parts, fmt.Sprintf("conc=%d", l.MaxConcurrency))
	}
	for _, item := range []struct {
		label string
		val   int64
	}{
		{"day_tok", l.DayTokens}, {"week_tok", l.WeekTokens}, {"month_tok", l.MonthTokens}, {"total_tok", l.TotalTokens},
	} {
		if item.val > 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", item.label, item.val))
		}
	}
	for _, item := range []struct {
		label string
		val   float64
	}{
		{"day_usd", l.DayUSD}, {"week_usd", l.WeekUSD}, {"month_usd", l.MonthUSD}, {"total_usd", l.TotalUSD},
	} {
		if item.val > 0 {
			parts = append(parts, fmt.Sprintf("%s=$%.2f", item.label, item.val))
		}
	}
	return strings.Join(parts, ",")
}

func runKeyRevoke(args []string, jsonMode bool, ioCfg IO) error {
	if hasHelpFlag(args) {
		return printSubcommandHelp(ioCfg.Stdout, "tea-ai key revoke <id> [--json]", nil, "  tea-ai key revoke key_123456")
	}
	if len(args) != 1 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai key revoke <id>")
	}
	st, err := openStoreForCLI(ioCfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	id := strings.TrimSpace(args[0])
	if err := st.RevokeClientKey(id); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"revoked": id})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Revoked client key %s\n", id)
	return err
}

func runKeyLimit(args []string, jsonMode bool, ioCfg IO) error {
	id, fs, lim, shown, err := parseKeyLimitArgs(args, ioCfg.Stdout)
	if err != nil || shown {
		return err
	}
	st, err := openStoreForCLI(ioCfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	existing, err := st.GetClientKeyByID(id)
	if err != nil {
		return err
	}
	updated := mergeVisitedLimits(existing.Limits, fs, lim)
	if err := st.UpdateClientKeyLimits(id, updated); err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"id": id, "limits": updated})
	}
	_, err = fmt.Fprintf(ioCfg.Stdout, "Updated limits for client key %s\n", id)
	return err
}

func parseKeyLimitArgs(args []string, out io.Writer) (string, *flag.FlagSet, limitFlagSet, bool, error) {
	const usage = "tea-ai key limit <id> [--max-concurrency N] [--day-tokens N] [--day-usd F] ..."
	const examples = "  tea-ai key limit key_123456 --day-usd 10.0 --max-concurrency 4"
	fs := flag.NewFlagSet("key limit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lim := bindLimitFlags(fs)
	if hasLeadingHelpFlag(args, 1) {
		return "", nil, limitFlagSet{}, true, printSubcommandHelp(out, usage, fs, examples)
	}
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		return "", nil, limitFlagSet{}, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: "+usage)
	}
	if shown, err := parseNoArgFlagSet(fs, args[1:], usage, examples, out); err != nil || shown {
		return "", nil, limitFlagSet{}, shown, err
	}
	return strings.TrimSpace(args[0]), fs, lim, false, nil
}

func mergeVisitedLimits(cur store.KeyLimits, fs *flag.FlagSet, lim limitFlagSet) store.KeyLimits {
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "max-concurrency":
			cur.MaxConcurrency = *lim.maxConc
		case "day-tokens":
			cur.DayTokens = *lim.dayTok
		case "week-tokens":
			cur.WeekTokens = *lim.weekTok
		case "month-tokens":
			cur.MonthTokens = *lim.monthTok
		case "total-tokens":
			cur.TotalTokens = *lim.totalTok
		case "day-usd":
			cur.DayUSD = *lim.dayUSD
		case "week-usd":
			cur.WeekUSD = *lim.weekUSD
		case "month-usd":
			cur.MonthUSD = *lim.monthUSD
		case "total-usd":
			cur.TotalUSD = *lim.totalUSD
		}
	})
	return cur
}
