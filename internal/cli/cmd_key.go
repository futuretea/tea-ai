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

func runKey(_ context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) == 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai key <create|list|revoke|limit> ...")
	}
	switch args[0] {
	case "create":
		return runKeyCreate(args[1:], jsonMode, ioCfg)
	case "list":
		return runKeyList(jsonMode, ioCfg)
	case "revoke":
		return runKeyRevoke(args[1:], jsonMode, ioCfg)
	case "limit":
		return runKeyLimit(args[1:], jsonMode, ioCfg)
	default:
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unknown key subcommand %q", args[0]))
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
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai key create <name> [--role user|readonly|admin] [--allow-model M] [--alias A=B] [--max-concurrency N] [--day-tokens N] [--day-usd F]")
	}
	name := strings.TrimSpace(args[0])
	in, err := parseKeyCreateFlags(name, args[1:])
	if err != nil {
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

func parseKeyCreateFlags(name string, args []string) (store.CreateKeyInput, error) {
	fs := flag.NewFlagSet("key create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	role := fs.String("role", "user", "key role (user|readonly|admin)")
	var allowModels stringListFlag
	var rawAliases stringListFlag
	fs.Var(&allowModels, "allow-model", "allowed model pattern (repeatable, e.g. group/*)")
	fs.Var(&rawAliases, "alias", "model alias mapping src=dst (repeatable)")
	lim := bindLimitFlags(fs)
	if err := fs.Parse(args); err != nil {
		return store.CreateKeyInput{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	if fs.NArg() > 0 {
		return store.CreateKeyInput{}, foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected trailing arguments: %s", strings.Join(fs.Args(), " ")))
	}
	aliases, err := parseAliasPairs(rawAliases)
	if err != nil {
		return store.CreateKeyInput{}, err
	}
	return store.CreateKeyInput{
		Name: name, Role: *role, AllowedModels: allowModels, ModelAliases: aliases, Limits: lim.toLimits(),
	}, nil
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

func runKeyList(jsonMode bool, ioCfg IO) error {
	st, err := openStoreForCLI(ioCfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	keys, err := st.ListClientKeys()
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, map[string]any{"keys": keys})
	}
	if len(keys) == 0 {
		_, err = fmt.Fprintln(ioCfg.Stdout, "No client API keys configured.")
		return err
	}
	for _, k := range keys {
		status := "active"
		if !k.Enabled || k.RevokedAt > 0 {
			status = "revoked"
		}
		_, err = fmt.Fprintf(ioCfg.Stdout, "%-22s %-18s role=%-8s status=%-7s prefix=%s\n", k.ID, k.Name, k.Role, status, k.KeyPrefix)
		if err != nil {
			return err
		}
	}
	return nil
}

func runKeyRevoke(args []string, jsonMode bool, ioCfg IO) error {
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
	if len(args) < 1 || strings.HasPrefix(args[0], "-") {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, "usage: tea-ai key limit <id> [--max-concurrency N] [--day-tokens N] [--day-usd F] ...")
	}
	id := strings.TrimSpace(args[0])
	fs := flag.NewFlagSet("key limit", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	lim := bindLimitFlags(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	if fs.NArg() > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected trailing arguments: %s", strings.Join(fs.Args(), " ")))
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

func runUsage(_ context.Context, args []string, jsonMode bool, ioCfg IO) error {
	fs := flag.NewFlagSet("usage", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	rng := fs.String("range", "24h", "time range (1h|24h|7d|30d|all)")
	keyID := fs.String("key", "", "filter by client key ID")
	limit := fs.Int("limit", 20, "maximum recent records to display")
	if err := fs.Parse(args); err != nil {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, err.Error())
	}
	st, err := openStoreForCLI(ioCfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	rep, err := st.QueryUsage(store.UsageQuery{
		Range:       strings.TrimSpace(*rng),
		ClientKeyID: strings.TrimSpace(*keyID),
		Limit:       *limit,
	})
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, rep)
	}
	_, err = fmt.Fprintf(
		ioCfg.Stdout,
		"Usage (%s): requests=%d input=%d output=%d cache_read=%d cache_write=%d cost=$%.4f\n",
		rep.Range, rep.Summary.Requests, rep.Summary.InputTokens, rep.Summary.OutputTokens,
		rep.Summary.CacheReadTokens, rep.Summary.CacheWriteTokens, rep.Summary.CostUSD,
	)
	if err != nil {
		return err
	}
	for _, m := range rep.ByModel {
		_, err = fmt.Fprintf(ioCfg.Stdout, "  %-14s %-28s reqs=%-5d tokens=%-9d cost=$%.4f\n", m.Provider, m.Model, m.Requests, m.TotalTokens, m.CostUSD)
		if err != nil {
			return err
		}
	}
	return nil
}
