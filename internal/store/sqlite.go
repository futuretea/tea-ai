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
	pruneReq      chan pruneCommand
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
		RawQuery: "_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)",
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
	if err := migrateSchema(db); err != nil {
		_ = db.Close()
		return nil, wrapSchemaError(err)
	}
	if err := hardenSQLitePerms(dbPath); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Store{
		db:         db,
		path:       dbPath,
		queue:      make(chan UsageRecord, defaultQueueCap),
		flushReq:   make(chan chan error, 4),
		pruneReq:   make(chan pruneCommand, 4),
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		flushEvery: defaultFlushEvery,
	}
	go s.writerLoop()
	return s, nil
}

func wrapSchemaError(err error) error {
	var appErr *foundation.AppError
	if errors.As(err, &appErr) {
		return err
	}
	return foundation.NewError(foundation.ExitInternal, foundation.CategoryInternal, fmt.Sprintf("init sqlite schema: %v", err)).WithCause(err)
}

func hardenSQLitePerms(dbPath string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		return foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, fmt.Sprintf("chmod sqlite db: %v", err)).WithCause(err)
	}
	for _, aux := range []string{dbPath + "-wal", dbPath + "-shm"} {
		if _, statErr := os.Lstat(aux); statErr == nil {
			_ = os.Chmod(aux, 0o600)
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
		case cmd := <-s.pruneReq:
			batch = drainQueue(s.queue, batch)
			s.handlePruneCommand(cmd, flush)
		case <-s.stopCh:
			batch = drainQueue(s.queue, batch)
			s.closeFlushErr = flush()
			return
		}
	}
}

func (s *Store) handlePruneCommand(cmd pruneCommand, flush func() error) {
	if err := flush(); err != nil {
		cmd.reply <- pruneReply{err: err}
		return
	}
	res, err := s.executePrune(cmd.opts)
	cmd.reply <- pruneReply{res: res, err: err}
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
