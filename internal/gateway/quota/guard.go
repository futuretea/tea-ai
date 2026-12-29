package quota

import (
	"errors"
	"sync"
	"time"
)

const rolling5hWindow = 5 * time.Hour

var (
	// ErrQuotaExceeded indicates all viable upstream accounts reached their
	// configured local 5h/24h soft quota guard caps.
	ErrQuotaExceeded = errors.New("all upstream accounts reached configured 5h/24h quota guard limits")
	// ErrQuotaStoreDown indicates the backing SQLite ledger failed while loading
	// persisted upstream quota totals (fail-closed).
	ErrQuotaStoreDown = errors.New("upstream quota store unavailable (fail-closed)")
)

// WindowSnapshot carries persisted upstream usage totals loaded on cold start.
type WindowSnapshot struct {
	Recent5h    []time.Time
	DayRequests int64
	DayTokens   int64
}

// Loader fetches persisted rolling-5h and UTC-day usage for one (provider, keyID).
type Loader func(provider, keyID string, now time.Time) (WindowSnapshot, error)

// Target describes one upstream account slot's optional soft quota caps.
type Target struct {
	ProviderID    string
	KeyID         string
	Max5hRequests int
	MaxRPD        int
	MaxDayTokens  int64
}

func (t Target) hasQuota() bool {
	return t.Max5hRequests > 0 || t.MaxRPD > 0 || t.MaxDayTokens > 0
}

// Reservation holds an atomic in-flight quota reservation for one upstream call.
type Reservation struct {
	guard     *Guard
	key       string
	estTokens int64
	settled   bool
}

// Settle releases the in-flight hold and commits actual consumption when consumed
// is true (i.e., the request was dispatched to upstream). Idempotent and nil-safe.
func (r *Reservation) Settle(consumed bool, actualTokens int64) {
	if r == nil || r.guard == nil {
		return
	}
	r.guard.settle(r, consumed, actualTokens)
}

type accountState struct {
	dayStamp       string
	loaded         bool
	recent5h       []time.Time
	dayRequests    int64
	dayTokens      int64
	inFlight       int
	reservedTokens int64
}

// Guard enforces per-(provider, key_id) rolling 5h request caps, UTC daily
// request caps (RPD), and UTC daily token soft caps with atomic Reserve-Settle
// semantics and optional SQLite cold-load persistence.
type Guard struct {
	mu     sync.Mutex
	nowFn  func() time.Time
	loader Loader
	slots  map[string]*accountState
}

// New creates a new upstream quota guard. loader may be nil for pure in-memory tracking.
func New(loader Loader, nowFn func() time.Time) *Guard {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Guard{
		nowFn:  nowFn,
		loader: loader,
		slots:  make(map[string]*accountState),
	}
}

// FilterEligible returns the indices of targets currently under their configured
// soft quota caps. When no target is eligible, returns the shortest recovery
// Retry-After duration and blocking reason across rejected targets.
func (g *Guard) FilterEligible(targets []Target, estTokens int64) (eligible []int, retryAfter time.Duration, reason string, err error) {
	if len(targets) == 0 {
		return nil, 0, "", ErrQuotaExceeded
	}
	if g == nil || !anyTargetHasQuota(targets) {
		return allIndices(len(targets)), 0, "", nil
	}
	est := max(estTokens, 0)
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.nowFn().UTC()

	var bestWait time.Duration
	var bestReason string
	var storeErr error
	for i, t := range targets {
		ok, wait, blockReason, loadErr := g.evalTargetLocked(t, est, now)
		if loadErr != nil {
			storeErr = loadErr
			continue
		}
		if ok {
			eligible = append(eligible, i)
			continue
		}
		bestWait, bestReason = pickShorterWait(bestWait, bestReason, wait, blockReason)
	}
	return resolveFilterOutcome(eligible, bestWait, bestReason, storeErr)
}

func pickShorterWait(curWait time.Duration, curReason string, nextWait time.Duration, nextReason string) (time.Duration, string) {
	if curWait == 0 || nextWait < curWait {
		return nextWait, nextReason
	}
	return curWait, curReason
}

func resolveFilterOutcome(eligible []int, bestWait time.Duration, bestReason string, storeErr error) ([]int, time.Duration, string, error) {
	if len(eligible) > 0 {
		return eligible, 0, "", nil
	}
	if bestWait == 0 && storeErr != nil {
		return nil, 0, "quota_store_unavailable", ErrQuotaStoreDown
	}
	return nil, max(bestWait, time.Second), bestReason, ErrQuotaExceeded
}

func (g *Guard) evalTargetLocked(t Target, est int64, now time.Time) (bool, time.Duration, string, error) {
	if !t.hasQuota() {
		return true, 0, "", nil
	}
	st, err := g.ensureLoadedLocked(t, now)
	if err != nil {
		return false, 0, "", err
	}
	wait, reason := checkTargetQuota(t, st, est, now)
	return wait == 0, wait, reason, nil
}

