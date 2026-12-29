package gateway

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/futuretea/tea-ai/internal/gateway/quota"
	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/store"
)

const (
	usageHalfLife      = time.Hour
	ttftEMAAlpha       = 0.3
	defaultProbeWindow = 5 * time.Minute
)

type candidateMetric struct {
	decayedTokens float64
	lastTokenAt   time.Time
	emaTTFTMs     float64
	hasTTFT       bool
	lastProbeAt   time.Time
}

// RoutingStats tracks per-candidate 1-hour half-life token load (for `usage`
// strategy) and sliding EMA TTFT + probe timestamps (for `fastest` strategy).
type RoutingStats struct {
	mu          sync.Mutex
	nowFn       func() time.Time
	probeWindow time.Duration
	metrics     map[string]*candidateMetric
}

func NewRoutingStats(nowFn func() time.Time) *RoutingStats {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &RoutingStats{
		nowFn:       nowFn,
		probeWindow: defaultProbeWindow,
		metrics:     make(map[string]*candidateMetric),
	}
}

// RecordObservation updates exponential-decay token load and sliding EMA TTFT.
func (s *RoutingStats) RecordObservation(candidateID string, tokens int64, ttft time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.nowFn()
	m := s.ensure(candidateID)
	m.decayedTokens = decayLoad(m.decayedTokens, m.lastTokenAt, now) + float64(maxInt64(tokens, 0))
	m.lastTokenAt = now

	if ttft > 0 {
		ms := float64(ttft) / float64(time.Millisecond)
		if !m.hasTTFT {
			m.emaTTFTMs = ms
			m.hasTTFT = true
		} else {
			m.emaTTFTMs = ttftEMAAlpha*ms + (1-ttftEMAAlpha)*m.emaTTFTMs
		}
		m.lastProbeAt = now
	}
}

// DecayedTokens returns the current 1-hour half-life decayed token load.
func (s *RoutingStats) DecayedTokens(candidateID string) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.metrics[candidateID]
	if m == nil {
		return 0
	}
	return decayLoad(m.decayedTokens, m.lastTokenAt, s.nowFn())
}

// TTFTSnapshot returns (emaMs, hasSample, needsProbe) for fastest strategy.
func (s *RoutingStats) TTFTSnapshot(candidateID string) (float64, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.metrics[candidateID]
	if m == nil {
		return 0, false, true
	}
	needsProbe := m.lastProbeAt.IsZero() || s.nowFn().Sub(m.lastProbeAt) >= s.probeWindow
	if !m.hasTTFT {
		return 0, false, needsProbe
	}
	return m.emaTTFTMs, true, needsProbe
}

// MarkProbed records that candidateID is being sent a probe request right now
// so concurrent requests do not stampede the same unmeasured candidate.
func (s *RoutingStats) MarkProbed(candidateID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.ensure(candidateID)
	m.lastProbeAt = s.nowFn()
}

func (s *RoutingStats) ensure(id string) *candidateMetric {
	if m := s.metrics[id]; m != nil {
		return m
	}
	m := &candidateMetric{}
	s.metrics[id] = m
	return m
}

func decayLoad(val float64, last, now time.Time) float64 {
	if val <= 0 || last.IsZero() {
		return 0
	}
	elapsed := now.Sub(last)
	if elapsed <= 0 {
		return val
	}
	factor := math.Pow(0.5, float64(elapsed)/float64(usageHalfLife))
	return val * factor
}

func maxInt64(a, b int64) int64 {
	if b > a {
		return b
	}
	return a
}

// QuotaReservation aliases quota.Reservation for gateway callers.
type QuotaReservation = quota.Reservation

var (
	ErrUpstreamQuotaExceeded  = quota.ErrQuotaExceeded
	ErrUpstreamQuotaStoreDown = quota.ErrQuotaStoreDown
)

// UpstreamQuota wraps quota.Guard for gateway Candidate slices, hydrating
// persisted 5h/24h totals from SQLite on cold start and rolling UTC days in memory.
type UpstreamQuota struct {
	inner *quota.Guard
}

func NewUpstreamQuota(st *store.Store, nowFn func() time.Time) *UpstreamQuota {
	var loader quota.Loader
	if st != nil {
		loader = func(provider, keyID string, now time.Time) (quota.WindowSnapshot, error) {
			raw, err := st.UpstreamWindowStats(provider, keyID, now)
			if err != nil {
				return quota.WindowSnapshot{}, err
			}
			ts := make([]time.Time, len(raw.Recent5hTimestamps))
			for i, sec := range raw.Recent5hTimestamps {
				ts[i] = time.Unix(sec, 0).UTC()
			}
			return quota.WindowSnapshot{
				Recent5h:    ts,
				DayRequests: raw.DayRequests,
				DayTokens:   raw.DayTokens,
			}, nil
		}
	}
	return &UpstreamQuota{inner: quota.New(loader, nowFn)}
}

