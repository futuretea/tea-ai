package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/store"
)

func runUsage(_ context.Context, args []string, jsonMode bool, ioCfg IO) error {
	if len(args) > 0 && args[0] == "prune" {
		return runUsagePrune(args[1:], jsonMode, ioCfg)
	}
	return runUsageQuery(args, jsonMode, ioCfg)
}

func runUsageQuery(args []string, jsonMode bool, ioCfg IO) error {
	const usage = "tea-ai usage [--range 1h|24h|7d|30d|all] [--key <key_id>] [--limit N] [--json]\n  tea-ai usage prune [--older-than <N>d] [--dry-run] [--json]"
	const examples = "  tea-ai usage --range 24h\n  tea-ai usage --range 7d --key key_123456\n  tea-ai usage prune --older-than 90d --dry-run"
	fs := flag.NewFlagSet("usage", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	rng := fs.String("range", "24h", "time range (1h|24h|7d|30d|all)")
	keyID := fs.String("key", "", "filter by client key ID")
	limit := fs.Int("limit", 20, "maximum recent records to display")
	if shown, err := parseFlagSet(fs, args, usage, examples, ioCfg.Stdout); err != nil || shown {
		return err
	}
	if fs.NArg() > 0 {
		return foundation.NewError(foundation.ExitUsage, foundation.CategoryUsage, fmt.Sprintf("unexpected arguments: %s", strings.Join(fs.Args(), " ")))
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

func runUsagePrune(args []string, jsonMode bool, ioCfg IO) error {
	const usage = "tea-ai usage prune [--older-than <N>d] [--dry-run] [--json]"
	const examples = "  tea-ai usage prune --older-than 90d --dry-run\n  tea-ai usage prune --older-than 60d"
	fs := flag.NewFlagSet("usage prune", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	olderThan := fs.String("older-than", "", "delete records older than <N>d (minimum 35d; defaults to server.usage_retention_days)")
	dryRun := fs.Bool("dry-run", false, "report matching rows and archived totals without deleting")
	if shown, err := parseNoArgFlagSet(fs, args, usage, examples, ioCfg.Stdout); err != nil || shown {
		return err
	}

	days, skipped, err := resolvePruneRetentionDays(*olderThan, ioCfg)
	if err != nil {
		return err
	}
	if skipped {
		if jsonMode {
			return foundation.WriteJSON(ioCfg.Stdout, map[string]any{
				"skipped": true,
				"reason":  "retention_disabled",
			})
		}
		_, err = fmt.Fprintln(ioCfg.Stdout, "Automatic usage retention is disabled (server.usage_retention_days: 0). Pass --older-than <N>d (minimum 35d) to prune explicitly.")
		return err
	}

	st, err := openStoreForCLI(ioCfg)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	res, err := st.PruneUsage(store.PruneOptions{RetentionDays: days, DryRun: *dryRun})
	if err != nil {
		return err
	}
	if jsonMode {
		return foundation.WriteJSON(ioCfg.Stdout, res)
	}
	prefix := "Pruned"
	if res.DryRun {
		prefix = "Dry-run would prune"
	}
	_, err = fmt.Fprintf(
		ioCfg.Stdout,
		"%s %d usage records older than %dd (archived %d keys, %d tokens, $%.4f)\n",
		prefix, res.DeletedRows, days, res.ArchivedKeys, res.ArchivedTokens, res.ArchivedUSD,
	)
	return err
}

func resolvePruneRetentionDays(rawFlag string, ioCfg IO) (int, bool, error) {
	if trimmed := strings.TrimSpace(rawFlag); trimmed != "" {
		days, err := parseRetentionDaysFlag(trimmed)
		return days, false, err
	}
	_, cfgPath, err := resolveHomeAndConfig(ioCfg)
	if err != nil {
		return 0, false, err
	}
	cfg, err := loadOrDefaultConfig(cfgPath)
	if err != nil {
		return 0, false, err
	}
	days := cfg.EffectiveUsageRetentionDays()
	if days == 0 {
		return 0, true, nil
	}
	return days, false, nil
}

func parseRetentionDaysFlag(raw string) (int, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.TrimSuffix(norm, "d")
	days, err := strconv.Atoi(norm)
	if err != nil || days < store.MinUsageRetentionDays || days > store.MaxUsageRetentionDays {
		return 0, foundation.NewError(
			foundation.ExitUsage,
			foundation.CategoryUsage,
			fmt.Sprintf("invalid --older-than %q (expected <N>d with %d <= N <= %d, e.g. 90d)", raw, store.MinUsageRetentionDays, store.MaxUsageRetentionDays),
		)
	}
	return days, nil
}
