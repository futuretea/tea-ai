package gateway

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/gateway/ratelimit"
	"github.com/futuretea/tea-ai/internal/paths"
)

const (
	defaultCooldownFlush = 5 * time.Second
	DefaultQueueTimeout  = ratelimit.DefaultQueueTimeout
)

// ErrUpstreamCapacity aliases ratelimit.ErrCapacity for gateway callers.
var ErrUpstreamCapacity = ratelimit.ErrCapacity

// CapacityLease aliases ratelimit.Lease for gateway callers.
type CapacityLease = ratelimit.Lease

// debouncedJSONFile coordinates debounced atomic 0600 JSON persistence for
// gateway operational state files (affinity.json, cooldowns.json) with clean
// shutdown flush and zero goroutine leaks.
type debouncedJSONFile struct {
	mu            sync.Mutex
	flushMu       sync.Mutex
	path          string
	flushInterval time.Duration
	closed        bool
	dirtyCh       chan struct{}
	stopCh        chan struct{}
	doneCh        chan struct{}
	closeErr      error
	flushFn       func() ([]byte, bool, error)
	restoreDirty  func()
}

func newDebouncedJSONFile(
	path string,
	flushInterval time.Duration,
	flushFn func() ([]byte, bool, error),
	restoreDirty func(),
) *debouncedJSONFile {
	f := &debouncedJSONFile{
		path:          path,
		flushInterval: flushInterval,
		dirtyCh:       make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		doneCh:        make(chan struct{}),
		flushFn:       flushFn,
		restoreDirty:  restoreDirty,
	}
	if path != "" {
		go f.loop()
	} else {
		close(f.doneCh)
	}
	return f
}

func (f *debouncedJSONFile) markDirty() {
	if f == nil || f.path == "" {
		return
	}
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return
	}
	select {
	case f.dirtyCh <- struct{}{}:
	default:
	}
}

func (f *debouncedJSONFile) loop() {
	defer close(f.doneCh)
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-f.stopCh:
			f.closeErr = f.Flush()
			return
		case <-f.dirtyCh:
			if timer == nil {
				timer = time.NewTimer(f.flushInterval)
				timerC = timer.C
			}
		case <-timerC:
			timer = nil
			timerC = nil
			_ = f.Flush()
		}
	}
}

func (f *debouncedJSONFile) Flush() error {
	if f == nil || f.path == "" {
		return nil
	}
	f.flushMu.Lock()
	defer f.flushMu.Unlock()

	raw, dirty, err := f.flushFn()
	if !dirty {
		return nil
	}
	if err == nil {
		err = paths.AtomicWriteFile(f.path, append(raw, '\n'), 0o600)
	}
	if err != nil {
		if f.restoreDirty != nil {
			f.restoreDirty()
		}
		return err
	}
	return nil
}

func (f *debouncedJSONFile) Close() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	close(f.stopCh)
	f.mu.Unlock()
	<-f.doneCh
	return f.closeErr
}

func readPrivateJSONFile(path string) ([]byte, bool) {
	if path == "" || paths.RefuseSymlink(path) != nil {
		return nil, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return raw, true
}

// Flush atomically persists active cooldown windows to disk with mode 0600.
func (c *CooldownTracker) Flush() error { return c.persister.Flush() }

// Close stops the persistence debounce loop and flushes pending cooldowns.
func (c *CooldownTracker) Close() error {
	if c == nil {
		return nil
	}
	return c.persister.Close()
}

func (c *CooldownTracker) loadFromDisk(path string) {
	raw, ok := readPrivateJSONFile(path)
	if !ok {
		return
	}
	var list []CooldownStatus
	if err := json.Unmarshal(raw, &list); err != nil {
		return
	}
	now := c.nowFn()
	for _, e := range list {
		if e.Provider == "" || e.KeyID == "" || !now.Before(e.Until) {
			continue
		}
		rec := &cooldownRecord{until: e.Until, backoffLevel: e.BackoffLevel, reason: e.Reason, disabled: e.Disabled}
		switch e.Scope {
		case "key":
			c.byKey[keyScopeKey(e.Provider, e.KeyID)] = rec
		case "model":
			if e.Model != "" {
				c.byModel[modelScopeKey(e.Provider, e.KeyID, e.Model)] = rec
			}
		}
	}
}

func (c *CooldownTracker) marshalDirty() ([]byte, bool, error) {
	c.mu.Lock()
	if !c.dirty {
		c.mu.Unlock()
		return nil, false, nil
	}
	list := c.snapshotLocked(c.nowFn())
	c.dirty = false
	c.mu.Unlock()
	raw, err := json.MarshalIndent(list, "", "  ")
	return raw, true, err
}

func (c *CooldownTracker) restoreDirty() {
	c.mu.Lock()
	c.dirty = true
	c.mu.Unlock()
}

func (c *CooldownTracker) markDirtyLocked() {
	c.dirty = true
	c.persister.markDirty()
}

// UpstreamLimiter wraps ratelimit.Limiter for gateway Candidate lists.
type UpstreamLimiter struct {
	inner *ratelimit.Limiter
}

func NewUpstreamLimiter(nowFn func() time.Time) *UpstreamLimiter {
	return &UpstreamLimiter{inner: ratelimit.New(nowFn)}
}

func (l *UpstreamLimiter) Acquire(
	ctx context.Context,
	candidates []Candidate,
	queueTimeout time.Duration,
) (Candidate, *CapacityLease, time.Duration, error) {
	if len(candidates) == 0 {
		return Candidate{}, nil, 0, ErrUpstreamCapacity
	}
	if l == nil || l.inner == nil {
		return candidates[0], nil, 0, nil
	}
	targets := make([]ratelimit.Target, len(candidates))
	for i, c := range candidates {
		targets[i] = candidateLimitTarget(c)
	}
	idx, lease, retryAfter, err := l.inner.Acquire(ctx, targets, queueTimeout)
	if err != nil {
		return Candidate{}, nil, retryAfter, err
	}
	return candidates[idx], lease, 0, nil
}

func (l *UpstreamLimiter) AcquireRPMSlot(ctx context.Context, cand Candidate, queueTimeout time.Duration) (time.Duration, error) {
	if l == nil || l.inner == nil {
		return 0, nil
	}
	return l.inner.AcquireRPMSlot(ctx, candidateLimitTarget(cand), queueTimeout)
}

func candidateLimitTarget(c Candidate) ratelimit.Target {
	return ratelimit.Target{
		ProviderID:     c.ProviderID,
		KeyID:          c.KeyID,
		ProxyURL:       c.ProxyURL,
		MaxConcurrency: c.MaxConcurrency,
		MaxRPM:         c.MaxRPM,
		AccountsAtOnce: c.AccountsAtOnce,
	}
}
