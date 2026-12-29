package store_test

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/store"
)

func TestStoreWALPermissionsAsyncBatchAndShutdownFlush(t *testing.T) {
	baseline := runtime.NumGoroutine()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "usage.db")

	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(dbPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("usage.db perm = %v (err=%v), want 0600", info.Mode().Perm(), err)
		}
	}

	now := time.Now().UTC().Unix()
	for i := range 80 {
		ok := st.RecordUsageAsync(store.UsageRecord{
			Timestamp:    now + int64(i),
			ClientKeyID:  "key_a",
			Provider:     "openai",
			KeyID:        "default",
			Model:        "gpt-5",
			Protocol:     "openai-chat",
			StatusCode:   200,
			InputTokens:  100,
			OutputTokens: 25,
			CostUSD:      0.01,
			DurationMs:   120,
			Streamed:     true,
		})
		if !ok {
			t.Fatalf("RecordUsageAsync dropped record %d", i)
		}
	}
	if err := st.Flush(); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}

	rep, err := st.QueryUsage(store.UsageQuery{Range: "24h", ClientKeyID: "key_a", Limit: 30})
	if err != nil {
		t.Fatalf("QueryUsage failed: %v", err)
	}
	if rep.Summary.Requests != 80 || rep.Summary.InputTokens != 8000 || rep.Summary.OutputTokens != 2000 {
		t.Fatalf("unexpected summary: %+v", rep.Summary)
	}
	if len(rep.Records) != 30 || rep.NextCursor == 0 {
		t.Fatalf("pagination mismatch: len=%d next=%d", len(rep.Records), rep.NextCursor)
	}
	page2, err := st.QueryUsage(store.UsageQuery{Range: "24h", ClientKeyID: "key_a", Cursor: rep.NextCursor, Limit: 30})
	if err != nil || len(page2.Records) != 30 {
		t.Fatalf("page2 failed: err=%v len=%d", err, len(page2.Records))
	}

	// Enqueue one more right before Close to verify shutdown drains everything cleanly.
	st.RecordUsageAsync(store.UsageRecord{
		Timestamp: now + 999, ClientKeyID: "key_a", Provider: "openai", Model: "gpt-5", StatusCode: 200, InputTokens: 10, CostUSD: 0.005,
	})
	if err := st.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}

	// Re-open and verify the 81st event survived Close flush.
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st2.Close() }()
	wt, err := st2.KeyWindowTotals("key_a", time.Now().UTC())
	if err != nil || wt.Total.Tokens != 10010 {
		t.Fatalf("KeyWindowTotals after reopen = (%+v, %v), want 10010 tokens", wt, err)
	}
}

func TestStoreClientKeysHashOnlyAndLimits(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "keys.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	ck, rawSecret, err := st.CreateClientKey(store.CreateKeyInput{
		Name:          "teammate-alice",
		Role:          "user",
		AllowedModels: []string{"group/*", "openai/gpt-5"},
		ModelAliases:  map[string]string{"fast": "group/daily"},
		Limits:        store.KeyLimits{MaxConcurrency: 2, DayTokens: 50000, DayUSD: 5.0},
	})
	if err != nil {
		t.Fatalf("CreateClientKey failed: %v", err)
	}
	if !strings.HasPrefix(rawSecret, store.ClientKeyPrefix) {
		t.Fatalf("unexpected raw secret prefix: %q", rawSecret)
	}

	// Raw secret MUST NOT appear verbatim in the SQLite file on disk.
	rawDB, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawDB), rawSecret) {
		t.Fatalf("plaintext client secret persisted in SQLite file!")
	}

	found, err := st.LookupClientKeyBySecret(rawSecret)
	if err != nil || found == nil || found.ID != ck.ID || found.Limits.DayTokens != 50000 {
		t.Fatalf("LookupClientKeyBySecret = (%+v, %v)", found, err)
	}
	if err := st.UpdateClientKeyLimits(ck.ID, store.KeyLimits{DayTokens: 1000}); err != nil {
		t.Fatal(err)
	}
	if err := st.RevokeClientKey(ck.ID); err != nil {
		t.Fatal(err)
	}
	revoked, err := st.LookupClientKeyBySecret(rawSecret)
	if err != nil || revoked != nil {
		t.Fatalf("revoked key still authenticated: (%+v, %v)", revoked, err)
	}

	// P1-5: reject NaN and Inf USD caps.
	if _, _, err := st.CreateClientKey(store.CreateKeyInput{
		Name: "nan-key", Limits: store.KeyLimits{DayUSD: math.NaN()},
	}); err == nil {
		t.Fatalf("expected error for NaN DayUSD")
	}
	if err := st.UpdateClientKeyLimits(ck.ID, store.KeyLimits{TotalUSD: math.Inf(1)}); err == nil {
		t.Fatalf("expected error for +Inf TotalUSD")
	}
}

func TestStoreOpenHandlesHashPathAndRefusesWalSymlink(t *testing.T) {
	// P2-1: URL-escaped file URI must handle '#' cleanly in home directory path.
	hashDir := filepath.Join(t.TempDir(), "home#1")
	st, err := store.Open(filepath.Join(hashDir, "usage.db"))
	if err != nil {
		t.Fatalf("Open with '#' in path failed: %v", err)
	}
	_ = st.Close()

	// P1-6: symlink on -wal companion file must fail closed with ExitSecurity.
	if runtime.GOOS != "windows" {
		symDir := t.TempDir()
		target := filepath.Join(symDir, "target.txt")
		if err := os.WriteFile(target, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		dbPath := filepath.Join(symDir, "usage.db")
		if err := os.Symlink(target, dbPath+"-wal"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Open(dbPath); err == nil || foundation.ExitCode(err) != foundation.ExitSecurity {
			t.Fatalf("expected ExitSecurity on symlink -wal, got %v", err)
		}
	}
}

func TestKeyWindowTotalsFlushesAsyncQueue(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "usage.db"))
	if err != nil {
		t.Fatalf("store.Open failed: %v", err)
	}
	defer func() { _ = st.Close() }()

	ck, _, err := st.CreateClientKey(store.CreateKeyInput{
		Name: "async-totals-user",
		Role: "user",
	})
	if err != nil {
		t.Fatalf("CreateClientKey failed: %v", err)
	}

	now := time.Now().UTC()
	ok := st.RecordUsageAsync(store.UsageRecord{
		Timestamp:    now.Unix(),
		ClientKeyID:  ck.ID,
		Provider:     "openai",
		KeyID:        "default",
		Model:        "gpt-5",
		Protocol:     "openai-chat",
		StatusCode:   200,
		InputTokens:  120,
		OutputTokens: 30,
		CostUSD:      0.042,
		DurationMs:   50,
	})
	if !ok {
		t.Fatalf("RecordUsageAsync dropped record")
	}

	// Call KeyWindowTotals immediately without manual st.Flush().
	wt, err := st.KeyWindowTotals(ck.ID, now)
	if err != nil {
		t.Fatalf("KeyWindowTotals failed: %v", err)
	}
	if wt.Day.Tokens != 150 || math.Abs(wt.Total.USD-0.042) > 1e-9 {
		t.Fatalf("KeyWindowTotals missed queued async record: got day.tokens=%d total.usd=%.6f, want day.tokens=150 total.usd=0.042", wt.Day.Tokens, wt.Total.USD)
	}
}
