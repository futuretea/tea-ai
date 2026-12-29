package ratelimit

import (
	"context"
	"errors"
	"sync"
	"time"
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
	MinInterval    time.Duration
}

type keyState struct {
	inFlight    int
	rpmTimes    []time.Time
	nextAllowed time.Time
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

// Limiter enforces per-key max_concurrency, per-key sliding 61s max_rpm,
// per-key minimum request interval pacing (with jitter), and
// per-(provider, normalizedProxyURL) accounts_at_once active key caps.
// Saturated keys are immediately bypassed for ready siblings; when every viable
// target is saturated, callers wait in strict FIFO order up to queueTimeout.
type Limiter struct {
	mu           sync.Mutex
	nowFn        func() time.Time
	jitterFn     func(time.Duration) time.Duration
	keys         map[string]*keyState
	egressActive map[string]map[string]int
	waiters      []*waiter
	windowTimer  *time.Timer
	windowAt     time.Time
	windowGen    uint64
}

func New(nowFn func() time.Time) *Limiter {
	var jitter func(time.Duration) time.Duration
	if nowFn == nil {
		nowFn = time.Now
		jitter = cryptoPacingJitter
	}
	return &Limiter{
		nowFn:        nowFn,
		jitterFn:     jitter,
		keys:         make(map[string]*keyState),
		egressActive: make(map[string]map[string]int),
	}
}

// SetJitterFunc configures a custom pacing jitter hook (nil disables jitter).
func (l *Limiter) SetJitterFunc(fn func(time.Duration) time.Duration) {
	l.mu.Lock()
	l.jitterFn = fn
	l.mu.Unlock()
}

// HasJitter reports whether pacing jitter is enabled on this limiter.
func (l *Limiter) HasJitter() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	has := l.jitterFn != nil
	l.mu.Unlock()
	return has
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
	l.rearmWindowTimerLocked(now)
	l.mu.Unlock()
	return l.waitForLease(ctx, w, queueTimeout)
}

// AcquireRPMSlot enforces per-key max_rpm and min_interval pacing for
// subsequent turns on an already-open WebSocket connection without
// double-counting concurrency/accounts_at_once.
func (l *Limiter) AcquireRPMSlot(ctx context.Context, t Target, queueTimeout time.Duration) (time.Duration, error) {
	if l == nil || (t.MaxRPM <= 0 && t.MinInterval <= 0) {
		return 0, nil
	}
	if queueTimeout <= 0 {
		queueTimeout = DefaultQueueTimeout
	}
	deadline := time.NewTimer(queueTimeout)
	defer deadline.Stop()

	k := keyID(t.ProviderID, t.KeyID)
	for {
		waitDur, ok := l.tryAcquireTurnSlot(k, t)
		if ok {
			return 0, nil
		}
		winTimer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			winTimer.Stop()
			return 0, ctx.Err()
		case <-deadline.C:
			winTimer.Stop()
			return clampRetryAfter(waitDur), ErrCapacity
		case <-winTimer.C:
		}
	}
}

func (l *Limiter) tryAcquireTurnSlot(k string, t Target) (time.Duration, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.nowFn()
	l.dispatchWaitersLocked(now)
	st := l.ensureKeyLocked(k)
	if waitDur := l.targetWindowWaitLocked(t, now); waitDur > 0 {
		return waitDur, false
	}
	if t.MaxRPM > 0 {
		st.rpmTimes = append(st.rpmTimes, now)
	}
	if t.MinInterval > 0 {
		st.nextAllowed = l.nextPacingDeadline(now, t.MinInterval)
	}
	l.rearmWindowTimerLocked(now)
	return 0, true
}

func (l *Limiter) waitForLease(ctx context.Context, w *waiter, queueTimeout time.Duration) (int, *Lease, time.Duration, error) {
	deadline := time.NewTimer(queueTimeout)
	defer deadline.Stop()

	select {
	case <-w.done:
		return w.index, w.lease, 0, nil
	case <-ctx.Done():
		return l.abortWaiter(w, ctx.Err())
	case <-deadline.C:
		return l.timeoutWaiter(w)
	}
}

func (l *Limiter) abortWaiter(w *waiter, cause error) (int, *Lease, time.Duration, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if w.assigned {
		l.releaseLocked(w.lease)
	} else {
		l.removeWaiterLocked(w)
		l.rearmWindowTimerLocked(l.nowFn())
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
	now := l.nowFn()
	l.rearmWindowTimerLocked(now)
	return -1, nil, clampRetryAfter(l.earliestWindowWaitLocked(w.targets, now)), ErrCapacity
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
	l.rearmWindowTimerLocked(now)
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
	if t.MinInterval > 0 && now.Before(st.nextAllowed) {
		return false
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
	if t.MinInterval > 0 {
		st.nextAllowed = l.nextPacingDeadline(now, t.MinInterval)
	}
	return &Lease{limiter: l, keyID: k, egressKey: egress, slotID: t.KeyID, hasEgress: hasEgress}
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
