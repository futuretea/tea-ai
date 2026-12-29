package gateway

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/protocol"
)

// DefaultResponseHeaderTimeout bounds dead/hung upstreams that never return
// HTTP response headers while giving slow-thinking models 5 minutes before headers.
const DefaultResponseHeaderTimeout = 300 * time.Second

// Candidate represents a single concrete (provider, model, key) routing target.
type Candidate struct {
	ID               string
	ProviderID       string
	KeyID            string
	ModelID          string
	APIKeyRef        string
	Weight           int
	Priority         int
	ProxyURL         string
	DisableCooling   bool
	MaxConcurrency        int
	MaxRPM                int
	AccountsAtOnce        int
	MinIntervalMs         int
	Max5hRequests, MaxRPD int
	MaxDayTokens          int64
	TLSFingerprint        string
	CostPerMTok           float64
	UpstreamProtocol protocol.Protocol
	Provider         config.ProviderConfig
}

// Router orders candidate lists according to priority buckets, strategy,
// cooldown filtering, and session affinity promotion.
type Router struct {
	mu       sync.Mutex
	lastID   map[string]string
	wrrState map[string]map[string]int
}

func NewRouter() *Router {
	return &Router{
		lastID:   make(map[string]string),
		wrrState: make(map[string]map[string]int),
	}
}

// Order builds the ordered failover sequence for a request:
//  1. Healthy candidates partitioned by Priority descending, each tier ordered
//     by the configured strategy (`order`, `rotate`, `weight`, `usage`,
//     `cheapest`, `fastest`, `drain`).
//  2. If affinityTarget matches a healthy candidate, it is promoted to index 0
//     while preserving the remaining failover tail.
//  3. If ALL candidates are cooling, returns the single earliest-recovering
//     candidate as a last-resort probe so traffic does not deadlock.
func (r *Router) Order(
	scope string,
	strategy string,
	candidates []Candidate,
	cooldown *CooldownTracker,
	stats *RoutingStats,
	affinityTarget string,
) []Candidate {
	return r.orderCandidates(scope, strategy, candidates, cooldown, stats, affinityTarget, true)
}

// OrderReadOnly returns the ordered candidate list without mutating rotation or
// smooth-WRR cursor state (used for auxiliary non-generation calls like count_tokens).
func (r *Router) OrderReadOnly(
	scope string,
	strategy string,
	candidates []Candidate,
	cooldown *CooldownTracker,
	stats *RoutingStats,
	affinityTarget string,
) []Candidate {
	return r.orderCandidates(scope, strategy, candidates, cooldown, stats, affinityTarget, false)
}

func (r *Router) orderCandidates(
	scope string,
	strategy string,
	candidates []Candidate,
	cooldown *CooldownTracker,
	stats *RoutingStats,
	affinityTarget string,
	allowMutate bool,
) []Candidate {
	if len(candidates) == 0 {
		return nil
	}
	healthy, earliestCooling := partitionByHealth(candidates, cooldown)
	if len(healthy) == 0 {
		if earliestCooling != nil {
			return []Candidate{*earliestCooling}
		}
		return nil
	}

	strat := strings.ToLower(strings.TrimSpace(strategy))
	pinnedHealthy := hasCandidateID(healthy, affinityTarget)
	tiers := groupByPriorityDesc(healthy)
	ordered := make([]Candidate, 0, len(healthy))
	for idx, tier := range tiers {
		tierScope := fmt.Sprintf("%s#p%d", scope, tier[0].Priority)
		mutate := allowMutate && !pinnedHealthy && idx == 0
		ordered = append(ordered, r.orderTier(tierScope, strat, tier, stats, mutate)...)
	}
	if pinnedHealthy {
		ordered = promoteCandidate(ordered, affinityTarget)
	}
	return ordered
}

func hasCandidateID(list []Candidate, id string) bool {
	if id == "" {
		return false
	}
	for _, c := range list {
		if c.ID == id {
			return true
		}
	}
	return false
}

