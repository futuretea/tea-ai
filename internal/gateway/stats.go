package gateway

import (
	"math"
	"sync"
	"time"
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