func (q *UpstreamQuota) FilterEligible(cands []Candidate, estTokens int64) ([]Candidate, time.Duration, string, error) {
	if len(cands) == 0 {
		return nil, 0, "", ErrUpstreamQuotaExceeded
	}
	if q == nil || q.inner == nil {
		return cands, 0, "", nil
	}
	targets := make([]quota.Target, len(cands))
	for i, c := range cands {
		targets[i] = candidateQuotaTarget(c)
	}
	idxs, wait, reason, err := q.inner.FilterEligible(targets, estTokens)
	if err != nil {
		return nil, wait, reason, err
	}
	out := make([]Candidate, len(idxs))
	for i, idx := range idxs {
		out[i] = cands[idx]
	}
	return out, 0, "", nil
}

func (q *UpstreamQuota) ReserveOne(c Candidate, estTokens int64) (*QuotaReservation, time.Duration, string, error) {
	if q == nil || q.inner == nil {
		return nil, 0, "", nil
	}
	return q.inner.ReserveOne(candidateQuotaTarget(c), estTokens)
}

func candidateQuotaTarget(c Candidate) quota.Target {
	return quota.Target{
		ProviderID:    c.ProviderID,
		KeyID:         c.KeyID,
		Max5hRequests: c.Max5hRequests,
		MaxRPD:        c.MaxRPD,
		MaxDayTokens:  c.MaxDayTokens,
	}
}

func (h *Handler) writeQuotaGuardError(w http.ResponseWriter, reqID string, caller *CallerIdentity, cand Candidate, proto protocol.Protocol, failovers int, wait time.Duration, reason string, err error) {
	w.Header().Set("X-Should-Retry", "false")
	if errors.Is(err, ErrUpstreamQuotaStoreDown) {
		h.recordFailedUsage(reqID, caller, cand, proto, protocol.AttemptOutcome{Result: protocol.Result{StatusCode: http.StatusServiceUnavailable}}, FailureDecision{Reason: "quota_store_unavailable"}, failovers, true)
		writeJSONError(w, http.StatusServiceUnavailable, "quota_store_unavailable", err.Error())
		return
	}
	secs := max(int(math.Ceil(wait.Seconds())), 1)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	h.recordFailedUsage(reqID, caller, cand, proto, protocol.AttemptOutcome{Result: protocol.Result{StatusCode: http.StatusTooManyRequests}}, FailureDecision{Reason: "upstream_quota_guard"}, failovers, true)
	writeJSONError(w, http.StatusTooManyRequests, "upstream_quota_guard",
		fmt.Sprintf("all upstream accounts reached local soft quota guard (%s); retry after %ds", reason, secs))
}

func quotaGuardWSError(wait time.Duration, reason string, err error) (string, string) {
	if errors.Is(err, ErrUpstreamQuotaStoreDown) {
		return "quota_store_unavailable", err.Error()
	}
	secs := max(int(math.Ceil(wait.Seconds())), 1)
	return "upstream_quota_guard", fmt.Sprintf("all upstream accounts reached local soft quota guard (%s); retry after %ds", reason, secs)
}

func clientProfileFailureReason(err error) string {
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "tls_fingerprint") {
		return "invalid_tls_fingerprint"
	}
	return "invalid_proxy_url"
}

func hasOtherCandidate(remaining []Candidate, excludeID string) bool {
	for _, c := range remaining {
		if c.ID != excludeID {
			return true
		}
	}
	return false
}

func (s *attemptSession) acquireNextCandidate(remaining []Candidate, attempted map[string]struct{}, queueTimeout time.Duration) (Candidate, *CapacityLease, *QuotaReservation, bool, bool) {
	eligible, qWait, qReason, qErr := s.h.quota.FilterEligible(remaining, s.estTokens)
	if qErr != nil {
		s.h.writeQuotaGuardError(s.w, s.reqID, s.caller, remaining[0], s.in.Proto, s.failoverCount, qWait, qReason, qErr)
		return Candidate{}, nil, nil, false, true
	}
	cand, lease, retryAfter, capErr := s.h.limiter.Acquire(s.r.Context(), eligible, queueTimeout)
	if capErr != nil {
		s.handleCapacityError(eligible[0], retryAfter, capErr)
		return Candidate{}, nil, nil, false, true
	}
	qResv, qWait, qReason, qErr := s.h.quota.ReserveOne(cand, s.estTokens)
	if qErr != nil {
		lease.Release()
		if errors.Is(qErr, ErrUpstreamQuotaExceeded) {
			attempted[cand.ID] = struct{}{}
			if hasOtherCandidate(remaining, cand.ID) {
				return Candidate{}, nil, nil, false, false
			}
		}
		s.h.writeQuotaGuardError(s.w, s.reqID, s.caller, cand, s.in.Proto, s.failoverCount, qWait, qReason, qErr)
		return Candidate{}, nil, nil, false, true
	}
	return cand, lease, qResv, len(eligible) > 1, false
}

