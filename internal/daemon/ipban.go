package daemon

import (
	"crypto/sha256"
	"crypto/subtle"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
)

const (
	defaultMaxAuthFailures = 5
	defaultAuthBanDuration = 30 * time.Minute
	maxTrackedBanIPs       = 4096
	minNonBannedEvictBatch = 64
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
	overflow    ipBanEntry
	nextEvictAt time.Time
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
// When the table is saturated and the shared overflow bucket is banned, untracked
// IPs are also blocked fail-closed before credential comparison.
func (b *IPBanTracker) IsBanned(ip string) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.nowFn()
	if e := b.entries[ip]; e != nil {
		if now.Before(e.banUntil) {
			return true, e.banUntil.Sub(now)
		}
		return false, 0
	}
	if now.Before(b.overflow.banUntil) {
		return true, b.overflow.banUntil.Sub(now)
	}
	return false, 0
}

// RecordFailure increments failure count for ip and activates a 30m ban on the 5th failure.
// When maxTrackedBanIPs entries saturate the table without sufficient reclaimable slots,
// untracked IPs share the bounded overflow bucket so brute-force guesses are locked out
// without evicting active bans or growing the map beyond maxTrackedBanIPs.
func (b *IPBanTracker) RecordFailure(ip string) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.nowFn()
	e := b.entries[ip]
	if e == nil {
		if len(b.entries) >= maxTrackedBanIPs {
			if !b.tryReclaimLocked(now) {
				return b.recordEntryFailureLocked(&b.overflow, now)
			}
		}
		e = &ipBanEntry{}
		b.entries[ip] = e
	}
	return b.recordEntryFailureLocked(e, now)
}

func (b *IPBanTracker) tryReclaimLocked(now time.Time) bool {
	if !b.nextEvictAt.IsZero() && now.Before(b.nextEvictAt) {
		return false
	}
	b.evictExpiredLocked(now)
	if len(b.entries) >= maxTrackedBanIPs {
		b.nextEvictAt = b.earliestBanExpiryLocked(now)
		return false
	}
	b.nextEvictAt = time.Time{}
	return true
}

func (b *IPBanTracker) recordEntryFailureLocked(e *ipBanEntry, now time.Time) (bool, time.Duration) {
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
	if _, ok := b.entries[ip]; ok {
		delete(b.entries, ip)
		b.nextEvictAt = time.Time{}
	}
}

func (b *IPBanTracker) earliestBanExpiryLocked(now time.Time) time.Time {
	var earliest time.Time
	for _, e := range b.entries {
		if now.Before(e.banUntil) && (earliest.IsZero() || e.banUntil.Before(earliest)) {
			earliest = e.banUntil
		}
	}
	minNext := now.Add(time.Second)
	if earliest.IsZero() || earliest.Before(minNext) {
		return minNext
	}
	return earliest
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
	b.evictNonBannedBatchLocked(now)
}

// evictNonBannedBatchLocked evicts active non-banned entries only when enough
// exist to reclaim a batch, preventing 4095-ban + 2-IP alternating ping-pong.
func (b *IPBanTracker) evictNonBannedBatchLocked(now time.Time) {
	nonBanned := 0
	for _, e := range b.entries {
		if !now.Before(e.banUntil) {
			nonBanned++
		}
	}
	if nonBanned < minNonBannedEvictBatch {
		return
	}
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
		return addr.WithZone("").Unmap().String()
	}
	return host
}

func isLoopbackClientIP(ip string) bool {
	if strings.EqualFold(ip, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(ip)
	return err == nil && addr.WithZone("").Unmap().IsLoopback()
}

func parseTrustedProxies(entries []string) []netip.Prefix {
	if len(entries) == 0 {
		return nil
	}
	out := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		if p, err := config.ParseTrustedProxyPrefix(raw); err == nil && p.IsValid() {
			out = append(out, p)
		}
	}
	return out
}

func isTrustedProxyAddr(ip string, trusted []netip.Prefix) bool {
	if len(trusted) == 0 {
		return false
	}
	addr, err := netip.ParseAddr(ip)
	if err != nil {
		return false
	}
	unmapped := addr.WithZone("").Unmap()
	for _, p := range trusted {
		if p.Contains(unmapped) {
			return true
		}
	}
	return false
}

// resolveClientIP extracts the effective client IP for IP-ban enforcement.
// X-Forwarded-For is honored ONLY when the immediate TCP peer is explicitly
// listed in trusted, walking right-to-left to return the rightmost untrusted
// hop so client-forged headers cannot spoof or bypass IP bans.
func resolveClientIP(r *http.Request, trusted []netip.Prefix) string {
	peer := clientIPFromRequest(r)
	if !isTrustedProxyAddr(peer, trusted) {
		return peer
	}
	if ip := rightmostUntrustedXFF(r.Header.Values("X-Forwarded-For"), trusted); ip != "" {
		return ip
	}
	return peer
}

