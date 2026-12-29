package store

import (
	"fmt"
	"strings"
	"time"
)

// UsageQuery filters paginated ledger queries and summary aggregations.
type UsageQuery struct {
	Range       string // 1h | 24h | 7d | 30d | all
	ClientKeyID string
	Cursor      int64 // keyset pagination: return events with id < Cursor
	Limit       int
	Now         time.Time
}

// UsageSummary aggregates totals for a queried range.
type UsageSummary struct {
	Requests         int64   `json:"requests"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	ReasoningTokens  int64   `json:"reasoning_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

// ModelUsageBreakdown aggregates spend per (provider, model).
type ModelUsageBreakdown struct {
	Provider     string  `json:"provider"`
	Model        string  `json:"model"`
	Requests     int64   `json:"requests"`
	TotalTokens  int64   `json:"total_tokens"`
	CostUSD      float64 `json:"cost_usd"`
}

// UsageReport is returned by GET /v1/tea-ai/usage and `tea-ai usage`.
type UsageReport struct {
	Range      string                `json:"range"`
	Summary    UsageSummary          `json:"summary"`
	ByModel    []ModelUsageBreakdown `json:"by_model"`
	Records    []UsageRecord         `json:"records"`
	NextCursor int64                 `json:"next_cursor,omitempty"`
}

// WindowSpend holds (tokens, usd) spend in a single budget window.
type WindowSpend struct {
	Tokens int64   `json:"tokens"`
	USD    float64 `json:"usd"`
}

// WindowTotals holds committed multi-window spend for a client key.
type WindowTotals struct {
	Day   WindowSpend `json:"day"`
	Week  WindowSpend `json:"week"`
	Month WindowSpend `json:"month"`
	Total WindowSpend `json:"total"`
}

// UpstreamWindowStats holds committed rolling-5h request timestamps and UTC day
// request/token totals for one upstream (provider, key_id) account slot.
type UpstreamWindowStats struct {
	Recent5hTimestamps []int64
	DayRequests        int64
	DayTokens          int64
}

// QueryUsage returns summary totals, per-model breakdown, and cursor-paginated records.
func (s *Store) QueryUsage(q UsageQuery) (UsageReport, error) {
	now := q.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	normRange, sinceTS := parseUsageRange(q.Range, now)
	limit := q.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	where, args := buildUsageWhere(sinceTS, q.ClientKeyID, 0)
	summary, err := s.querySummary(where, args)
	if err != nil {
		return UsageReport{}, err
	}
	byModel, err := s.queryByModel(where, args)
	if err != nil {
		return UsageReport{}, err
	}
	recWhere, recArgs := buildUsageWhere(sinceTS, q.ClientKeyID, q.Cursor)
	records, nextCursor, err := s.queryRecords(recWhere, recArgs, limit)
	if err != nil {
		return UsageReport{}, err
	}
	return UsageReport{
		Range:      normRange,
		Summary:    summary,
		ByModel:    byModel,
		Records:    records,
		NextCursor: nextCursor,
	}, nil
}

func (s *Store) querySummary(where string, args []any) (UsageSummary, error) {
	var sum UsageSummary
	err := s.db.QueryRow(`SELECT
		COUNT(*),
		COALESCE(SUM(input_tokens), 0),
		COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(cache_read_tokens), 0),
		COALESCE(SUM(cache_write_tokens), 0),
		COALESCE(SUM(reasoning_tokens), 0),
		COALESCE(SUM(cost_usd), 0)
		FROM usage_events `+where, args...,
	).Scan(&sum.Requests, &sum.InputTokens, &sum.OutputTokens, &sum.CacheReadTokens, &sum.CacheWriteTokens, &sum.ReasoningTokens, &sum.CostUSD)
	return sum, err
}

func (s *Store) queryByModel(where string, args []any) ([]ModelUsageBreakdown, error) {
	rows, err := s.db.Query(`SELECT provider, model, COUNT(*),
		COALESCE(SUM(input_tokens + output_tokens + cache_read_tokens + cache_write_tokens), 0),
		COALESCE(SUM(cost_usd), 0)
		FROM usage_events `+where+` GROUP BY provider, model ORDER BY SUM(cost_usd) DESC, COUNT(*) DESC LIMIT 50`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]ModelUsageBreakdown, 0)
	for rows.Next() {
		var m ModelUsageBreakdown
		if err := rows.Scan(&m.Provider, &m.Model, &m.Requests, &m.TotalTokens, &m.CostUSD); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) queryRecords(where string, args []any, limit int) ([]UsageRecord, int64, error) {
	qArgs := append(append([]any(nil), args...), limit+1)
	rows, err := s.db.Query(`SELECT id, ts, client_key_id, provider, key_id, model, protocol, status_code,
		input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
		cost_usd, ttft_ms, duration_ms, streamed, failover_count, error_reason
		FROM usage_events `+where+` ORDER BY id DESC LIMIT ?`, qArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	out := make([]UsageRecord, 0, limit)
	for rows.Next() {
		var r UsageRecord
		var streamed int
		if err := rows.Scan(
			&r.ID, &r.Timestamp, &r.ClientKeyID, &r.Provider, &r.KeyID, &r.Model, &r.Protocol, &r.StatusCode,
			&r.InputTokens, &r.OutputTokens, &r.CacheReadTokens, &r.CacheWriteTokens, &r.ReasoningTokens,
			&r.CostUSD, &r.TTFTMs, &r.DurationMs, &streamed, &r.FailoverCount, &r.ErrorReason,
		); err != nil {
			return nil, 0, err
		}
		r.Streamed = streamed == 1
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	var nextCursor int64
	if len(out) > limit {
		out = out[:limit]
		nextCursor = out[len(out)-1].ID
	}
	return out, nextCursor, nil
}

// KeyWindowTotals aggregates committed UTC day, 7-day week, UTC month, and lifetime spend for keyID.
func (s *Store) KeyWindowTotals(keyID string, now time.Time) (WindowTotals, error) {
	if s == nil {
		return WindowTotals{}, nil
	}
	if err := s.Flush(); err != nil {
		return WindowTotals{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	utc := now.UTC()
	dayStart := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC).Unix()
	weekStart := utc.AddDate(0, 0, -7).Unix()
	monthStart := time.Date(utc.Year(), utc.Month(), 1, 0, 0, 0, 0, time.UTC).Unix()

	var wt WindowTotals
	err := s.db.QueryRow(`SELECT
		COALESCE(SUM(CASE WHEN ts >= ? THEN input_tokens + output_tokens + cache_read_tokens + cache_write_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN ts >= ? THEN cost_usd ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN ts >= ? THEN input_tokens + output_tokens + cache_read_tokens + cache_write_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN ts >= ? THEN cost_usd ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN ts >= ? THEN input_tokens + output_tokens + cache_read_tokens + cache_write_tokens ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN ts >= ? THEN cost_usd ELSE 0 END), 0),
		COALESCE((SELECT archived_tokens FROM client_keys WHERE id = ?), 0) + COALESCE(SUM(input_tokens + output_tokens + cache_read_tokens + cache_write_tokens), 0),
		COALESCE((SELECT archived_usd FROM client_keys WHERE id = ?), 0) + COALESCE(SUM(cost_usd), 0)
		FROM usage_events WHERE client_key_id = ?`,
		dayStart, dayStart, weekStart, weekStart, monthStart, monthStart, keyID, keyID, keyID,
	).Scan(
		&wt.Day.Tokens, &wt.Day.USD,
		&wt.Week.Tokens, &wt.Week.USD,
		&wt.Month.Tokens, &wt.Month.USD,
		&wt.Total.Tokens, &wt.Total.USD,
	)
	return wt, err
}

const upstreamQuotaExcludedReasons = `('upstream_capacity_limit', 'upstream_quota_guard', 'quota_store_unavailable', 'invalid_request', 'invalid_proxy_url', 'invalid_tls_fingerprint', 'key_resolve_error')`

// UpstreamWindowStats aggregates rolling 5-hour request timestamps and UTC day
// request/token totals for one upstream (provider, keyID) slot, excluding local
// pre-dial/capacity/quota rejections so soft caps only count real upstream calls.
func (s *Store) UpstreamWindowStats(provider, keyID string, now time.Time) (UpstreamWindowStats, error) {
	if s == nil {
		return UpstreamWindowStats{}, nil
	}
	if err := s.Flush(); err != nil {
		return UpstreamWindowStats{}, err
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	utc := now.UTC()
	since5h := utc.Add(-5 * time.Hour).Unix()
	dayStart := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC).Unix()

	var stats UpstreamWindowStats
	if err := s.db.QueryRow(`SELECT
		COUNT(*),
		COALESCE(SUM(input_tokens + output_tokens + cache_read_tokens + cache_write_tokens), 0)
		FROM usage_events
		WHERE provider = ? AND key_id = ? AND ts >= ?
		  AND error_reason NOT IN `+upstreamQuotaExcludedReasons,
		provider, keyID, dayStart,
	).Scan(&stats.DayRequests, &stats.DayTokens); err != nil {
		return UpstreamWindowStats{}, err
	}
	rows, err := s.db.Query(`SELECT ts FROM usage_events
		WHERE provider = ? AND key_id = ? AND ts >= ?
		  AND error_reason NOT IN `+upstreamQuotaExcludedReasons+`
		ORDER BY ts ASC LIMIT 50000`,
		provider, keyID, since5h,
	)
	if err != nil {
		return UpstreamWindowStats{}, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			return UpstreamWindowStats{}, err
		}
		stats.Recent5hTimestamps = append(stats.Recent5hTimestamps, ts)
	}
	return stats, rows.Err()
}

func parseUsageRange(raw string, now time.Time) (string, int64) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1h":
		return "1h", now.Add(-time.Hour).Unix()
	case "", "24h":
		return "24h", now.Add(-24 * time.Hour).Unix()
	case "7d":
		return "7d", now.AddDate(0, 0, -7).Unix()
	case "30d":
		return "30d", now.AddDate(0, 0, -30).Unix()
	case "all":
		return "all", 0
	default:
		return "24h", now.Add(-24 * time.Hour).Unix()
	}
}

func buildUsageWhere(sinceTS int64, clientKeyID string, cursor int64) (string, []any) {
	var clauses []string
	var args []any
	if sinceTS > 0 {
		clauses = append(clauses, "ts >= ?")
		args = append(args, sinceTS)
	}
	if strings.TrimSpace(clientKeyID) != "" {
		clauses = append(clauses, "client_key_id = ?")
		args = append(args, strings.TrimSpace(clientKeyID))
	}
	if cursor > 0 {
		clauses = append(clauses, "id < ?")
		args = append(args, cursor)
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return fmt.Sprintf("WHERE %s", strings.Join(clauses, " AND ")), args
}