func partitionByHealth(candidates []Candidate, cooldown *CooldownTracker) ([]Candidate, *Candidate) {
	if cooldown == nil {
		return append([]Candidate(nil), candidates...), nil
	}
	var healthy []Candidate
	var earliest *Candidate
	var earliestUntil time.Time

	for i := range candidates {
		c := candidates[i]
		cooling, until, _, disabled, noProbe := cooldown.coolingState(c.ProviderID, c.KeyID, c.ModelID)
		if !cooling {
			healthy = append(healthy, c)
			continue
		}
		if disabled || noProbe {
			// Hard-quarantined accounts (TOS/suspension, risk control, WAF, auth/billing,
			// or explicit long-window quota exhaustion) are never last-resort probed.
			continue
		}
		if earliest == nil || until.Before(earliestUntil) {
			cp := c
			earliest = &cp
			earliestUntil = until
		}
	}
	return healthy, earliest
}

func groupByPriorityDesc(candidates []Candidate) [][]Candidate {
	byPrio := make(map[int][]Candidate)
	var prios []int
	for _, c := range candidates {
		if _, ok := byPrio[c.Priority]; !ok {
			prios = append(prios, c.Priority)
		}
		byPrio[c.Priority] = append(byPrio[c.Priority], c)
	}
	sort.Slice(prios, func(i, j int) bool { return prios[i] > prios[j] })
	tiers := make([][]Candidate, 0, len(prios))
	for _, p := range prios {
		tiers = append(tiers, byPrio[p])
	}
	return tiers
}

func (r *Router) orderTier(scope, strategy string, tier []Candidate, stats *RoutingStats, mutate bool) []Candidate {
	if len(tier) <= 1 {
		return tier
	}
	switch strategy {
	case "rotate":
		return r.orderRotate(scope, tier, mutate)
	case "weight":
		return r.orderSmoothWRR(scope, tier, mutate)
	case "usage":
		return orderByUsage(tier, stats)
	case "cheapest":
		return orderByCheapest(tier)
	case "fastest":
		return orderByFastest(tier, stats)
	case "drain", "order", "":
		return append([]Candidate(nil), tier...)
	default:
		return append([]Candidate(nil), tier...)
	}
}

// orderRotate picks the next candidate strictly greater than the last served ID
// in sorted ID order (wrapping around), avoiding starvation when cooled nodes
// dynamically shrink the active candidate set.
func (r *Router) orderRotate(scope string, tier []Candidate, mutate bool) []Candidate {
	sorted := append([]Candidate(nil), tier...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })

	r.mu.Lock()
	last := r.lastID[scope]
	start := 0
	for i, c := range sorted {
		if c.ID > last {
			start = i
			break
		}
	}
	if mutate {
		r.lastID[scope] = sorted[start].ID
	}
	r.mu.Unlock()

	out := make([]Candidate, 0, len(sorted))
	out = append(out, sorted[start:]...)
	out = append(out, sorted[:start]...)
	return out
}

// orderSmoothWRR executes Nginx-style Smooth Weighted Round-Robin while
// preserving accumulated credits for temporarily cooled/excluded candidates.
func (r *Router) orderSmoothWRR(scope string, tier []Candidate, mutate bool) []Candidate {
	r.mu.Lock()
	credits := r.wrrState[scope]
	if credits == nil {
		credits = make(map[string]int, len(tier))
		r.wrrState[scope] = credits
	}
	snapshot := make(map[string]int, len(tier))
	totalWeight := 0
	bestIdx := 0
	for i, c := range tier {
		w := effectiveWeight(c.Weight)
		totalWeight += w
		projected := credits[c.ID] + w
		snapshot[c.ID] = projected
		if projected > snapshot[tier[bestIdx].ID] {
			bestIdx = i
		}
	}
	winner := tier[bestIdx]
	if mutate {
		for _, c := range tier {
			credits[c.ID] = snapshot[c.ID]
		}
		credits[winner.ID] -= totalWeight
		snapshot[winner.ID] = credits[winner.ID]
	} else {
		snapshot[winner.ID] -= totalWeight
	}
	r.mu.Unlock()

	out := make([]Candidate, 0, len(tier))
	out = append(out, winner)
	rest := make([]Candidate, 0, len(tier)-1)
	for i, c := range tier {
		if i != bestIdx {
			rest = append(rest, c)
		}
	}
	sort.SliceStable(rest, func(i, j int) bool {
		return snapshot[rest[i].ID] > snapshot[rest[j].ID]
	})
	return append(out, rest...)
}