func parseForwardedHopIP(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Contains(trimmed, "%") {
		return "", false
	}
	if addr, err := netip.ParseAddr(strings.Trim(trimmed, "[]")); err == nil && addr.Zone() == "" {
		return addr.Unmap().String(), true
	}
	if ap, err := netip.ParseAddrPort(trimmed); err == nil && ap.Addr().Zone() == "" {
		return ap.Addr().Unmap().String(), true
	}
	return "", false
}

func rightmostUntrustedXFF(headerVals []string, trusted []netip.Prefix) string {
	var hops []string
	for _, raw := range headerVals {
		for _, part := range strings.Split(raw, ",") {
			if tok := strings.TrimSpace(part); tok != "" {
				hops = append(hops, tok)
			}
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		cand, ok := parseForwardedHopIP(hops[i])
		if !ok {
			return ""
		}
		if !isTrustedProxyAddr(cand, trusted) {
			return cand
		}
	}
	return ""
}

func isDedicatedControlConn(r *http.Request, ctrlAddr string) bool {
	if ctrlAddr == "" || r == nil {
		return false
	}
	localAddr, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	return ok && localAddr != nil && localAddr.String() == ctrlAddr
}

func (s *Server) managementAuthState(r *http.Request) (tracker *IPBanTracker, banKey string, allowLocal, hasMgmt, effectiveSafe bool, mgmtHash [32]byte) {
	peerIP := clientIPFromRequest(r)
	dedicatedCtrl := isDedicatedControlConn(r, s.ctrlAddr)
	allowLocal = isLoopbackClientIP(peerIP) && (s.ctrlAddr == "" || dedicatedCtrl)

	s.mgmtMu.RLock()
	hasMgmt, mgmtHash, effectiveSafe = s.hasMgmtSecret, s.mgmtHash, s.effectiveSafe
	trusted := s.trustedProxies
	s.mgmtMu.RUnlock()

	if dedicatedCtrl && s.ctrlIPBan != nil {
		return s.ctrlIPBan, peerIP, allowLocal, hasMgmt, effectiveSafe, mgmtHash
	}
	return s.ipBan, resolveClientIP(r, trusted), allowLocal, hasMgmt, effectiveSafe, mgmtHash
}

func (s *Server) authorizeManagement(w http.ResponseWriter, r *http.Request, isMutation bool) bool {
	ok, _ := s.authorizeManagementWithCaps(w, r, isMutation)
	return ok
}

func (s *Server) authorizeManagementWithCaps(w http.ResponseWriter, r *http.Request, isMutation bool) (bool, bool) {
	tracker, banKey, allowLocalToken, hasMgmt, effectiveSafe, mgmtHash := s.managementAuthState(r)
	if banned, rem := tracker.IsBanned(banKey); banned {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(rem.Seconds()), 1)))
		writeStatusJSON(w, http.StatusTooManyRequests, map[string]string{"error": "management auth temporarily banned due to repeated failures"})
		return false, false
	}
	tok := extractBearerToken(r)
	if tok == "" {
		s.rejectMgmtAuth(w, r, tracker, banKey)
		return false, false
	}
	sum := sha256.Sum256([]byte(tok))
	if allowLocalToken && subtle.ConstantTimeCompare(sum[:], s.tokenHash[:]) == 1 {
		tracker.RecordSuccess(banKey)
		return true, true
	}
	if hasMgmt && subtle.ConstantTimeCompare(sum[:], mgmtHash[:]) == 1 {
		tracker.RecordSuccess(banKey)
		if isMutation && effectiveSafe {
			if s.logger != nil {
				s.logger.Warn("management mutation blocked by safe_mode",
					"ip", banKey,
					"method", r.Method,
					"path", r.URL.Path,
					"request_id", foundation.RequestIDFromContext(r.Context()),
				)
			}
			writeStatusJSON(w, http.StatusForbidden, map[string]string{"error": "safe_mode_active: remote management mutations are disabled"})
			return false, false
		}
		return true, !effectiveSafe
	}
	s.rejectMgmtAuth(w, r, tracker, banKey)
	return false, false
}

func (s *Server) rejectMgmtAuth(w http.ResponseWriter, r *http.Request, tracker *IPBanTracker, ip string) {
	if banned, rem := tracker.RecordFailure(ip); banned {
		retrySecs := max(int(rem.Seconds()), 1)
		if s.logger != nil {
			s.logger.Warn("management auth IP banned",
				"ip", ip,
				"retry_after_seconds", retrySecs,
				"request_id", foundation.RequestIDFromContext(r.Context()),
			)
		}
		w.Header().Set("Retry-After", strconv.Itoa(retrySecs))
		writeStatusJSON(w, http.StatusTooManyRequests, map[string]string{"error": "management auth temporarily banned due to repeated failures"})
		return
	}
	if s.logger != nil {
		s.logger.Warn("management auth rejected",
			"ip", ip,
			"method", r.Method,
			"path", r.URL.Path,
			"request_id", foundation.RequestIDFromContext(r.Context()),
		)
	}
	writeStatusJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
}
