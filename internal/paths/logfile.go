package paths

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

const (
	DefaultLogMaxBytes     int64 = 10 << 20 // 10 MiB per file
	DefaultLogMaxBackups         = 3        // daemon.log.1 .. daemon.log.3
	DefaultLogTailMaxBytes int64 = 256 << 10
	MaxLogTailLines              = 2000
)

// LogPath returns the canonical daemon.log path under homeDir.
func LogPath(home string) string {
	return filepath.Join(home, "daemon.log")
}

// RollingLogFile is the single-writer private 0600 rotating log file gate.
type RollingLogFile struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	size       int64
	closed     bool
}

// OpenRollingLogFile enforces private dir, anti-symlink, and 0600 mode on path.
func OpenRollingLogFile(path string, maxBytes int64, maxBackups int) (*RollingLogFile, error) {
	clean := filepath.Clean(path)
	if clean == "" || clean == "." {
		return nil, errors.New("log path must not be empty")
	}
	if maxBytes <= 0 {
		maxBytes = DefaultLogMaxBytes
	}
	if maxBackups < 0 {
		maxBackups = DefaultLogMaxBackups
	}
	f, size, err := openPrivateAppendFile(clean)
	if err != nil {
		return nil, err
	}
	return &RollingLogFile{
		path:       clean,
		maxBytes:   maxBytes,
		maxBackups: maxBackups,
		file:       f,
		size:       size,
	}, nil
}

func openPrivateAppendFile(clean string) (*os.File, int64, error) {
	if err := EnsurePrivateDir(filepath.Dir(clean)); err != nil {
		return nil, 0, err
	}
	if err := RefuseSymlink(clean); err != nil {
		return nil, 0, err
	}
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, 0, fmt.Errorf("open log file %s: %w", clean, err)
	}
	if err := hardenFilePerm(clean, 0o600); err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, fmt.Errorf("stat log file %s: %w", clean, err)
	}
	if info.IsDir() || isReparsePoint(info) {
		_ = f.Close()
		return nil, 0, fmt.Errorf("%w: %s", ErrSymlink, clean)
	}
	return f, info.Size(), nil
}

