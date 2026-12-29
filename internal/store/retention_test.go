package store_test

import (
	"bytes"
	"database/sql"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/store"
)

func seedV0Database(t *testing.T, dbPath string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	stmts := []string{
		`CREATE TABLE usage_events (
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
		`CREATE TABLE client_keys (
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
		`INSERT INTO client_keys(id, name, key_hash, key_prefix, role, enabled, created_at) VALUES ('key_legacy', 'legacy', 'hash_legacy', 'tea_sk_leg...', 'user', 1, 1700000000);`,
		`INSERT INTO usage_events(ts, client_key_id, provider, key_id, model, status_code, input_tokens, output_tokens, cost_usd) VALUES (1700000100, 'key_legacy', 'openai', 'default', 'gpt-5', 200, 300, 100, 0.25);`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("seed v0 stmt failed: %v", err)
		}
	}
}

func TestStoreMigrateFromV0IdempotentAndPreservesData(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "usage.db")
	seedV0Database(t, dbPath)

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("Open v0 db failed: %v", err)
	}
	ck, err := st.GetClientKeyByID("key_legacy")
	if err != nil || ck.Name != "legacy" {
		t.Fatalf("legacy client key lost after migration: %+v, %v", ck, err)
	}
	wt, err := st.KeyWindowTotals("key_legacy", time.Now().UTC())
	if err != nil || wt.Total.Tokens != 400 || math.Abs(wt.Total.USD-0.25) > 1e-9 {
		t.Fatalf("legacy usage lost after migration: %+v, %v", wt, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Verify PRAGMA user_version reached CurrentSchemaVersion and reopen is idempotent.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var ver int
	if err := rawDB.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()
	if ver != store.CurrentSchemaVersion {
		t.Fatalf("user_version = %d, want %d", ver, store.CurrentSchemaVersion)
	}

	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("second Open v2 failed: %v", err)
	}
	_ = st2.Close()

	// Half-migrated database (v1 with archived_tokens already present, missing archived_usd) must upgrade cleanly.
	halfPath := filepath.Join(t.TempDir(), "half.db")
	seedV0Database(t, halfPath)
	halfDB, err := sql.Open("sqlite", halfPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := halfDB.Exec(`ALTER TABLE client_keys ADD COLUMN archived_tokens INTEGER NOT NULL DEFAULT 15; PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
	_ = halfDB.Close()

	stHalf, err := store.Open(halfPath)
	if err != nil {
		t.Fatalf("Open half-migrated v1 db failed: %v", err)
	}
	defer func() { _ = stHalf.Close() }()
	wtHalf, err := stHalf.KeyWindowTotals("key_legacy", time.Now().UTC())
	if err != nil || wtHalf.Total.Tokens != 415 {
		t.Fatalf("half-migrated totals = (%+v, %v), want 415 tokens", wtHalf, err)
	}
}

func TestStoreOpenRejectsFutureSchemaVersion(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "future.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	beforeBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	_, err = store.Open(dbPath)
	if err == nil {
		t.Fatalf("Open succeeded on future user_version=99, want Fail-Closed error")
	}
	var appErr *foundation.AppError
	if !errors.As(err, &appErr) || appErr.Code != foundation.ExitUsage || appErr.Category != foundation.CategoryConfig {
		t.Fatalf("Open future version err = %+v, want AppError(ExitUsage, CategoryConfig)", err)
	}
	afterBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("Open modified future-version database bytes on Fail-Closed rejection")
	}
}

func TestPruneUsageProtectsActiveBudgetAndQuotaWindows(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "usage.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	// Disabled (0) is a safe no-op; 1..34 and negative are rejected.
	res, err := st.PruneUsage(store.PruneOptions{RetentionDays: 0})
	if err != nil || !res.Disabled || res.DeletedRows != 0 {
		t.Fatalf("PruneUsage(0) = (%+v, %v), want Disabled no-op", res, err)
	}
	for _, bad := range []int{-1, 1, 34} {
		if _, err := st.PruneUsage(store.PruneOptions{RetentionDays: bad}); err == nil || foundation.ExitCode(err) != foundation.ExitUsage {
			t.Fatalf("PruneUsage(%d) err=%v, want ExitUsage", bad, err)
		}
	}

	ck, _, err := st.CreateClientKey(store.CreateKeyInput{Name: "alice", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 3, 31, 12, 0, 0, 0, time.UTC)
	st.RecordUsageAsync(store.UsageRecord{Timestamp: now.AddDate(0, 0, -120).Unix(), ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 1000, OutputTokens: 200, CostUSD: 1.50})
	st.RecordUsageAsync(store.UsageRecord{Timestamp: now.AddDate(0, 0, -40).Unix(), ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 300, OutputTokens: 50, CostUSD: 0.40})
	st.RecordUsageAsync(store.UsageRecord{Timestamp: now.AddDate(0, 0, -5).Unix(), ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 100, OutputTokens: 25, CostUSD: 0.10})
	st.RecordUsageAsync(store.UsageRecord{Timestamp: now.AddDate(0, 0, -120).Unix(), ClientKeyID: "local", Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 500, CostUSD: 0.50})
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}

	// DryRun reports exact counts without deleting anything.
	dry, err := st.PruneUsage(store.PruneOptions{RetentionDays: 90, Now: now, DryRun: true})
	if err != nil || !dry.DryRun || dry.DeletedRows != 2 || dry.ArchivedKeys != 1 || dry.ArchivedTokens != 1200 {
		t.Fatalf("DryRun = (%+v, %v), want DeletedRows=2 ArchivedKeys=1 ArchivedTokens=1200", dry, err)
	}

	// Actual prune archives client key lifetime totals and keeps 40d & 5d rows.
	pruned, err := st.PruneUsage(store.PruneOptions{RetentionDays: 90, Now: now})
	if err != nil || pruned.DeletedRows != 2 || pruned.ArchivedKeys != 1 || pruned.ArchivedTokens != 1200 || math.Abs(pruned.ArchivedUSD-1.50) > 1e-9 {
		t.Fatalf("PruneUsage = (%+v, %v)", pruned, err)
	}

	wt, err := st.KeyWindowTotals(ck.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if wt.Total.Tokens != 1675 || math.Abs(wt.Total.USD-2.00) > 1e-9 {
		t.Fatalf("lifetime total after prune = %+v, want tokens=1675 usd=2.00", wt.Total)
	}
	if wt.Month.Tokens != 125 || wt.Week.Tokens != 125 {
		t.Fatalf("active windows altered: month=%+v week=%+v", wt.Month, wt.Week)
	}
	// Non-client_keys ID ("local") must still work cleanly with single-SQL KeyWindowTotals.
	localWT, err := st.KeyWindowTotals("local", now)
	if err != nil || localWT.Total.Tokens != 0 {
		t.Fatalf("local KeyWindowTotals = (%+v, %v), want 0 tokens no error", localWT, err)
	}
}

func TestPruneUsageAtomicRollbackAndIdempotency(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "rollback.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ck, _, err := st.CreateClientKey(store.CreateKeyInput{Name: "bob", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	st.RecordUsageAsync(store.UsageRecord{Timestamp: now.AddDate(0, 0, -100).Unix(), ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 500, CostUSD: 0.75})
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}

	// Inject a trigger that aborts DELETE on usage_events to verify archived totals roll back atomically.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.Exec(`CREATE TRIGGER fail_delete BEFORE DELETE ON usage_events BEGIN SELECT RAISE(ABORT, 'injected delete failure'); END;`); err != nil {
		t.Fatal(err)
	}
	_ = rawDB.Close()

	if _, err := st.PruneUsage(store.PruneOptions{RetentionDays: 90, Now: now}); err == nil {
		t.Fatalf("expected injected delete failure to fail PruneUsage")
	}
	wt, err := st.KeyWindowTotals(ck.ID, now)
	if err != nil || wt.Total.Tokens != 500 || math.Abs(wt.Total.USD-0.75) > 1e-9 {
		t.Fatalf("totals corrupted after rollback: %+v (%v)", wt, err)
	}

	// Remove trigger, prune twice: second call must be a zero-op without double counting.
	rawDB, _ = sql.Open("sqlite", dbPath)
	_, _ = rawDB.Exec(`DROP TRIGGER fail_delete`)
	_ = rawDB.Close()

	first, err := st.PruneUsage(store.PruneOptions{RetentionDays: 90, Now: now})
	if err != nil || first.DeletedRows != 1 {
		t.Fatalf("first prune = (%+v, %v), want 1 deleted", first, err)
	}
	second, err := st.PruneUsage(store.PruneOptions{RetentionDays: 90, Now: now})
	if err != nil || second.DeletedRows != 0 || second.ArchivedTokens != 0 {
		t.Fatalf("second prune = (%+v, %v), want idempotent no-op", second, err)
	}
	wt, err = st.KeyWindowTotals(ck.ID, now)
	if err != nil || wt.Total.Tokens != 500 || math.Abs(wt.Total.USD-0.75) > 1e-9 {
		t.Fatalf("totals drifted after idempotent prune: %+v (%v)", wt, err)
	}
}

func TestKeyWindowTotalsSnapshotConsistencyUnderConcurrentPrune(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "snap.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ck, _, err := st.CreateClientKey(store.CreateKeyInput{Name: "carol", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	for i := range 50 {
		st.RecordUsageAsync(store.UsageRecord{
			Timestamp:   now.AddDate(0, 0, -(100 + i)).Unix(),
			ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 100, CostUSD: 0.02,
		})
	}
	if err := st.Flush(); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	stop := make(chan struct{})
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					wt, err := st.KeyWindowTotals(ck.ID, now)
					if err != nil {
						errCh <- err
						return
					}
					if wt.Total.Tokens != 5000 {
						errCh <- foundation.NewError(foundation.ExitInternal, foundation.CategoryInternal, "snapshot tear detected")
						return
					}
				}
			}
		}()
	}

	for days := 140; days >= 90; days -= 5 {
		if _, err := st.PruneUsage(store.PruneOptions{RetentionDays: days, Now: now}); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("PruneUsage(%d) failed: %v", days, err)
		}
	}
	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent KeyWindowTotals failed: %v", err)
	}
}

func TestPruneUsageCrossConnectionConcurrency(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "cross.db")
	daemonStore, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = daemonStore.Close() }()
	cliStore, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cliStore.Close() }()

	ck, _, err := daemonStore.CreateClientKey(store.CreateKeyInput{Name: "dave", Role: "user"})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	for i := range 30 {
		daemonStore.RecordUsageAsync(store.UsageRecord{
			Timestamp: now.AddDate(0, 0, -(95 + i)).Unix(), ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 10, CostUSD: 0.01,
		})
	}
	if err := daemonStore.Flush(); err != nil {
		t.Fatal(err)
	}

	// Daemon writes recent records concurrently while CLI prunes old records on a separate connection.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range 20 {
			daemonStore.RecordUsageAsync(store.UsageRecord{
				Timestamp: now.Unix(), ClientKeyID: ck.ID, Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 5, CostUSD: 0.005,
			})
			_ = daemonStore.Flush()
		}
	}()

	if _, err := cliStore.PruneUsage(store.PruneOptions{RetentionDays: 90, Now: now}); err != nil {
		t.Fatalf("cross-connection CLI PruneUsage failed (SQLITE_BUSY_SNAPSHOT?): %v", err)
	}
	wg.Wait()
	if err := daemonStore.Flush(); err != nil {
		t.Fatal(err)
	}

	wt, err := daemonStore.KeyWindowTotals(ck.ID, now)
	if err != nil {
		t.Fatal(err)
	}
	if wt.Total.Tokens != 400 || math.Abs(wt.Total.USD-0.40) > 1e-9 {
		t.Fatalf("cross-connection totals = %+v, want tokens=400 usd=0.40", wt.Total)
	}
}
