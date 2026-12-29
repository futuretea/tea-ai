package ratelimit

import (
	"crypto/rand"
	"encoding/binary"
	"time"

	"github.com/futuretea/tea-ai/internal/foundation"
)

// cryptoPacingJitter adds +0..25% cryptographically random jitter to per-key
// minimum request intervals so bursts are smoothed without mechanical cadence.
func cryptoPacingJitter(base time.Duration) time.Duration {
	span := base / 4
	if span <= 0 {
		return 0
	}
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0
	}
	return time.Duration(binary.LittleEndian.Uint64(buf[:]) % uint64(span+1))
}

func (l *Limiter) nextPacingDeadline(now time.Time, base time.Duration) time.Time {
	delay := base
	if l.jitterFn != nil {
		delay += l.jitterFn(base)
	}
	return now.Add(delay)
}

func (l *Limiter) rearmWindowTimerLocked(now time.Time) {
	var minWait time.Duration
	for _, w := range l.waiters {
		if w.assigned {
			continue
		}
		if wait := l.earliestWindowWaitLocked(w.targets, now); wait > 0 && (minWait == 0 || wait < minWait) {
			minWait = wait
		}
	}
	if minWait <= 0 {
		stopTimer(l.windowTimer)
		l.windowTimer = nil
		l.windowAt = time.Time{}
		l.windowGen++
		return
	}
	target := now.Add(minWait)
	if l.windowTimer != nil && !target.Before(l.windowAt) {
		return
	}
	stopTimer(l.windowTimer)
	l.windowGen++
	gen := l.windowGen
	l.windowAt = target
	l.windowTimer = time.AfterFunc(minWait, func() { l.onWindowTimer(gen) })
}

func (l *Limiter) onWindowTimer(gen uint64) {
	l.mu.Lock()
	if l.windowGen != gen {
		l.mu.Unlock()
		return
	}
	l.windowTimer = nil
	l.windowAt = time.Time{}
	l.dispatchWaitersLocked(l.nowFn())
	l.mu.Unlock()
}

func (l *Limiter) earliestWindowWaitLocked(targets []Target, now time.Time) time.Duration {
	var best time.Duration
	for _, t := range targets {
		wait := l.targetWindowWaitLocked(t, now)
		if wait > 0 && (best == 0 || wait < best) {
			best = wait
		}
	}
	return best
}

func (l *Limiter) targetWindowWaitLocked(t Target, now time.Time) time.Duration {
	if t.MaxRPM <= 0 && t.MinInterval <= 0 {
		return 0
	}
	st := l.keys[keyID(t.ProviderID, t.KeyID)]
	if st == nil {
		return 0
	}
	var wait time.Duration
	if t.MaxRPM > 0 {
		pruneRPM(st, now)
		if len(st.rpmTimes) >= t.MaxRPM {
			wait = max(st.rpmTimes[0].Add(rpmWindowSize).Sub(now), time.Millisecond)
		}
	}
	if t.MinInterval > 0 && now.Before(st.nextAllowed) {
		wait = max(wait, max(st.nextAllowed.Sub(now), time.Millisecond))
	}
	return wait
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
func clampRetryAfter(w time.Duration) time.Duration { return min(max(w, time.Second), 60*time.Second) }

func targetLimited(t Target) bool {
	return t.MaxConcurrency > 0 || t.MaxRPM > 0 || t.AccountsAtOnce > 0 || t.MinInterval > 0
}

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
