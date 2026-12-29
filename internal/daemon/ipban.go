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

func (s *Server) managementAuthState(r *http.Request) (banKey string, allowLocal, hasMgmt, effectiveSafe bool, mgmtHash [32]byte) {
	peerIP := clientIPFromRequest(r)
	dedicatedCtrl := isDedicatedControlConn(r, s.ctrlAddr)
	allowLocal = isLoopbackClientIP(peerIP) && (s.ctrlAddr == "" || dedicatedCtrl)

	s.mgmtMu.RLock()
	hasMgmt, mgmtHash, effectiveSafe = s.hasMgmtSecret, s.mgmtHash, s.effectiveSafe
	trusted := s.trustedProxies
	s.mgmtMu.RUnlock()

	if dedicatedCtrl {
		return "ctrl:" + peerIP, allowLocal, hasMgmt, effectiveSafe, mgmtHash
	}
	return resolveClientIP(r, trusted), allowLocal, hasMgmt, effectiveSafe, mgmtHash
}

func (s *Server) authorizeManagement(w http.ResponseWriter, r *http.Request, isMutation bool) bool {
	banKey, allowLocalToken, hasMgmt, effectiveSafe, mgmtHash := s.managementAuthState(r)
	if banned, rem := s.ipBan.IsBanned(banKey); banned {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(rem.Seconds()), 1)))
		writeStatusJSON(w, http.StatusTooManyRequests, map[string]string{"error": "management auth temporarily banned due to repeated failures"})
		return false
	}
	tok := extractBearerToken(r)
	if tok == "" {
		s.rejectMgmtAuth(w, banKey)
		return false
	}
	sum := sha256.Sum256([]byte(tok))
	if allowLocalToken && subtle.ConstantTimeCompare(sum[:], s.tokenHash[:]) == 1 {
		s.ipBan.RecordSuccess(banKey)
		return true
	}
	if hasMgmt && subtle.ConstantTimeCompare(sum[:], mgmtHash[:]) == 1 {
		s.ipBan.RecordSuccess(banKey)
		if isMutation && effectiveSafe {
			writeStatusJSON(w, http.StatusForbidden, map[string]string{"error": "safe_mode_active: remote management mutations are disabled"})
			return false
		}
		return true
	}
	s.rejectMgmtAuth(w, banKey)
	return false
}

func (s *Server) rejectMgmtAuth(w http.ResponseWriter, ip string) {
	if banned, rem := s.ipBan.RecordFailure(ip); banned {
		w.Header().Set("Retry-After", strconv.Itoa(max(int(rem.Seconds()), 1)))
		writeStatusJSON(w, http.StatusTooManyRequests, map[string]string{"error": "management auth temporarily banned due to repeated failures"})
		return
	}
	writeStatusJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
}
