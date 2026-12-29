package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/futuretea/tea-ai/internal/foundation"
)

const CurrentSchemaVersion = 2

// migrateSchema brings usage.db to CurrentSchemaVersion using PRAGMA user_version.
// Future versions fail closed BEFORE enabling WAL so foreign/newer files stay
// byte-identical on disk; current-version WAL databases take a zero-write-lock path.
func migrateSchema(db *sql.DB) error {
	ctx := context.Background()
	ver, err := readUserVersion(ctx, db)
	if err != nil {
		return err
	}
	if ver > CurrentSchemaVersion {
		return futureSchemaVersionError(ver)
	}
	if err := ensureWALMode(ctx, db); err != nil {
		return err
	}
	if ver == CurrentSchemaVersion {
		return nil
	}
	return runSchemaUpgradeTx(ctx, db)
}

func ensureWALMode(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		return err
	}
	if strings.EqualFold(strings.TrimSpace(mode), "wal") {
		return nil
	}
	_, err := db.ExecContext(ctx, `PRAGMA journal_mode=WAL`)
	return err
}

func runSchemaUpgradeTx(ctx context.Context, db *sql.DB) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(ctx, `ROLLBACK`)
		}
	}()

	if err := applyPendingMigrations(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

func applyPendingMigrations(ctx context.Context, conn *sql.Conn) error {
	ver, err := readUserVersionConn(ctx, conn)
	if err != nil {
		return err
	}
	if ver > CurrentSchemaVersion {
		return futureSchemaVersionError(ver)
	}
	if ver < 1 {
		if err := applySchemaV1(ctx, conn); err != nil {
			return err
		}
	}
	if ver < 2 {
		return applySchemaV2(ctx, conn)
	}
	return nil
}

func futureSchemaVersionError(ver int) error {
	return foundation.NewError(
		foundation.ExitUsage,
		foundation.CategoryConfig,
		fmt.Sprintf("usage.db schema version %d is newer than supported version %d (upgrade tea-ai)", ver, CurrentSchemaVersion),
	)
}

func readUserVersion(ctx context.Context, db *sql.DB) (int, error) {
	var ver int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil {
		return 0, err
	}
	return ver, nil
}

func readUserVersionConn(ctx context.Context, conn *sql.Conn) (int, error) {
	var ver int
	if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&ver); err != nil {
		return 0, err
	}
	return ver, nil
}

func applySchemaV1(ctx context.Context, conn *sql.Conn) error {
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
		`PRAGMA user_version = 1;`,
	}
	for _, stmt := range stmts {
		if _, err := conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func applySchemaV2(ctx context.Context, conn *sql.Conn) error {
	cols, err := tableColumns(ctx, conn, "client_keys")
	if err != nil {
		return err
	}
	if !cols["archived_tokens"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE client_keys ADD COLUMN archived_tokens INTEGER NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	if !cols["archived_usd"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE client_keys ADD COLUMN archived_usd REAL NOT NULL DEFAULT 0`); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, `PRAGMA user_version = 2`)
	return err
}

func tableColumns(ctx context.Context, conn *sql.Conn, table string) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}
