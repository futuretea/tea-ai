package daemon

import (
	"bytes"
	"crypto/sha256"
	"os"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	defaultWatchPoll     = 500 * time.Millisecond
	defaultWatchDebounce = 150 * time.Millisecond
)

// ConfigWatcher monitors a single config.yaml path without external watch
// dependencies (using os.Lstat + os.SameFile inode tracking, 150ms debounce,
// 0-byte truncation protection, and SHA-256 content dedup). Invalid reloads
// never overwrite the live Snapshot.
type ConfigWatcher struct {
	path         string
	pollInterval time.Duration
	debounce     time.Duration
	applyFn      func(*config.Config) error

	applyMu  sync.Mutex
	lastHash [32]byte
	hasHash  bool

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
}

type WatcherOptions struct {
	Path         string
	PollInterval time.Duration
	Debounce     time.Duration
	Apply        func(*config.Config) error
}

func StartConfigWatcher(opts WatcherOptions) *ConfigWatcher {
	poll := opts.PollInterval
	if poll <= 0 {
		poll = defaultWatchPoll
	}
	deb := opts.Debounce
	if deb <= 0 {
		deb = defaultWatchDebounce
	}
	w := &ConfigWatcher{
		path:         opts.Path,
		pollInterval: poll,
		debounce:     deb,
		applyFn:      opts.Apply,
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	w.seedInitialHash()
	go w.loop()
	return w
}

func (w *ConfigWatcher) seedInitialHash() {
	if err := paths.RefuseSymlink(w.path); err != nil {
		return
	}
	raw, err := os.ReadFile(w.path)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return
	}
	w.lastHash = sha256.Sum256(raw)
	w.hasHash = true
}

// Close stops the background watcher goroutine and waits for exit.
func (w *ConfigWatcher) Close() error {
	if w == nil {
		return nil
	}
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
	<-w.doneCh
	return nil
}

// ReloadNow reads, validates, and atomically applies config.yaml under applyMu.
// Returns (true, nil) if a new configuration became active, (false, nil) if
// unchanged (or transiently 0-byte when !force), and an error without modifying
// live state if validation or applyFn rejects the file.
func (w *ConfigWatcher) ReloadNow(force bool) (bool, error) {
	w.applyMu.Lock()
	defer w.applyMu.Unlock()

	raw, skip, err := w.readRaw(force)
	if err != nil || skip {
		return false, err
	}
	sum := sha256.Sum256(raw)
	if !force && w.hasHash && sum == w.lastHash {
		return false, nil
	}
	cfg, err := config.DecodeBytes(raw)
	if err != nil {
		return false, err
	}
	if w.applyFn != nil {
		if err := w.applyFn(cfg); err != nil {
			return false, err
		}
	}
	w.lastHash = sum
	w.hasHash = true
	return true, nil
}

// SaveRawCAS serializes an optimistic-concurrency config.yaml write and live
// runtime application under applyMu so concurrent PUTs and watcher reloads
// cannot apply snapshots out of order or trigger redundant reloads.
func (w *ConfigWatcher) SaveRawCAS(
	ifMatch string,
	rawYAML []byte,
	validateBeforeSave func(*config.Config) error,
	onApplied func(*config.Config),
) (string, error) {
	w.applyMu.Lock()
	defer w.applyMu.Unlock()

	next, newETag, err := config.SaveRawCAS(w.path, ifMatch, rawYAML, validateBeforeSave)
	if err != nil {
		return "", err
	}
	if onApplied != nil {
		onApplied(next)
	}
	normalized := append([]byte(nil), rawYAML...)
	if len(normalized) > 0 && normalized[len(normalized)-1] != '\n' {
		normalized = append(normalized, '\n')
	}
	w.lastHash = sha256.Sum256(normalized)
	w.hasHash = true
	return newETag, nil
}

func (w *ConfigWatcher) readRaw(force bool) ([]byte, bool, error) {
	if err := paths.RefuseSymlink(w.path); err != nil {
		return nil, false, foundation.NewError(foundation.ExitSecurity, foundation.CategorySecurity, err.Error()).WithCause(err)
	}
	raw, err := os.ReadFile(w.path)
	if err != nil {
		return nil, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, err.Error()).WithCause(err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		if !force {
			return nil, true, nil
		}
		return nil, false, foundation.NewError(foundation.ExitUsage, foundation.CategoryConfig, "config.yaml is empty")
	}
	return raw, false, nil
}

func (w *ConfigWatcher) loop() {
	defer close(w.doneCh)
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()

	lastInfo, _ := os.Lstat(w.path)
	var debTimer *time.Timer
	var debC <-chan time.Time
	defer func() {
		if debTimer != nil {
			debTimer.Stop()
		}
	}()

	for {
		select {
		case <-w.stopCh:
			return
		case <-ticker.C:
			info, err := os.Lstat(w.path)
			if err != nil {
				continue
			}
			if fileChanged(lastInfo, info) {
				lastInfo = info
				debTimer, debC = resetDebounce(debTimer, w.debounce)
			}
		case <-debC:
			debTimer = nil
			debC = nil
			_, _ = w.ReloadNow(false)
		}
	}
}

func fileChanged(prev, curr os.FileInfo) bool {
	if prev == nil {
		return true
	}
	if !os.SameFile(prev, curr) {
		return true
	}
	return !curr.ModTime().Equal(prev.ModTime()) || curr.Size() != prev.Size()
}

func resetDebounce(t *time.Timer, d time.Duration) (*time.Timer, <-chan time.Time) {
	if t != nil {
		t.Stop()
	}
	nt := time.NewTimer(d)
	return nt, nt.C
}
