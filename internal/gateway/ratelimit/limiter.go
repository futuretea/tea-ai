package ratelimit

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
)

const (
	// rpmWindowSize uses 60s + 1s safety slack so local RPM enforcement stays
	// safely behind upstream fixed/sliding 1-minute rate-limit windows.
	rpmWindowSize       = 61 * time.Second
	DefaultQueueTimeout = 15 * time.Second
)

// ErrCapacity indicates that all viable upstream candidates remained saturated
// by local concurrency, RPM, or accounts_at_once caps until timeout.
var ErrCapacity = errors.New("all upstream accounts reached configured concurrency/RPM limits")

// Target describes one selectable upstream account slot for rate limiting.
type Target struct {
	ProviderID     string
	KeyID          string
	ProxyURL       string
	MaxConcurrency int
	MaxRPM         int
	AccountsAtOnce int
}

type keyState struct {
	inFlight int
	rpmTimes []time.Time
}

type waiter struct {
	targets  []Target
	done     chan struct{}
	assigned bool
	index    int
	lease    *Lease
}

// Lease represents an active upstream concurrency / accounts_at_once slot that
// must be released when the upstream call or WebSocket session finishes.
type Lease struct {
	limiter   *Limiter
	keyID     string
	egressKey string
	slotID    string
	hasEgress bool
	once      sync.Once
}

// Release frees the acquired concurrency and active-account slot and wakes the
// oldest eligible FIFO waiter immediately. Safe to call on nil or repeatedly.
func (l *Lease) Release() {
	if l != nil && l.limiter != nil {
		l.once.Do(func() { l.limiter.release(l) })
	}
}

// Limiter enforces per-key max_concurrency, per-key sliding 61s max_rpm, and
// per-(provider, normalizedProxyURL) accounts_at_once active key caps.
// Saturated keys are immediately bypassed for ready siblings; when every viable
// target is saturated, callers wait in strict FIFO order up to queueTimeout.
type Limiter struct {
	mu           sync.Mutex
	nowFn        func() time.Time
	keys         map[string]*keyState
	egressActive map[string]map[string]int
	waiters      []*waiter
}

func New(nowFn func() time.Time) *Limiter {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Limiter{nowFn: nowFn, keys: make(map[string]*keyState), egressActive: make(map[string]map[string]int)}
}

// Acquire returns the index of the first immediately eligible target in targets,
// or waits in strict FIFO order up to queueTimeout until a concurrency/active-key
// slot or RPM window opens. Returns (ErrCapacity, retryAfter) on timeout without
// recording any failure cooldown.
func (l *Limiter) Acquire(
	ctx context.Context,
	targets []Target,
	queueTimeout time.Duration,
) (int, *Lease, time.Duration, error) {
	if len(targets) == 0 {
		return -1, nil, 0, ErrCapacity
	}
	if l == nil || !anyTargetLimited(targets) {
		return 0, nil, 0, nil
	}
	if queueTimeout <= 0 {
		queueTimeout = DefaultQueueTimeout
	}

	l.mu.Lock()
	now := l.nowFn()
	// Flush expired RPM windows to older FIFO waiters before letting a new arrival acquire.
	l.dispatchWaitersLocked(now)
	if idx, lease, ok := l.tryAcquireAnyLocked(targets, now); ok {
		l.mu.Unlock()
		return idx, lease, 0, nil
	}
	w := &waiter{targets: append([]Target(nil), targets...), done: make(chan struct{}), index: -1}
	l.waiters = append(l.waiters, w)
	l.mu.Unlock()
	return l.waitForLease(ctx, w, queueTimeout)
}