func (h *Handler) acquireWSCandidate(ctx context.Context, remaining []Candidate, attempted map[string]struct{}, estTokens int64, queueTimeout time.Duration, clientConn *websocket.Conn) (Candidate, *CapacityLease, *QuotaReservation, bool) {
	eligible, qWait, qReason, qErr := h.quota.FilterEligible(remaining, estTokens)
	if qErr != nil {
		errType, errMsg := quotaGuardWSError(qWait, qReason, qErr)
		h.failWSClient(ctx, clientConn, errType, errMsg)
		return Candidate{}, nil, nil, true
	}
	cand, lease, _, capErr := h.limiter.Acquire(ctx, eligible, queueTimeout)
	if capErr != nil {
		if errors.Is(capErr, ErrUpstreamCapacity) {
			h.failWSClient(ctx, clientConn, "upstream_capacity_limit", ErrUpstreamCapacity.Error())
		}
		return Candidate{}, nil, nil, true
	}
	qResv, qWait, qReason, qErr := h.quota.ReserveOne(cand, estTokens)
	if qErr != nil {
		lease.Release()
		if errors.Is(qErr, ErrUpstreamQuotaExceeded) {
			attempted[cand.ID] = struct{}{}
			if hasOtherCandidate(remaining, cand.ID) {
				return Candidate{}, nil, nil, false
			}
		}
		errType, errMsg := quotaGuardWSError(qWait, qReason, qErr)
		h.failWSClient(ctx, clientConn, errType, errMsg)
		return Candidate{}, nil, nil, true
	}
	return cand, lease, qResv, false
}

func (s *attemptSession) handleCapacityError(fallbackCand Candidate, retryAfter time.Duration, err error) {
	if errors.Is(err, ErrUpstreamCapacity) {
		s.w.Header().Set("Retry-After", strconv.Itoa(max(int(math.Ceil(retryAfter.Seconds())), 1)))
		s.h.recordFailedUsage(s.reqID, s.caller, fallbackCand, s.in.Proto, protocol.AttemptOutcome{
			Result: protocol.Result{StatusCode: http.StatusTooManyRequests},
		}, FailureDecision{Reason: "upstream_capacity_limit"}, s.failoverCount, true)
		writeJSONError(s.w, http.StatusTooManyRequests, "upstream_capacity_limit", ErrUpstreamCapacity.Error())
		return
	}
	s.settleObservedOrEstimated(fallbackCand, protocol.Usage{})
	s.h.recordFailedUsage(s.reqID, s.caller, fallbackCand, s.in.Proto, protocol.AttemptOutcome{}, FailureDecision{Reason: "client_canceled"}, s.failoverCount, true)
}

func (h *Handler) shouldContinueWSDial(ctx context.Context, clientConn *websocket.Conn, ordered []Candidate, attempted, skipped map[string]struct{}, estTokens int64, cand Candidate, dec FailureDecision, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if dec.SkipSameProvider {
		skipped[cand.ProviderID] = struct{}{}
	}
	if dec.ShouldContinue() && h.hasQuotaEligibleCandidate(ordered, attempted, skipped, estTokens) {
		return true
	}
	h.failWSClient(ctx, clientConn, "upstream_error", fmt.Sprintf("upstream WebSocket handshake failed: %s", h.cleanError(err)))
	return false
}

func (h *Handler) hasQuotaEligibleCandidate(ordered []Candidate, attempted, skipped map[string]struct{}, estTokens int64) bool {
	rem := filterViableCandidates(ordered, attempted, skipped)
	if len(rem) == 0 {
		return false
	}
	elig, _, _, err := h.quota.FilterEligible(rem, estTokens)
	return err == nil && len(elig) > 0
}

func (h *Handler) failWSClient(ctx context.Context, clientConn *websocket.Conn, errType, msg string) {
	wCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_ = protocol.WriteWebSocketError(wCtx, clientConn, errType, msg)
	_ = clientConn.CloseNow()
}
