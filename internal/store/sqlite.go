package store

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	defaultQueueCap   = 4096
	defaultBatchSize  = 64
	defaultFlushEvery = 250 * time.Millisecond
)

// UsageRecord represents one completed gateway request written asynchronously
// to the SQLite WAL ledger.
type UsageRecord struct {
	ID               int64   `json:"id,omitempty"`
	Timestamp        int64   `json:"ts"`
	ClientKeyID      string  `json:"client_key_id"`
	Provider         string  `json:"provider"`
	KeyID            string  `json:"key_id"`
	Model            string  `json:"model"`
	Protocol         string  `json:"protocol"`
	StatusCode       int     `json:"status_code"`
	InputTokens      int64   `json:"input_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int64   `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int64   `json:"reasoning_tokens,omitempty"`
	CostUSD          float64 `json:"cost_usd"`
	TTFTMs           int64   `json:"ttft_ms,omitempty"`
	DurationMs       int64   `json:"duration_ms"`
	Streamed         bool    `json:"streamed"`
	FailoverCount    int     `json:"failover_count,omitempty"`
	ErrorReason      string  `json:"error_reason,omitempty"`
}

// Store is the single SQLite WAL entry gate for usage ledger and client keys.
// Hot-path usage writes go through a bounded async channel batched in a single
// background goroutine so streaming requests never block on disk I/O.
type Store struct {
	db            *sql.DB
	path          string
	queue         chan UsageRecord
	flushReq      chan chan error
	stopCh        chan struct{}
	doneCh        chan struct{}
	closeOnce     sync.Once
	closed        atomic.Bool
	dropped       atomic.Int64
	closeFlushErr error
	flushEvery    time.Duration
}

func sqliteDSN(dbPath string) string {
	u := &url.URL{
		Scheme:   "file",
		OmitHost: true,
		Path:     filepath.ToSlash(filepath.Clean(dbPath)),
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)",
	}
	return u.String()
}

// DBPath returns the canonical usage ledger SQLite database path under homeDir.
func DBPath(homeDir string) string {
	return filepath.Join(homeDir, "usage.db")
}

// Open enforces anti-symlink + 0700 parent dir, opens zero-CGO modernc.org/sqlite
// with WAL and busy_timeout(5000), secures 0600 mode, migrates schema, and starts
// the async usage writer goroutine.
func Open(dbPath string) (*Store, error) {
	for _, p := range []string{dbPath, dbPath + "-wal", dbPath + "-shm"} {
		if err := paths.RefuseSymlink(p); err != nil {
			return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
		}
	}
	if err := paths.EnsurePrivateDir(filepath.Dir(dbPath)); err != nil {
		return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategoryConfig, err.Error()).WithCause(err)
	}
	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		return nil, foundation.NewError(foundation.ExitInternal, foundation.CategoryInternal, fmt.Sprintf("open sqlite: %v", err)).WithCause(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := initSchema(db); err != nil {
		_ = db.Close()
		return nil, foundation.NewError(foundation.ExitInternal, foundation.CategoryInternal, fmt.Sprintf("init sqlite schema: %v", err)).WithCause(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(dbPath, 0o600); err != nil {
			_ = db.Close()
			return nil, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("chmod sqlite db: %v", err)).WithCause(err)
		}
		for _, aux := range []string{dbPath + "-wal", dbPath + "-shm"} {
			if _, statErr := os.Lstat(aux); statErr == nil {
				_ = os.Chmod(aux, 0o600)
			}
		}
	}
	s := &Store{
		db:         db,
		path:       dbPath,
		queue:      make(chan UsageRecord, defaultQueueCap),
		flushReq:   make(chan chan error, 4),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		flushEvery: defaultFlushEvery,
	}
	go s.writerLoop()
	return s, nil
}

