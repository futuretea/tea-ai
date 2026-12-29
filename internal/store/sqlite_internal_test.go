package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSQLiteDSNFormatsWindowsAndRelativePathsWithoutAuthority(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		prefix string
	}{
		{name: "unix absolute", input: "/var/lib/tea-ai/usage.db", prefix: "file:/var/lib/tea-ai/usage.db?"},
		{name: "relative dot dir", input: ".tea-ai/usage.db", prefix: "file:.tea-ai/usage.db?"},
		{name: "windows drive", input: "C:/Users/Alice/usage.db", prefix: "file:C:/Users/Alice/usage.db?"},
		{name: "hash and space", input: "/tmp/a #1/usage.db", prefix: "file:/tmp/a%20%231/usage.db?"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sqliteDSN(tc.input)
			if strings.HasPrefix(got, "file://") {
				t.Fatalf("sqliteDSN(%q) = %q must not emit file:// authority", tc.input, got)
			}
			if !strings.HasPrefix(got, tc.prefix) {
				t.Fatalf("sqliteDSN(%q) = %q, want prefix %q", tc.input, got, tc.prefix)
			}
		})
	}
}

func TestStoreOpenRelativePathSucceeds(t *testing.T) {
	base := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	relPath := filepath.Join(".tea-ai", "usage.db")
	st, err := Open(relPath)
	if err != nil {
		t.Fatalf("Open(%q) failed: %v", relPath, err)
	}
	st.RecordUsageAsync(UsageRecord{
		Timestamp: time.Now().UTC().Unix(),
		Provider:  "openai",
		Model:     "gpt-5",
		StatusCode: 200,
	})
	if err := st.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestStoreWriterFailureIncrementsDroppedAndCloseReturnsError(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "usage.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate fatal write failure on usage_events table.
	if _, err := st.db.Exec(`DROP TABLE usage_events`); err != nil {
		t.Fatal(err)
	}
	st.RecordUsageAsync(UsageRecord{Provider: "openai", Model: "gpt-5", StatusCode: 200})
	st.RecordUsageAsync(UsageRecord{Provider: "openai", Model: "gpt-5", StatusCode: 200})
	if err := st.Flush(); err == nil {
		t.Fatalf("expected Flush error after dropping usage_events")
	}
	if got := st.DroppedUsageCount(); got != 2 {
		t.Fatalf("DroppedUsageCount after failed Flush = %d, want 2", got)
	}

	// Enqueue one more before Close so Close() must surface final flush failure.
	st.RecordUsageAsync(UsageRecord{Provider: "openai", Model: "gpt-5", StatusCode: 200})
	if err := st.Close(); err == nil {
		t.Fatalf("expected Close() to return final flush error")
	}
	if got := st.DroppedUsageCount(); got != 3 {
		t.Fatalf("DroppedUsageCount after failed Close = %d, want 3", got)
	}
}