func effectiveWeight(w int) int {
	if w <= 0 {
		return 1
	}
	return w
}

func orderByUsage(tier []Candidate, stats *RoutingStats) []Candidate {
	out := append([]Candidate(nil), tier...)
	if stats == nil {
		return out
	}
	loads := make(map[string]float64, len(out))
	for _, c := range out {
		loads[c.ID] = stats.DecayedTokens(c.ID)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return loads[out[i].ID] < loads[out[j].ID]
	})
	return out
}

func orderByCheapest(tier []Candidate) []Candidate {
	out := append([]Candidate(nil), tier...)
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].CostPerMTok < out[j].CostPerMTok
	})
	return out
}

func orderByFastest(tier []Candidate, stats *RoutingStats) []Candidate {
	out := append([]Candidate(nil), tier...)
	if stats == nil {
		return out
	}
	ttft := make(map[string]float64, len(out))
	probeIdx := -1
	for i, c := range out {
		ms, has, needsProbe := stats.TTFTSnapshot(c.ID)
		if !has {
			ttft[c.ID] = 1e12
		} else {
			ttft[c.ID] = ms
		}
		if needsProbe && probeIdx == -1 {
			probeIdx = i
		}
	}
	if probeIdx >= 0 {
		probe := out[probeIdx]
		rest := make([]Candidate, 0, len(out)-1)
		rest = append(rest, out[:probeIdx]...)
		rest = append(rest, out[probeIdx+1:]...)
		sort.SliceStable(rest, func(i, j int) bool { return ttft[rest[i].ID] < ttft[rest[j].ID] })
		return append([]Candidate{probe}, rest...)
	}
	sort.SliceStable(out, func(i, j int) bool { return ttft[out[i].ID] < ttft[out[j].ID] })
	return out
}

func promoteCandidate(list []Candidate, targetID string) []Candidate {
	idx := -1
	for i, c := range list {
		if c.ID == targetID {
			idx = i
			break
		}
	}
	if idx <= 0 {
		return list
	}
	out := make([]Candidate, 0, len(list))
	out = append(out, list[idx])
	out = append(out, list[:idx]...)
	out = append(out, list[idx+1:]...)
	return out
}

// ProxyPool isolates outbound HTTP clients per (proxy_url, scope) via foundation.OutboundClientPool.
type ProxyPool = foundation.OutboundClientPool

// NewProxyPool returns a proxy/account-isolated HTTP client pool applying gateway
// transport limits while preserving any caller-supplied custom base *http.Client Transport.
func NewProxyPool(base *http.Client) *ProxyPool {
	return newGatewayProxyPool(base, func() time.Duration { return DefaultResponseHeaderTimeout })
}

func newGatewayProxyPool(base *http.Client, headerTimeoutFn func() time.Duration) *ProxyPool {
	if headerTimeoutFn == nil {
		headerTimeoutFn = func() time.Duration { return DefaultResponseHeaderTimeout }
	}
	if base == nil {
		base = foundation.DefaultOutboundHTTPClient(0)
	}
	return foundation.NewOutboundClientPool(base, func(proxyKey string) foundation.HTTPClientOptions {
		return foundation.HTTPClientOptions{
			ResponseHeaderTimeout: headerTimeoutFn(),
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConns:          128,
			MaxIdleConnsPerHost:   64,
			ProxyURL:              proxyKey,
		}
	})
}

func resolveResponseHeaderTimeout(cfg *config.Config) time.Duration {
	if cfg == nil || cfg.Routing.ResponseHeaderTimeoutSeconds == 0 {
		return DefaultResponseHeaderTimeout
	}
	if cfg.Routing.ResponseHeaderTimeoutSeconds < 0 {
		return 0
	}
	return time.Duration(cfg.Routing.ResponseHeaderTimeoutSeconds) * time.Second
}

func resolveQueueTimeout(cfg *config.Config) time.Duration {
	if cfg == nil || cfg.Routing.QueueTimeoutSeconds <= 0 {
		return DefaultQueueTimeout
	}
	return time.Duration(cfg.Routing.QueueTimeoutSeconds) * time.Second
}