// AcquireRPMSlot enforces per-key max_rpm for subsequent turns on an already-
// open WebSocket connection without double-counting concurrency/accounts_at_once.
func (l *Limiter) AcquireRPMSlot(ctx context.Context, t Target, queueTimeout time.Duration) (time.Duration, error) {
	if l == nil || t.MaxRPM <= 0 {
		return 0, nil
	}
	if queueTimeout <= 0 {
		queueTimeout = DefaultQueueTimeout
	}
	deadline := time.NewTimer(queueTimeout)
	defer deadline.Stop()

	k := keyID(t.ProviderID, t.KeyID)
	for {
		l.mu.Lock()
		now := l.nowFn()
		l.dispatchWaitersLocked(now)
		st := l.ensureKeyLocked(k)
		pruneRPM(st, now)
		if len(st.rpmTimes) < t.MaxRPM {
			st.rpmTimes = append(st.rpmTimes, now)
			l.mu.Unlock()
			return 0, nil
		}
		waitDur := max(st.rpmTimes[0].Add(rpmWindowSize).Sub(now), time.Millisecond)
		l.mu.Unlock()

		rpmTimer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			rpmTimer.Stop()
			return 0, ctx.Err()
		case <-deadline.C:
			rpmTimer.Stop()
			return clampRetryAfter(waitDur), ErrCapacity
		case <-rpmTimer.C:
		}
	}
}

func (l *Limiter) waitForLease(ctx context.Context, w *waiter, queueTimeout time.Duration) (int, *Lease, time.Duration, error) {
	deadline := time.NewTimer(queueTimeout)
	defer deadline.Stop()

	for {
		rpmTimer, rpmCh := l.armNextRPMTimer(w.targets)
		select {
		case <-w.done:
			stopTimer(rpmTimer)
			return w.index, w.lease, 0, nil
		case <-rpmCh:
			l.mu.Lock()
			l.dispatchWaitersLocked(l.nowFn())
			assigned := w.assigned
			l.mu.Unlock()
			if assigned {
				return w.index, w.lease, 0, nil
			}
		case <-ctx.Done():
			stopTimer(rpmTimer)
			return l.abortWaiter(w, ctx.Err())
		case <-deadline.C:
			stopTimer(rpmTimer)
			return l.timeoutWaiter(w)
		}
	}
}

func (l *Limiter) armNextRPMTimer(targets []Target) (*time.Timer, <-chan time.Time) {
	l.mu.Lock()
	waitDur := l.earliestRPMWaitLocked(targets, l.nowFn())
	l.mu.Unlock()
	if waitDur <= 0 {
		return nil, nil
	}
	t := time.NewTimer(waitDur)
	return t, t.C
}

func (l *Limiter) abortWaiter(w *waiter, cause error) (int, *Lease, time.Duration, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w.assigned {
		l.releaseLocked(w.lease)
	} else {
		l.removeWaiterLocked(w)
	}
	return -1, nil, 0, cause
}

func (l *Limiter) timeoutWaiter(w *waiter) (int, *Lease, time.Duration, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w.assigned {
		return w.index, w.lease, 0, nil
	}
	l.removeWaiterLocked(w)
	return -1, nil, clampRetryAfter(l.earliestRPMWaitLocked(w.targets, l.nowFn())), ErrCapacity
}

func (l *Limiter) release(lease *Lease) {
	l.mu.Lock()
	l.releaseLocked(lease)
	l.mu.Unlock()
}

func (l *Limiter) releaseLocked(lease *Lease) {
	if lease == nil {
		return
	}
	if st := l.keys[lease.keyID]; st != nil && st.inFlight > 0 {
		st.inFlight--
	}
	if lease.hasEgress {
		l.decEgressSlotLocked(lease.egressKey, lease.slotID)
	}
	l.dispatchWaitersLocked(l.nowFn())
}

func (l *Limiter) decEgressSlotLocked(egressKey, slotID string) {
	active := l.egressActive[egressKey]
	if active == nil {
		return
	}
	if active[slotID] <= 1 {
		delete(active, slotID)
		if len(active) == 0 {
			delete(l.egressActive, egressKey)
		}
		return
	}
	active[slotID]--
}

func (l *Limiter) dispatchWaitersLocked(now time.Time) {
	kept := l.waiters[:0]
	for _, w := range l.waiters {
		if w.assigned {
			continue
		}
		if idx, lease, ok := l.tryAcquireAnyLocked(w.targets, now); ok {
			w.index, w.lease, w.assigned = idx, lease, true
			close(w.done)
			continue
		}
		kept = append(kept, w)
	}
	clear(l.waiters[len(kept):])
	l.waiters = kept
}

