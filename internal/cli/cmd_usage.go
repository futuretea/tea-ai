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
