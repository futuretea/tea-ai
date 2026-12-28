//go:build windows

package paths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

// FileLock holds an exclusive Windows kernel file lock via LockFileEx.
type FileLock struct {
	mu   sync.Mutex
	file *os.File
}

// AcquireFileLock opens path (refusing reparse points) and acquires an exclusive
// kernel lock. When nonBlocking is true and the lock is held, returns ErrLockHeld.
func AcquireFileLock(path string, nonBlocking bool) (*FileLock, error) {
	clean := filepath.Clean(path)
	if err := EnsurePrivateDir(filepath.Dir(clean)); err != nil {
		return nil, err
	}
	if err := RefuseSymlink(clean); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", clean, err)
	}
	flags := uint32(windows.LOCKFILE_EXCLUSIVE_LOCK)
	if nonBlocking {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	var ol windows.Overlapped
	if err := windows.LockFileEx(windows.Handle(f.Fd()), flags, 0, 1, 0, &ol); err != nil {
		_ = f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, fmt.Errorf("%w: %s", ErrLockHeld, clean)
		}
		return nil, fmt.Errorf("LockFileEx %s: %w", clean, err)
	}
	return &FileLock{file: f}, nil
}

// Unlock releases the lock and closes the file handle (idempotent).
func (l *FileLock) Unlock() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	f := l.file
	l.file = nil
	var ol windows.Overlapped
	unlockErr := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, &ol)
	closeErr := f.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}
