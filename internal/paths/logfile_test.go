package paths_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/futuretea/tea-ai/internal/paths"
)

func TestRollingLogFileRotationHardensPermAndRefusesSymlinks(t *testing.T) {
	dir := t.TempDir()
	logPath := paths.LogPath(dir)

	// Pre-create with overly broad permissions to verify Open tightens to 0600.
	if err := os.WriteFile(logPath, []byte("seed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	rf, err := paths.OpenRollingLogFile(logPath, 64, 2)
	if err != nil {
		t.Fatalf("OpenRollingLogFile failed: %v", err)
	}
	defer func() { _ = rf.Close() }()

	if runtime.GOOS != "windows" {
		info, err := os.Stat(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("initial log perm = %o, want 0600", info.Mode().Perm())
		}
	}

	// Write enough lines to trigger multiple rotations with 2 backups.
	for i := range 8 {
		if _, err := fmt.Fprintf(rf, "line-%02d-abcdefghijklmnopqrstuvwxyz\n", i); err != nil {
			t.Fatalf("Write %d failed: %v", i, err)
		}
	}
	if err := rf.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if err := rf.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
	if _, err := rf.Write([]byte("after-close\n")); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("Write after Close = %v, want os.ErrClosed", err)
	}

	for _, p := range []string{logPath, logPath + ".1", logPath + ".2"} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("expected rotated file %s: %v", p, err)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
			t.Fatalf("%s perm = %o, want 0600", p, info.Mode().Perm())
		}
	}
	if _, err := os.Stat(logPath + ".3"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected .3 backup to be trimmed, got err=%v", err)
	}
}

func TestRollingLogFileRefusesSymlinkDuringRotationAndPreservesActiveHandle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	dir := t.TempDir()
	logPath := paths.LogPath(dir)
	rf, err := paths.OpenRollingLogFile(logPath, 32, 2)
	if err != nil {
		t.Fatalf("OpenRollingLogFile failed: %v", err)
	}
	defer func() { _ = rf.Close() }()

	if _, err := rf.Write([]byte("01234567890123456789\n")); err != nil {
		t.Fatalf("initial write failed: %v", err)
	}

	// Plant a symlink at .1 before triggering rotation.
	decoy := filepath.Join(dir, "decoy.txt")
	if err := os.WriteFile(decoy, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(decoy, logPath+".1"); err != nil {
		t.Fatal(err)
	}

	// Triggering rotation must fail with ErrSymlink without modifying decoy or leaving handle nil.
	if _, err := rf.Write([]byte("01234567890123456789\n")); !errors.Is(err, paths.ErrSymlink) {
		t.Fatalf("Write triggering symlink rotation = %v, want ErrSymlink", err)
	}
	decoyData, _ := os.ReadFile(decoy)
	if string(decoyData) != "untouched" {
		t.Fatalf("decoy modified through symlink: %q", string(decoyData))
	}

	// Remove symlink and verify the handle is still alive and can write/rotate cleanly.
	if err := os.Remove(logPath + ".1"); err != nil {
		t.Fatal(err)
	}
	if _, err := rf.Write([]byte("recovered-line-0123456789\n")); err != nil {
		t.Fatalf("Write after removing symlink failed (handle lost?): %v", err)
	}
}

func TestRollingLogFileConcurrentWritesAndReadLogTail(t *testing.T) {
	dir := t.TempDir()
	logPath := paths.LogPath(dir)

	// Missing file returns exists=false with nil error.
	lines, exists, err := paths.ReadLogTail(logPath, 10, 4096)
	if err != nil || exists || len(lines) != 0 {
		t.Fatalf("ReadLogTail missing = (%v, %v, %v), want (nil, false, nil)", lines, exists, err)
	}

	rf, err := paths.OpenRollingLogFile(logPath, 4096, 2)
	if err != nil {
		t.Fatalf("OpenRollingLogFile failed: %v", err)
	}
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 20 {
				_, _ = fmt.Fprintf(rf, "g=%d i=%d\n", id, i)
			}
		}(g)
	}
	wg.Wait()
	_ = rf.Close()

	tail, exists, err := paths.ReadLogTail(logPath, 5, 4096)
	if err != nil || !exists || len(tail) != 5 {
		t.Fatalf("ReadLogTail = (len=%d, exists=%v, err=%v), want len=5 exists=true", len(tail), exists, err)
	}
}

func TestAppendPrivateLogLineEnforces0600AndRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	logPath := paths.LogPath(dir)

	if err := paths.AppendPrivateLogLine(logPath, []byte(`{"msg":"boot error"}`)); err != nil {
		t.Fatalf("AppendPrivateLogLine failed: %v", err)
	}
	raw, err := os.ReadFile(logPath)
	if err != nil || !strings.HasSuffix(string(raw), "\n") || !strings.Contains(string(raw), "boot error") {
		t.Fatalf("unexpected log content: %q (err=%v)", string(raw), err)
	}
	if runtime.GOOS != "windows" {
		info, _ := os.Stat(logPath)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("perm = %o, want 0600", info.Mode().Perm())
		}
		link := filepath.Join(dir, "link.log")
		if err := os.Symlink(logPath, link); err == nil {
			if err := paths.AppendPrivateLogLine(link, []byte("x")); !errors.Is(err, paths.ErrSymlink) {
				t.Fatalf("AppendPrivateLogLine on symlink = %v, want ErrSymlink", err)
			}
			if _, _, err := paths.ReadLogTail(link, 5, 1024); !errors.Is(err, paths.ErrSymlink) {
				t.Fatalf("ReadLogTail on symlink = %v, want ErrSymlink", err)
			}
		}
	}
}