// ReserveOne atomically verifies and reserves soft quota capacity for one target.
// Returns (nil, 0, "", nil) when the target configures no soft quota limits.
func (g *Guard) ReserveOne(t Target, estTokens int64) (*Reservation, time.Duration, string, error) {
	if g == nil || !t.hasQuota() {
		return nil, 0, "", nil
	}
	est := max(estTokens, 0)
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.nowFn().UTC()

	st, err := g.ensureLoadedLocked(t, now)
	if err != nil {
		return nil, 0, "quota_store_unavailable", ErrQuotaStoreDown
	}
	if wait, reason := checkTargetQuota(t, st, est, now); wait > 0 {
		return nil, max(wait, time.Second), reason, ErrQuotaExceeded
	}
	st.inFlight++
	st.reservedTokens += est
	return &Reservation{guard: g, key: slotKey(t.ProviderID, t.KeyID), estTokens: est}, 0, "", nil
}

func (g *Guard) settle(r *Reservation, consumed bool, actualTokens int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.settled {
		return
	}
	r.settled = true
	st := g.slots[r.key]
	if st == nil {
		return
	}
	st.inFlight = max(st.inFlight-1, 0)
	st.reservedTokens = max(st.reservedTokens-r.estTokens, 0)
	if !consumed {
		return
	}
	now := g.nowFn().UTC()
	st.recent5h = append(prune5h(st.recent5h, now), now)
	today := utcDayStamp(now)
	if st.dayStamp != today {
		st.dayStamp = today
		st.dayRequests = 0
		st.dayTokens = 0
	}
	st.dayRequests++
	st.dayTokens += max(actualTokens, 0)
}

func (g *Guard) ensureLoadedLocked(t Target, now time.Time) (*accountState, error) {
	k := slotKey(t.ProviderID, t.KeyID)
	today := utcDayStamp(now)
	st := g.slots[k]
	if st == nil {
		st = &accountState{dayStamp: today}
		g.slots[k] = st
	}
	if st.loaded {
		if st.dayStamp != today {
			st.dayRequests = 0
			st.dayTokens = 0
			st.dayStamp = today
		}
		st.recent5h = prune5h(st.recent5h, now)
		return st, nil
	}
	if g.loader == nil {
		st.recent5h = prune5h(st.recent5h, now)
		st.loaded = true
		return st, nil
	}
	snap, err := g.loader(t.ProviderID, t.KeyID, now)
	if err != nil {
		return nil, err
	}
	st.recent5h = prune5h(snap.Recent5h, now)
	st.dayRequests = snap.DayRequests
	st.dayTokens = snap.DayTokens
	st.dayStamp = today
	st.loaded = true
	return st, nil
}

func checkTargetQuota(t Target, st *accountState, estTokens int64, now time.Time) (time.Duration, string) {
	var wait time.Duration
	var reason string
	if t.Max5hRequests > 0 && len(st.recent5h)+st.inFlight >= t.Max5hRequests {
		w := compute5hWait(st.recent5h, st.inFlight, t.Max5hRequests, now)
		wait, reason = w, "max_5h_requests"
	}
	if t.MaxRPD > 0 && st.dayRequests+int64(st.inFlight) >= int64(t.MaxRPD) {
		if w := untilNextUTCMidnight(now); w > wait {
			wait, reason = w, "max_rpd"
		}
	}
	if t.MaxDayTokens > 0 && exceedsDayTokens(st.dayTokens+st.reservedTokens, estTokens, t.MaxDayTokens) {
		if w := untilNextUTCMidnight(now); w > wait {
			wait, reason = w, "max_day_tokens"
		}
	}
	return wait, reason
}

func exceedsDayTokens(used, est, capVal int64) bool {
	return used >= capVal || used+est > capVal
}

func compute5hWait(timestamps []time.Time, inFlight, limit int, now time.Time) time.Duration {
	needExpire := len(timestamps) + inFlight - limit + 1
	if needExpire <= 0 {
		return time.Second
	}
	idx := needExpire - 1
	if idx >= len(timestamps) {
		return 5 * time.Second
	}
	return max(timestamps[idx].Add(rolling5hWindow).Sub(now), time.Second)
}

func untilNextUTCMidnight(now time.Time) time.Duration {
	utc := now.UTC()
	next := time.Date(utc.Year(), utc.Month(), utc.Day()+1, 0, 0, 0, 0, time.UTC)
	return max(next.Sub(utc), time.Second)
}

func prune5h(ts []time.Time, now time.Time) []time.Time {
	cutoff := now.Add(-rolling5hWindow)
	idx := 0
	for idx < len(ts) && !ts[idx].After(cutoff) {
		idx++
	}
	if idx == 0 {
		return ts
	}
	return append(ts[:0], ts[idx:]...)
}

func anyTargetHasQuota(targets []Target) bool {
	for _, t := range targets {
		if t.hasQuota() {
			return true
		}
	}
	return false
}

func allIndices(n int) []int {
	out := make([]int, n)
	for i := range n {
		out[i] = i
	}
	return out
}

func utcDayStamp(now time.Time) string    { return now.UTC().Format("2006-01-02") }
func slotKey(provider, keyID string) string { return provider + "\x00" + keyID }
