//go:build unix

package paths

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// FileLock holds an exclusive advisory kernel file lock.
type FileLock struct {
	mu   sync.Mutex
	file *os.File
}

// AcquireFileLock opens path (refusing symlinks) and acquires an exclusive
// kernel lock. When nonBlocking is true and the lock is already held, it returns
// ErrLockHeld immediately.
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
	how := unix.LOCK_EX
	if nonBlocking {
		how |= unix.LOCK_NB
	}
	if err := unix.Flock(int(f.Fd()), how); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, fmt.Errorf("%w: %s", ErrLockHeld, clean)
		}
		return nil, fmt.Errorf("flock %s: %w", clean, err)
	}
	return &FileLock{file: f}, nil
}

// Unlock releases the lock and closes the file descriptor (idempotent).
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
	unlockErr := unix.Flock(int(f.Fd()), unix.LOCK_UN)
	closeErr := f.Close()
	if unlockErr != nil {
		return unlockErr
	}
	return closeErr
}
