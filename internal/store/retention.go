package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
)

const (
	DefaultUsageRetentionDays = 90
	MinUsageRetentionDays     = 35
	MaxUsageRetentionDays     = 36500
)

// PruneOptions configures usage_events retention cleanup.
type PruneOptions struct {
	RetentionDays int
	Now           time.Time
	DryRun        bool
}

// PruneResult summarizes a retention prune execution or dry-run.
type PruneResult struct {
	Disabled       bool    `json:"disabled,omitempty"`
	DryRun         bool    `json:"dry_run,omitempty"`
	CutoffTS       int64   `json:"cutoff_ts,omitempty"`
	DeletedRows    int64   `json:"deleted_rows"`
	ArchivedKeys   int64   `json:"archived_keys"`
	ArchivedTokens int64   `json:"archived_tokens"`
	ArchivedUSD    float64 `json:"archived_usd"`
}

type pruneCommand struct {
	opts  PruneOptions
	reply chan pruneReply
}

type pruneReply struct {
	res PruneResult
	err error
}

type clientKeyArchiveDelta struct {
	keyID  string
	tokens int64
	usd    float64
}

// EffectivePruneCutoff clamps the deletion cutoff strictly before the current
// UTC month and rolling 7-day windows so active budgets and upstream 5h/24h
// quota windows are never affected.
func EffectivePruneCutoff(now time.Time, retentionDays int) int64 {
	utc := now.UTC()
	byRetention := utc.AddDate(0, 0, -retentionDays).Unix()
	monthGuard := time.Date(utc.Year(), utc.Month(), 1, 0, 0, 0, 0, time.UTC).Add(-24 * time.Hour).Unix()
	weekGuard := utc.AddDate(0, 0, -8).Unix()
	return min(byRetention, min(monthGuard, weekGuard))
}

// PruneUsage archives client lifetime totals into client_keys and deletes
// expired usage_events atomically under BEGIN IMMEDIATE, serialized through
// writerLoop so in-process async writes never race with pruning.
func (s *Store) PruneUsage(opts PruneOptions) (PruneResult, error) {
	if opts.RetentionDays == 0 {
		return PruneResult{Disabled: true}, nil
	}
	if opts.RetentionDays < MinUsageRetentionDays || opts.RetentionDays > MaxUsageRetentionDays {
		return PruneResult{}, foundation.NewError(
			foundation.ExitUsage,
			foundation.CategoryUsage,
			fmt.Sprintf("usage retention must be 0 (disabled) or between %d and %d days (got %d)", MinUsageRetentionDays, MaxUsageRetentionDays, opts.RetentionDays),
		)
	}
	if s == nil || s.closed.Load() {
		return PruneResult{}, foundation.NewError(foundation.ExitInternal, foundation.CategoryInternal, os.ErrClosed.Error())
	}
	cmd := pruneCommand{opts: opts, reply: make(chan pruneReply, 1)}
	select {
	case s.pruneReq <- cmd:
	case <-s.doneCh:
		return PruneResult{}, foundation.NewError(foundation.ExitInternal, foundation.CategoryInternal, os.ErrClosed.Error())
	}
	select {
	case rep := <-cmd.reply:
		return rep.res, rep.err
	case <-s.doneCh:
		return PruneResult{}, foundation.NewError(foundation.ExitInternal, foundation.CategoryInternal, os.ErrClosed.Error())
	}
}

func (s *Store) executePrune(opts PruneOptions) (PruneResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cutoff := EffectivePruneCutoff(now, opts.RetentionDays)
	if opts.DryRun {
		return s.dryRunPrune(cutoff)
	}
	return s.commitPrune(cutoff)
}

func (s *Store) dryRunPrune(cutoff int64) (PruneResult, error) {
	ctx := context.Background()
	res := PruneResult{DryRun: true, CutoffTS: cutoff}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM usage_events WHERE ts < ?`, cutoff).Scan(&res.DeletedRows); err != nil {
		return PruneResult{}, err
	}
	err := s.db.QueryRowContext(ctx, `SELECT
		COUNT(DISTINCT u.client_key_id),
		COALESCE(SUM(u.input_tokens + u.output_tokens + u.cache_read_tokens + u.cache_write_tokens), 0),
		COALESCE(SUM(u.cost_usd), 0)
		FROM usage_events u
		INNER JOIN client_keys k ON k.id = u.client_key_id
		WHERE u.ts < ?`, cutoff,
	).Scan(&res.ArchivedKeys, &res.ArchivedTokens, &res.ArchivedUSD)
	return res, err
}

func (s *Store) commitPrune(cutoff int64) (PruneResult, error) {
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return PruneResult{}, err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return PruneResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		}
	}()

	res, err := archiveAndDeleteExpired(ctx, conn, cutoff)
	if err != nil {
		return PruneResult{}, err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return PruneResult{}, err
	}
	committed = true

	if res.DeletedRows > 0 {
		_, _ = conn.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
	}
	return res, nil
}

func archiveAndDeleteExpired(ctx context.Context, conn *sql.Conn, cutoff int64) (PruneResult, error) {
	deltas, err := collectArchiveDeltas(ctx, conn, cutoff)
	if err != nil {
		return PruneResult{}, err
	}
	res := PruneResult{CutoffTS: cutoff}
	for _, d := range deltas {
		upd, err := conn.ExecContext(ctx, `UPDATE client_keys
			SET archived_tokens = archived_tokens + ?, archived_usd = archived_usd + ?
			WHERE id = ?`, d.tokens, d.usd, d.keyID)
		if err != nil {
			return PruneResult{}, err
		}
		if n, _ := upd.RowsAffected(); n > 0 {
			res.ArchivedKeys += n
			res.ArchivedTokens += d.tokens
			res.ArchivedUSD += d.usd
		}
	}
	del, err := conn.ExecContext(ctx, `DELETE FROM usage_events WHERE ts < ?`, cutoff)
	if err != nil {
		return PruneResult{}, err
	}
	res.DeletedRows, _ = del.RowsAffected()
	return res, nil
}

func collectArchiveDeltas(ctx context.Context, conn *sql.Conn, cutoff int64) ([]clientKeyArchiveDelta, error) {
	rows, err := conn.QueryContext(ctx, `SELECT u.client_key_id,
		COALESCE(SUM(u.input_tokens + u.output_tokens + u.cache_read_tokens + u.cache_write_tokens), 0),
		COALESCE(SUM(u.cost_usd), 0)
		FROM usage_events u
		INNER JOIN client_keys k ON k.id = u.client_key_id
		WHERE u.ts < ?
		GROUP BY u.client_key_id`, cutoff)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []clientKeyArchiveDelta
	for rows.Next() {
		var d clientKeyArchiveDelta
		if err := rows.Scan(&d.keyID, &d.tokens, &d.usd); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}
