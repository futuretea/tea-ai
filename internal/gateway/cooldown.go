package gateway

import (
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
)

const (
	defaultCooldownBase          = 15 * time.Second
	defaultTransientCooldown     = 5 * time.Second
	defaultOverloadCooldown      = 30 * time.Second
	defaultModelNotFoundCooldown = 5 * time.Minute
	defaultAuthBillingFloor      = 5 * time.Minute
	disabledAccountCooldown      = 24 * time.Hour
	maxTransientCooldown         = 5 * time.Minute
	maxOverloadCooldown          = 10 * time.Minute
	maxModelNotFoundCooldown     = 60 * time.Minute
	maxRateLimitCooldown         = 30 * time.Minute
	maxExplicitResetCooldown     = 24 * time.Hour
	maxAuthBillingCooldown       = 60 * time.Minute
	maxBackoffShift              = 8
)

type cooldownRecord struct {
	until        time.Time
	backoffLevel int
	reason       string
	disabled     bool
	noProbe      bool
	cooledSeq    uint64
	recoveredSeq uint64
}

// CooldownStatus is an exported read-only snapshot of an active cooldown entry.
type CooldownStatus struct {
	Scope        string    `json:"scope"`
	Provider     string    `json:"provider"`
	KeyID        string    `json:"key_id"`
	Model        string    `json:"model,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	Disabled     bool      `json:"disabled,omitempty"`
	NoProbe      bool      `json:"no_probe,omitempty"`
	BackoffLevel int       `json:"backoff_level"`
	Until        time.Time `json:"until"`
}

// CooldownTracker maintains dual-layer (key and key/model) cooldown windows
// protected by monotonic ExecutionSeq watermarks against concurrent ABA races
// and same-window concurrent 429 backoff storms.
type CooldownTracker struct {
	mu        sync.Mutex
	seq       atomic.Uint64
	nowFn     func() time.Time
	jitterFn  func(time.Duration) time.Duration
	byKey     map[string]*cooldownRecord
	byModel   map[string]*cooldownRecord
	dirty     bool
	persister *debouncedJSONFile
}

func NewCooldownTracker(nowFn func() time.Time) *CooldownTracker {
	return NewCooldownTrackerWithPersistence("", nowFn, 0)
}

// NewCooldownTrackerWithPersistence creates a CooldownTracker backed by an
// optional atomic 0600 cooldowns.json file so long cooldowns and 24h account
// quarantines survive daemon restarts.
func NewCooldownTrackerWithPersistence(path string, nowFn func() time.Time, flushInterval time.Duration) *CooldownTracker {
	var jitter func(time.Duration) time.Duration
	if nowFn == nil {
		nowFn = time.Now
		jitter = cryptoPositiveJitter
	}
	if flushInterval <= 0 {
		flushInterval = defaultCooldownFlush
	}
	c := &CooldownTracker{nowFn: nowFn, jitterFn: jitter, byKey: make(map[string]*cooldownRecord), byModel: make(map[string]*cooldownRecord)}
	c.loadFromDisk(path)
	c.persister = newDebouncedJSONFile(path, flushInterval, c.marshalDirty, c.restoreDirty)
	return c
}

// SetJitterFunc configures a custom cooldown jitter hook (nil disables jitter).
func (c *CooldownTracker) SetJitterFunc(fn func(time.Duration) time.Duration) {
	c.mu.Lock()
	c.jitterFn = fn
	c.mu.Unlock()
}

func (c *CooldownTracker) NextSeq() uint64                 { return c.seq.Add(1) }
func keyScopeKey(provider, keyID string) string            { return provider + "\x00" + keyID }
func modelScopeKey(provider, keyID, model string) string   { return provider + "\x00" + keyID + "\x00" + model }
func matchFilter(val, want string) bool                    { return want == "" || val == want }

// IsCooling reports whether the given (provider, keyID, model) is currently
// cooled at either key or model layer, returning the latest expiry time.
func (c *CooldownTracker) IsCooling(provider, keyID, model string) (bool, time.Time, string) {
	cooling, until, reason, _ := c.IsCoolingDetailed(provider, keyID, model)
	return cooling, until, reason
}

// IsCoolingDetailed reports whether the given (provider, keyID, model) is
// cooled and whether it is hard-quarantined due to account suspension/TOS.
func (c *CooldownTracker) IsCoolingDetailed(provider, keyID, model string) (bool, time.Time, string, bool) {
	cooling, until, reason, disabled, _ := c.coolingState(provider, keyID, model)
	return cooling, until, reason, disabled
}

func (c *CooldownTracker) coolingState(provider, keyID, model string) (bool, time.Time, string, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowFn()

	var latest time.Time
	var reason string
	var disabled, noProbe bool
	if rec := c.byKey[keyScopeKey(provider, keyID)]; rec != nil && now.Before(rec.until) {
		latest, reason, disabled, noProbe = rec.until, rec.reason, rec.disabled, rec.noProbe || rec.disabled
	}
	if rec := c.byModel[modelScopeKey(provider, keyID, model)]; rec != nil && now.Before(rec.until) {
		if rec.until.After(latest) {
			latest, reason = rec.until, rec.reason
		}
		disabled = disabled || rec.disabled
		noProbe = noProbe || rec.noProbe || rec.disabled
	}
	return !latest.IsZero(), latest, reason, disabled, noProbe
}

// RecordFailure applies a failure decision using monotonic ExecutionSeq watermarks.
func (c *CooldownTracker) RecordFailure(provider, keyID, model string, seq uint64, decision FailureDecision, rc config.RoutingConfig, disableCooling bool) {
	if disableCooling || !decision.ShouldCooldown() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.nowFn()
	var rec *cooldownRecord
	switch decision.Scope {
	case ScopeKey:
		rec = ensureRecord(c.byKey, keyScopeKey(provider, keyID))
	case ScopeModel:
		rec = ensureRecord(c.byModel, modelScopeKey(provider, keyID, model))
	default:
		return
	}
	if seq > 0 && seq < rec.recoveredSeq {
		return
	}

	maxCap := cooldownCap(decision.Kind, decision.RetryAfter)
	if now.Before(rec.until) {
		extendSameWindow(rec, now, seq, decision, maxCap)
		c.markDirtyLocked()
		return
	}
	escalateWindow(rec, now, seq, decision, rc, maxCap, c.jitterFn)
	c.markDirtyLocked()
}

func minSameWindowFloor(kind CooldownKind) time.Duration {
	switch kind {
	case KindDisabled:
		return disabledAccountCooldown
	case KindAuthBilling:
		return defaultAuthBillingFloor
	default:
		return 0
	}
}

func extendSameWindow(rec *cooldownRecord, now time.Time, seq uint64, decision FailureDecision, maxCap time.Duration) {
	if decision.Kind == KindDisabled {
		rec.disabled = true
	}
	rec.noProbe = rec.noProbe || shouldBlockProbing(decision)
	extDur := maxDuration(minSameWindowFloor(decision.Kind), minDuration(decision.RetryAfter, maxCap))
	if ext := now.Add(extDur); extDur > 0 && ext.After(rec.until) {
		rec.until = ext
	}
	rec.cooledSeq = max(rec.cooledSeq, seq)
	if decision.Reason != "" && (!rec.disabled || decision.Kind == KindDisabled) {
		rec.reason = decision.Reason
	}
}

func escalateWindow(rec *cooldownRecord, now time.Time, seq uint64, decision FailureDecision, rc config.RoutingConfig, maxCap time.Duration, jitterFn func(time.Duration) time.Duration) {
	rec.backoffLevel++
	delay := computeBackoffDelay(decision, rec.backoffLevel, rc, maxCap)
	if jitterFn != nil && (decision.Kind == KindOverload || decision.Kind == KindRateLimit) {
		delay = minDuration(delay+jitterFn(delay), maxCap)
	}
	rec.until = now.Add(delay)
	rec.disabled = decision.Kind == KindDisabled
	rec.noProbe = shouldBlockProbing(decision)
	if seq > rec.cooledSeq {
		rec.cooledSeq = seq
	}
	rec.reason = decision.Reason
}

// RecordSuccess clears key-level and the specific model-level cooldown only if
// the attempt seq is at least as recent as the recorded cooledSeq watermark.
// Other sibling models on the same key keep their model-level cooldown intact.
func (c *CooldownTracker) RecordSuccess(provider, keyID, model string, seq uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	changed := clearRecordIfFresh(c.byKey, keyScopeKey(provider, keyID), seq)
	changed = clearRecordIfFresh(c.byModel, modelScopeKey(provider, keyID, model), seq) || changed
	if changed {
		c.markDirtyLocked()
	}
}

func clearRecordIfFresh(m map[string]*cooldownRecord, k string, seq uint64) bool {
	rec := m[k]
	if rec == nil || (seq > 0 && seq < rec.cooledSeq) {
		return false
	}
	wasCooling := rec.backoffLevel > 0 || !rec.until.IsZero()
	rec.until = time.Time{}
	rec.backoffLevel = 0
	rec.reason = ""
	rec.disabled = false
	rec.noProbe = false
	if wasCooling && seq > rec.recoveredSeq {
		rec.recoveredSeq = seq
	}
	return wasCooling
}

// Reset clears active cooldowns matching optional filters (empty means wildcard)
// and bumps recoveredSeq so pre-reset in-flight failures cannot re-cool them.
func (c *CooldownTracker) Reset(provider, keyID, model string) int {
	c.mu.Lock()
	defer c.mu.Unlock()

	watermark := c.NextSeq()
	now := c.nowFn()
	cleared := 0

	if model == "" {
		cleared += resetScopeMap(c.byKey, now, watermark, func(parts []string) bool {
			return matchFilter(parts[0], provider) && matchFilter(parts[1], keyID)
		})
	}
	cleared += resetScopeMap(c.byModel, now, watermark, func(parts []string) bool {
		return matchFilter(parts[0], provider) && matchFilter(parts[1], keyID) && matchFilter(parts[2], model)
	})
	if cleared > 0 {
		c.markDirtyLocked()
	}
	return cleared
}

func resetScopeMap(m map[string]*cooldownRecord, now time.Time, watermark uint64, match func([]string) bool) int {
	cleared := 0
	for k, rec := range m {
		if !match(strings.Split(k, "\x00")) {
			continue
		}
		if now.Before(rec.until) {
			cleared++
		}
		rec.until = time.Time{}
		rec.backoffLevel = 0
		rec.reason = ""
		rec.disabled = false
		rec.noProbe = false
		rec.recoveredSeq = watermark
	}
	return cleared
}

// Snapshot returns all currently active cooldown entries sorted deterministically.
func (c *CooldownTracker) Snapshot() []CooldownStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked(c.nowFn())
}

func (c *CooldownTracker) snapshotLocked(now time.Time) []CooldownStatus {
	out := make([]CooldownStatus, 0)
	appendActive := func(m map[string]*cooldownRecord, scope string) {
		for k, rec := range m {
			if !now.Before(rec.until) {
				continue
			}
			p := strings.Split(k, "\x00")
			st := CooldownStatus{
				Scope: scope, Provider: p[0], KeyID: p[1], Reason: rec.reason,
				Disabled: rec.disabled, NoProbe: rec.noProbe, BackoffLevel: rec.backoffLevel, Until: rec.until,
			}
			if scope == "model" {
				st.Model = p[2]
			}
			out = append(out, st)
		}
	}
	appendActive(c.byKey, "key")
	appendActive(c.byModel, "model")
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		if out[i].KeyID != out[j].KeyID {
			return out[i].KeyID < out[j].KeyID
		}
		return out[i].Model < out[j].Model
	})
	return out
}

func ensureRecord(m map[string]*cooldownRecord, k string) *cooldownRecord {
	if rec := m[k]; rec != nil {
		return rec
	}
	rec := &cooldownRecord{}
	m[k] = rec
	return rec
}

func cooldownCap(kind CooldownKind, explicitRetryAfter time.Duration) time.Duration {
	switch kind {
	case KindDisabled:
		return disabledAccountCooldown
	case KindAuthBilling:
		return maxAuthBillingCooldown
	case KindRateLimit:
		if explicitRetryAfter > maxRateLimitCooldown {
			return minDuration(explicitRetryAfter, maxExplicitResetCooldown)
		}
		return maxRateLimitCooldown
	case KindOverload:
		return maxOverloadCooldown
	case KindModelNotFound:
		return maxModelNotFoundCooldown
	default:
		return maxTransientCooldown
	}
}

func computeBackoffDelay(decision FailureDecision, level int, rc config.RoutingConfig, maxCap time.Duration) time.Duration {
	if decision.Kind == KindDisabled {
		return maxDuration(disabledAccountCooldown, minDuration(decision.RetryAfter, maxExplicitResetCooldown))
	}
	base := minDuration(resolveBaseDelay(decision.Kind, rc), maxCap)
	shift := clampShift(level - 1)
	delay := base << shift
	if delay <= 0 || delay > maxCap {
		delay = maxCap
	}
	if decision.RetryAfter > delay {
		delay = decision.RetryAfter
	}
	return minDuration(delay, maxCap)
}

func resolveBaseDelay(kind CooldownKind, rc config.RoutingConfig) time.Duration {
	switch kind {
	case KindTransient:
		if rc.TransientCooldownSeconds > 0 {
			return time.Duration(rc.TransientCooldownSeconds) * time.Second
		}
		return defaultTransientCooldown
	case KindOverload:
		return defaultOverloadCooldown
	case KindModelNotFound:
		return defaultModelNotFoundCooldown
	case KindDisabled:
		return disabledAccountCooldown
	default:
		base := defaultCooldownBase
		if rc.CooldownBaseSeconds > 0 {
			base = time.Duration(rc.CooldownBaseSeconds) * time.Second
		}
		if kind == KindAuthBilling && base < defaultAuthBillingFloor {
			return defaultAuthBillingFloor
		}
		return base
	}
}

func clampShift(shift int) int { return min(max(shift, 0), maxBackoffShift) }