func initSchema(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS usage_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			ts INTEGER NOT NULL,
			client_key_id TEXT NOT NULL DEFAULT '',
			provider TEXT NOT NULL,
			key_id TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL,
			protocol TEXT NOT NULL DEFAULT '',
			status_code INTEGER NOT NULL,
			input_tokens INTEGER NOT NULL DEFAULT 0,
			output_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens INTEGER NOT NULL DEFAULT 0,
			cache_write_tokens INTEGER NOT NULL DEFAULT 0,
			reasoning_tokens INTEGER NOT NULL DEFAULT 0,
			cost_usd REAL NOT NULL DEFAULT 0,
			ttft_ms INTEGER NOT NULL DEFAULT 0,
			duration_ms INTEGER NOT NULL DEFAULT 0,
			streamed INTEGER NOT NULL DEFAULT 0,
			failover_count INTEGER NOT NULL DEFAULT 0,
			error_reason TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE INDEX IF NOT EXISTS idx_usage_ts ON usage_events(ts DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_usage_client_ts ON usage_events(client_key_id, ts DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_usage_upstream_ts ON usage_events(provider, key_id, ts DESC);`,
		`CREATE TABLE IF NOT EXISTS client_keys (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			key_hash TEXT NOT NULL UNIQUE,
			key_prefix TEXT NOT NULL,
			role TEXT NOT NULL DEFAULT 'user',
			enabled INTEGER NOT NULL DEFAULT 1,
			allowed_models TEXT NOT NULL DEFAULT '[]',
			model_aliases TEXT NOT NULL DEFAULT '{}',
			max_concurrency INTEGER NOT NULL DEFAULT 0,
			day_tokens INTEGER NOT NULL DEFAULT 0,
			week_tokens INTEGER NOT NULL DEFAULT 0,
			month_tokens INTEGER NOT NULL DEFAULT 0,
			total_tokens INTEGER NOT NULL DEFAULT 0,
			day_usd REAL NOT NULL DEFAULT 0,
			week_usd REAL NOT NULL DEFAULT 0,
			month_usd REAL NOT NULL DEFAULT 0,
			total_usd REAL NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			revoked_at INTEGER NOT NULL DEFAULT 0
		);`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// RecordUsageAsync enqueues rec without blocking or performing disk I/O.
func (s *Store) RecordUsageAsync(rec UsageRecord) bool {
	if s == nil || s.closed.Load() {
		return false
	}
	if rec.Timestamp == 0 {
		rec.Timestamp = time.Now().UTC().Unix()
	}
	select {
	case s.queue <- rec:
		return true
	default:
		s.dropped.Add(1)
		return false
	}
}

// DroppedUsageCount reports how many usage records were dropped due to queue overflow or write failure.
func (s *Store) DroppedUsageCount() int64 {
	if s == nil {
		return 0
	}
	return s.dropped.Load()
}

// Flush synchronously drains all currently queued async usage events to SQLite.
func (s *Store) Flush() error {
	if s == nil || s.closed.Load() {
		return nil
	}
	ch := make(chan error, 1)
	select {
	case s.flushReq <- ch:
	case <-s.doneCh:
		return nil
	}
	select {
	case err := <-ch:
		return err
	case <-s.doneCh:
		return nil
	}
}

// Close stops the background writer, drains remaining queued events, and closes SQLite.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		close(s.stopCh)
		<-s.doneCh
		closeErr = errors.Join(s.closeFlushErr, s.db.Close())
	})
	return closeErr
}

func (s *Store) writerLoop() {
	defer close(s.doneCh)
	ticker := time.NewTicker(s.flushEvery)
	defer ticker.Stop()

	batch := make([]UsageRecord, 0, defaultBatchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := s.writeBatch(batch)
		if err != nil {
			s.dropped.Add(int64(len(batch)))
		}
		batch = batch[:0]
		return err
	}

	for {
		select {
		case rec := <-s.queue:
			batch = append(batch, rec)
			if len(batch) >= defaultBatchSize {
				_ = flush()
			}
		case <-ticker.C:
			_ = flush()
		case reply := <-s.flushReq:
			batch = drainQueue(s.queue, batch)
			reply <- flush()
		case <-s.stopCh:
			batch = drainQueue(s.queue, batch)
			s.closeFlushErr = flush()
			return
		}
	}
}

func drainQueue(q <-chan UsageRecord, batch []UsageRecord) []UsageRecord {
	for {
		select {
		case rec := <-q:
			batch = append(batch, rec)
		default:
			return batch
		}
	}
}

func (s *Store) writeBatch(records []UsageRecord) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT INTO usage_events(
		ts, client_key_id, provider, key_id, model, protocol, status_code,
		input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens,
		cost_usd, ttft_ms, duration_ms, streamed, failover_count, error_reason
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, r := range records {
		streamed := 0
		if r.Streamed {
			streamed = 1
		}
		if _, err := stmt.Exec(
			r.Timestamp, r.ClientKeyID, r.Provider, r.KeyID, r.Model, r.Protocol, r.StatusCode,
			r.InputTokens, r.OutputTokens, r.CacheReadTokens, r.CacheWriteTokens, r.ReasoningTokens,
			r.CostUSD, r.TTFTMs, r.DurationMs, streamed, r.FailoverCount, r.ErrorReason,
		); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}