func (l *Limiter) tryAcquireAnyLocked(targets []Target, now time.Time) (int, *Lease, bool) {
	for i, t := range targets {
		if lease, ok := l.tryAcquireOneLocked(t, now); ok {
			return i, lease, true
		}
	}
	return -1, nil, false
}

func (l *Limiter) tryAcquireOneLocked(t Target, now time.Time) (*Lease, bool) {
	if !targetLimited(t) {
		return nil, true
	}
	k := keyID(t.ProviderID, t.KeyID)
	egress := egressID(t.ProviderID, t.ProxyURL)
	st := l.ensureKeyLocked(k)
	if !l.canAcquireLocked(t, st, egress, now) {
		return nil, false
	}
	return l.recordAcquireLocked(t, st, k, egress, now), true
}

func (l *Limiter) canAcquireLocked(t Target, st *keyState, egress string, now time.Time) bool {
	if t.MaxConcurrency > 0 && st.inFlight >= t.MaxConcurrency {
		return false
	}
	if t.AccountsAtOnce > 0 && l.egressActive[egress][t.KeyID] == 0 && len(l.egressActive[egress]) >= t.AccountsAtOnce {
		return false
	}
	if t.MaxRPM > 0 {
		pruneRPM(st, now)
		if len(st.rpmTimes) >= t.MaxRPM {
			return false
		}
	}
	return true
}

func (l *Limiter) recordAcquireLocked(t Target, st *keyState, k, egress string, now time.Time) *Lease {
	st.inFlight++
	hasEgress := false
	if t.AccountsAtOnce > 0 {
		active := l.egressActive[egress]
		if active == nil {
			active = make(map[string]int)
			l.egressActive[egress] = active
		}
		active[t.KeyID]++
		hasEgress = true
	}
	if t.MaxRPM > 0 {
		st.rpmTimes = append(st.rpmTimes, now)
	}
	return &Lease{limiter: l, keyID: k, egressKey: egress, slotID: t.KeyID, hasEgress: hasEgress}
}

func (l *Limiter) earliestRPMWaitLocked(targets []Target, now time.Time) time.Duration {
	var best time.Duration
	for _, t := range targets {
		if t.MaxRPM <= 0 {
			continue
		}
		st := l.keys[keyID(t.ProviderID, t.KeyID)]
		if st == nil {
			continue
		}
		pruneRPM(st, now)
		if len(st.rpmTimes) < t.MaxRPM {
			continue
		}
		wait := max(st.rpmTimes[0].Add(rpmWindowSize).Sub(now), time.Millisecond)
		if best == 0 || wait < best {
			best = wait
		}
	}
	return best
}

func (l *Limiter) ensureKeyLocked(k string) *keyState {
	if st := l.keys[k]; st != nil {
		return st
	}
	st := &keyState{}
	l.keys[k] = st
	return st
}

func (l *Limiter) removeWaiterLocked(target *waiter) {
	for i, w := range l.waiters {
		if w == target {
			copy(l.waiters[i:], l.waiters[i+1:])
			l.waiters[len(l.waiters)-1] = nil
			l.waiters = l.waiters[:len(l.waiters)-1]
			return
		}
	}
}

func pruneRPM(st *keyState, now time.Time) {
	cutoff := now.Add(-rpmWindowSize)
	idx := 0
	for idx < len(st.rpmTimes) && !st.rpmTimes[idx].After(cutoff) {
		idx++
	}
	if idx > 0 {
		copy(st.rpmTimes, st.rpmTimes[idx:])
		st.rpmTimes = st.rpmTimes[:len(st.rpmTimes)-idx]
	}
}

func keyID(provider, slot string) string            { return provider + "\x00" + slot }
func egressID(provider, proxy string) string        { return provider + "\x00" + foundation.NormalizeProxyKey(proxy) }
func targetLimited(t Target) bool                   { return t.MaxConcurrency > 0 || t.MaxRPM > 0 || t.AccountsAtOnce > 0 }
func clampRetryAfter(w time.Duration) time.Duration { return min(max(w, time.Second), 60*time.Second) }

func anyTargetLimited(targets []Target) bool {
	for _, t := range targets {
		if targetLimited(t) {
			return true
		}
	}
	return false
}

func stopTimer(t *time.Timer) {
	if t != nil {
		t.Stop()
	}
}