// Write appends p to the log file, rotating when maxBytes would be exceeded.
func (r *RollingLogFile) Write(p []byte) (int, error) {
	if r == nil {
		return 0, os.ErrClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, os.ErrClosed
	}
	if r.file == nil {
		f, size, err := openPrivateAppendFile(r.path)
		if err != nil {
			return 0, err
		}
		r.file, r.size = f, size
	}
	if r.maxBytes > 0 && r.size > 0 && r.size+int64(len(p)) > r.maxBytes {
		if err := r.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := r.file.Write(p)
	r.size += int64(n)
	return n, err
}

func (r *RollingLogFile) rotateLocked() error {
	// Pre-check target and all backup slots for symlinks BEFORE closing the active handle.
	if err := r.preflightRotationSymlinks(); err != nil {
		return err
	}
	if err := r.file.Close(); err != nil {
		return fmt.Errorf("close log file for rotation: %w", err)
	}
	r.file = nil

	rotErr := r.shiftBackupsLocked()
	f, size, openErr := openPrivateAppendFile(r.path)
	if openErr != nil {
		return errors.Join(rotErr, openErr)
	}
	r.file = f
	r.size = size
	return rotErr
}

func (r *RollingLogFile) preflightRotationSymlinks() error {
	if err := RefuseSymlink(filepath.Dir(r.path)); err != nil {
		return err
	}
	if err := RefuseSymlink(r.path); err != nil {
		return err
	}
	for i := 1; i <= r.maxBackups; i++ {
		if err := RefuseSymlink(fmt.Sprintf("%s.%d", r.path, i)); err != nil {
			return err
		}
	}
	return nil
}

func (r *RollingLogFile) shiftBackupsLocked() error {
	if r.maxBackups == 0 {
		return removeIfPresent(r.path)
	}
	if err := removeIfPresent(fmt.Sprintf("%s.%d", r.path, r.maxBackups)); err != nil {
		return err
	}
	for i := r.maxBackups - 1; i >= 1; i-- {
		src := fmt.Sprintf("%s.%d", r.path, i)
		dst := fmt.Sprintf("%s.%d", r.path, i+1)
		if err := moveIfPresent(src, dst); err != nil {
			return err
		}
	}
	dst := fmt.Sprintf("%s.1", r.path)
	if err := moveIfPresent(r.path, dst); err != nil {
		return err
	}
	return nil
}

func removeIfPresent(p string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func moveIfPresent(src, dst string) error {
	if _, err := os.Lstat(src); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := atomicReplaceFile(src, dst); err != nil {
		return fmt.Errorf("rotate %s to %s: %w", src, dst, err)
	}
	_ = hardenFilePerm(dst, 0o600)
	return nil
}

// Close idempotently closes the log file handle.
func (r *RollingLogFile) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if r.file == nil {
		return nil
	}
	err := r.file.Close()
	r.file = nil
	return err
}

// AppendPrivateLogLine writes a single newline-terminated record to a private
// 0600 log file and closes it immediately without holding a persistent handle
// or triggering rotation. Used for pre-lock startup failures and panic fallbacks.
func AppendPrivateLogLine(path string, line []byte) error {
	clean := filepath.Clean(path)
	if clean == "" || clean == "." {
		return errors.New("log path must not be empty")
	}
	f, _, err := openPrivateAppendFile(clean)
	if err != nil {
		return err
	}
	payload := line
	if len(payload) == 0 || payload[len(payload)-1] != '\n' {
		payload = append(append([]byte(nil), payload...), '\n')
	}
	_, writeErr := f.Write(payload)
	closeErr := f.Close()
	return errors.Join(writeErr, closeErr)
}

// ReadLogTail reads at most maxLines trailing lines within maxBytes from path
// without acquiring daemon.lock, refusing symlinks.
func ReadLogTail(path string, maxLines int, maxBytes int64) ([]string, bool, error) {
	f, info, exists, err := openLogReadOnly(filepath.Clean(path))
	if err != nil || !exists {
		return nil, exists, err
	}
	defer func() { _ = f.Close() }()

	maxLines, maxBytes = normalizeTailBounds(maxLines, maxBytes)
	raw, truncated, err := readBoundedTailBytes(f, info.Size(), maxBytes)
	if err != nil {
		return nil, true, err
	}
	return splitTailLines(raw, truncated, maxLines), true, nil
}

func openLogReadOnly(clean string) (*os.File, os.FileInfo, bool, error) {
	if err := RefuseSymlink(clean); err != nil {
		return nil, nil, false, err
	}
	f, err := os.Open(clean)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, false, nil
		}
		return nil, nil, false, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, false, err
	}
	if info.IsDir() || isReparsePoint(info) {
		_ = f.Close()
		return nil, nil, false, fmt.Errorf("%w: %s", ErrSymlink, clean)
	}
	return f, info, true, nil
}

func normalizeTailBounds(maxLines int, maxBytes int64) (int, int64) {
	if maxBytes <= 0 {
		maxBytes = DefaultLogTailMaxBytes
	}
	if maxLines <= 0 {
		maxLines = 50
	}
	if maxLines > MaxLogTailLines {
		maxLines = MaxLogTailLines
	}
	return maxLines, maxBytes
}

func readBoundedTailBytes(f *os.File, size, maxBytes int64) ([]byte, bool, error) {
	truncated := false
	if size > maxBytes {
		if _, err := f.Seek(size-maxBytes, io.SeekStart); err != nil {
			return nil, false, err
		}
		truncated = true
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes))
	return raw, truncated, err
}

func splitTailLines(raw []byte, truncated bool, maxLines int) []string {
	if truncated {
		if idx := bytes.IndexByte(raw, '\n'); idx >= 0 {
			raw = raw[idx+1:]
		}
	}
	raw = bytes.TrimRight(raw, "\r\n")
	if len(raw) == 0 {
		return []string{}
	}
	parts := bytes.Split(raw, []byte{'\n'})
	if len(parts) > maxLines {
		parts = parts[len(parts)-maxLines:]
	}
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		out = append(out, string(bytes.TrimRight(p, "\r")))
	}
	return out
}
