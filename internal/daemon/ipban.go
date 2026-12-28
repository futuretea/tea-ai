package daemon

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxAuthFailures = 5
	defaultAuthBanDuration = 30 * time.Minute
	maxTrackedBanIPs       = 4096
)

type ipBanEntry struct {
	failures  int
	banUntil  time.Time
	lastTried time.Time
}

// IPBanTracker defends management authentication endpoints against brute-force
// guesses by banning any source IP for 30 minutes after 5 consecutive failures.
type IPBanTracker struct {
	mu          sync.Mutex
	nowFn       func() time.Time
	maxFailures int
	banDuration time.Duration
	entries     map[string]*ipBanEntry
}

func NewIPBanTracker(nowFn func() time.Time) *IPBanTracker {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &IPBanTracker{
		nowFn:       nowFn,
		maxFailures: defaultMaxAuthFailures,
		banDuration: defaultAuthBanDuration,
		entries:     make(map[string]*ipBanEntry),
	}
}

// IsBanned reports whether ip is currently banned and its remaining ban duration.
func (b *IPBanTracker) IsBanned(ip string) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.entries[ip]
	if e == nil {
		return false, 0
	}
	now := b.nowFn()
	if now.Before(e.banUntil) {
		return true, e.banUntil.Sub(now)
	}
	return false, 0
}

// RecordFailure increments failure count for ip and activates a 30m ban on the 5th failure.
func (b *IPBanTracker) RecordFailure(ip string) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.nowFn()
	e := b.entries[ip]
	if e == nil {
		if len(b.entries) >= maxTrackedBanIPs {
			b.evictExpiredLocked(now)
		}
		e = &ipBanEntry{}
		b.entries[ip] = e
	}
	if !e.banUntil.IsZero() && !now.Before(e.banUntil) {
		e.failures = 0
		e.banUntil = time.Time{}
	}
	e.failures++
	e.lastTried = now
	if e.failures >= b.maxFailures {
		e.banUntil = now.Add(b.banDuration)
		return true, b.banDuration
	}
	return false, 0
}

// RecordSuccess clears any accumulated failure counter for ip.
func (b *IPBanTracker) RecordSuccess(ip string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.entries, ip)
}

func (b *IPBanTracker) evictExpiredLocked(now time.Time) {
	for ip, e := range b.entries {
		if !now.Before(e.banUntil) && now.Sub(e.lastTried) > b.banDuration {
			delete(b.entries, ip)
		}
	}
	if len(b.entries) < maxTrackedBanIPs {
		return
	}
	// Evict only non-banned entries first so an attacker cannot flood probes to evict active bans.
	for ip, e := range b.entries {
		if !now.Before(e.banUntil) {
			delete(b.entries, ip)
			if len(b.entries) <= maxTrackedBanIPs/2 {
				return
			}
		}
	}
}

func clientIPFromRequest(r *http.Request) string {
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err != nil {
		host = strings.TrimSpace(r.RemoteAddr)
	}
	host = strings.Trim(host, "[]")
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().String()
	}
	return host
}

func isLoopbackClientIP(ip string) bool {
	if strings.EqualFold(ip, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(ip)
	return err == nil && addr.Unmap().IsLoopback()
}
