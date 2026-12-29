package gateway

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/futuretea/tea-ai/internal/catalog"
	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/protocol"
	"github.com/futuretea/tea-ai/internal/store"
)

var (
	ErrConcurrencyLimit = errors.New("client key concurrency limit exceeded")
	ErrBudgetExceeded   = errors.New("client key budget limit exceeded")
	ErrBudgetStoreDown  = errors.New("budget store unavailable (fail-closed)")
)

// CallerIdentity identifies the authenticated caller for a gateway request.
type CallerIdentity struct {
	IsLocalDaemon bool
	Key           *store.ClientKey
}

func (c *CallerIdentity) ID() string {
	if c == nil || c.IsLocalDaemon || c.Key == nil {
		return "local"
	}
	return c.Key.ID
}

func (c *CallerIdentity) Role() string {
	if c == nil {
		return ""
	}
	if c.IsLocalDaemon {
		return "admin"
	}
	if c.Key != nil {
		return c.Key.Role
	}
	return ""
}

func (c *CallerIdentity) CanObserveAll() bool {
	role := c.Role()
	return role == "admin" || role == "readonly"
}

func (c *CallerIdentity) CanGenerate() bool {
	if c == nil {
		return false
	}
	if c.IsLocalDaemon {
		return true
	}
	if c.Key == nil {
		return false
	}
	return c.Key.Role == "user" || c.Key.Role == "admin"
}

// ResolveModelForCaller applies per-key model aliases and verifies AllowedModels.
// Handles thinking suffixes cleanly on both caller input and alias target.
func ResolveModelForCaller(caller *CallerIdentity, rawModel string) (string, bool) {
	if caller == nil || caller.IsLocalDaemon || caller.Key == nil {
		return rawModel, true
	}
	ref, ok := resolveModelRefForCaller(caller, rawModel)
	if !ok {
		return "", false
	}
	return ref.Base + ref.RawSuffix, true
}

func resolveModelRefForCaller(caller *CallerIdentity, rawModel string) (protocol.ModelRef, bool) {
	ref := protocol.ParseModelRef(rawModel)
	if caller == nil || caller.IsLocalDaemon || caller.Key == nil {
		return ref, true
	}
	target := ref.Base
	targetThinking := ref.Thinking
	targetSuffix := ref.RawSuffix
	if alias, ok := caller.Key.ModelAliases[ref.Base]; ok && strings.TrimSpace(alias) != "" {
		aRef := protocol.ParseModelRef(alias)
		target = aRef.Base
		if targetThinking == nil {
			targetThinking = aRef.Thinking
			targetSuffix = aRef.RawSuffix
		}
	}
	if !isModelAllowed(caller.Key.AllowedModels, target) {
		return protocol.ModelRef{}, false
	}
	return protocol.ModelRef{
		Base:      target,
		Thinking:  targetThinking,
		RawSuffix: targetSuffix,
	}, true
}

func filterModelsForCaller(caller *CallerIdentity, all []catalog.ModelEntry) []catalog.ModelEntry {
	if caller == nil || caller.IsLocalDaemon || caller.Key == nil || len(caller.Key.AllowedModels) == 0 {
		return all
	}
	out := make([]catalog.ModelEntry, 0, len(all))
	for _, m := range all {
		if isModelAllowed(caller.Key.AllowedModels, m.ID) {
			out = append(out, m)
		}
	}
	return out
}

func isModelAllowed(patterns []string, model string) bool {
	if len(patterns) == 0 {
		return true
	}
	for _, pat := range patterns {
		p := strings.TrimSpace(pat)
		if p == "" {
			continue
		}
		if p == "*" || p == model {
			return true
		}
		if prefix, ok := strings.CutSuffix(p, "*"); ok && strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

// BudgetReservation tracks an active in-flight budget & concurrency hold.
type BudgetReservation struct {
	KeyID     string
	EstTokens int64
	EstUSD    float64
	DayStamp  string
	settled   bool
}

type keyBudgetState struct {
	dayStamp       string
	monthStamp     string
	committed      store.WindowTotals
	loaded         bool
	inFlight       int
	reservedTokens int64
	reservedUSD    float64
}

// BudgetManager enforces atomic fail-closed multi-window (day/week/month/total)
// token and USD caps plus max_concurrency across concurrent goroutines with
// zero hot-path SQLite writes.
type BudgetManager struct {
	mu    sync.Mutex
	store *store.Store
	nowFn func() time.Time
	keys  map[string]*keyBudgetState
}

func NewBudgetManager(st *store.Store, nowFn func() time.Time) *BudgetManager {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &BudgetManager{
		store: st,
		nowFn: nowFn,
		keys:  make(map[string]*keyBudgetState),
	}
}

// Reserve atomically checks concurrency and multi-window budgets before forwarding.
func (b *BudgetManager) Reserve(key *store.ClientKey, estTokens int64, estUSD float64) (*BudgetReservation, error) {
	if b == nil || key == nil {
		return nil, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.nowFn().UTC()
	st, err := b.ensureLoadedLocked(key.ID, key.Limits.HasAnyBudget(), now)
	if err != nil {
		return nil, err
	}
	if key.Limits.MaxConcurrency > 0 && st.inFlight >= key.Limits.MaxConcurrency {
		return nil, ErrConcurrencyLimit
	}
	if key.Limits.HasAnyBudget() && exceedsBudget(st, key.Limits, estTokens, estUSD) {
		return nil, ErrBudgetExceeded
	}
	st.inFlight++
	st.reservedTokens += max(estTokens, 0)
	st.reservedUSD += maxFloat(estUSD, 0)
	return &BudgetReservation{
		KeyID:     key.ID,
		EstTokens: max(estTokens, 0),
		EstUSD:    maxFloat(estUSD, 0),
		DayStamp:  st.dayStamp,
	}, nil
}

// Settle releases the reservation and records actual spent tokens & USD in memory.
func (b *BudgetManager) Settle(res *BudgetReservation, actualTokens int64, actualUSD float64) {
	if b == nil || res == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if res.settled {
		return
	}
	res.settled = true
	st := b.keys[res.KeyID]
	if st == nil {
		return
	}
	st.inFlight = max(st.inFlight-1, 0)
	st.reservedTokens = max(st.reservedTokens-res.EstTokens, 0)
	st.reservedUSD = maxFloat(st.reservedUSD-res.EstUSD, 0)

	tok := max(actualTokens, 0)
	usd := maxFloat(actualUSD, 0)
	if tok == 0 && usd == 0 {
		return
	}
	now := b.nowFn().UTC()
	dayStamp := now.Format("2006-01-02")
	monthStamp := now.Format("2006-01")
	if st.dayStamp == dayStamp {
		st.committed.Day.Tokens += tok
		st.committed.Day.USD += usd
	}
	st.committed.Week.Tokens += tok
	st.committed.Week.USD += usd
	if st.monthStamp == monthStamp {
		st.committed.Month.Tokens += tok
		st.committed.Month.USD += usd
	}
	st.committed.Total.Tokens += tok
	st.committed.Total.USD += usd
}

// Snapshot returns current committed + reserved spend and in-flight count for keyID.
func (b *BudgetManager) Snapshot(keyID string) (store.WindowTotals, int) {
	if b == nil || keyID == "" {
		return store.WindowTotals{}, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.nowFn().UTC()
	st, err := b.ensureLoadedLocked(keyID, b.store != nil, now)
	if err != nil || st == nil {
		return store.WindowTotals{}, 0
	}
	return st.committed, st.inFlight
}

func (b *BudgetManager) ensureLoadedLocked(keyID string, needDB bool, now time.Time) (*keyBudgetState, error) {
	dayStamp := now.Format("2006-01-02")
	monthStamp := now.Format("2006-01")
	st := b.keys[keyID]
	if st == nil {
		st = &keyBudgetState{dayStamp: dayStamp, monthStamp: monthStamp}
		b.keys[keyID] = st
	}
	if !needDB {
		return st, nil
	}
	if st.loaded && st.dayStamp == dayStamp && st.monthStamp == monthStamp {
		return st, nil
	}
	if b.store == nil {
		return nil, ErrBudgetStoreDown
	}
	// Flush pending async usage on cold-load / rollover slow path so recent spend is never dropped.
	if err := b.store.Flush(); err != nil {
		return nil, ErrBudgetStoreDown
	}
	wt, err := b.store.KeyWindowTotals(keyID, now)
	if err != nil {
		return nil, ErrBudgetStoreDown
	}
	st.committed = wt
	st.dayStamp = dayStamp
	st.monthStamp = monthStamp
	st.loaded = true
	return st, nil
}

func exceedsBudget(st *keyBudgetState, lim store.KeyLimits, estTok int64, estUSD float64) bool {
	addTok := st.reservedTokens + max(estTok, 0)
	addUSD := st.reservedUSD + maxFloat(estUSD, 0)
	if overInt(st.committed.Day.Tokens+addTok, lim.DayTokens) ||
		overInt(st.committed.Week.Tokens+addTok, lim.WeekTokens) ||
		overInt(st.committed.Month.Tokens+addTok, lim.MonthTokens) ||
		overInt(st.committed.Total.Tokens+addTok, lim.TotalTokens) {
		return true
	}
	zeroEst := addUSD == 0
	return overFloat(st.committed.Day.USD+addUSD, lim.DayUSD, zeroEst) ||
		overFloat(st.committed.Week.USD+addUSD, lim.WeekUSD, zeroEst) ||
		overFloat(st.committed.Month.USD+addUSD, lim.MonthUSD, zeroEst) ||
		overFloat(st.committed.Total.USD+addUSD, lim.TotalUSD, zeroEst)
}

func overInt(used, capVal int64) bool {
	return capVal > 0 && used > capVal
}

func overFloat(used, capVal float64, rejectAtExact bool) bool {
	if capVal <= 0 {
		return false
	}
	if rejectAtExact {
		return used >= capVal-1e-9
	}
	return used > capVal+1e-9
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// EstimateMaxRequestUSD computes a conservative pre-request USD estimate from
// prompt token count using the highest candidate input rate (with a tiny floor
// when USD limits are active on unpriced models so concurrent requests cannot
// slip past an exhausted USD cap).
func EstimateMaxRequestUSD(cands []Candidate, estTokens int64) float64 {
	var maxInRate float64
	for _, c := range cands {
		price, _ := catalog.ResolvePricing(c.ModelID, c.Provider.Models)
		if price.Input > maxInRate {
			maxInRate = price.Input
		}
	}
	if maxInRate <= 0 {
		return 0.0001
	}
	est := float64(max(estTokens, 1)) * maxInRate / 1_000_000.0
	if est < 0.00001 {
		est = 0.00001
	}
	return est
}

// ComputeActualCostUSD computes request USD spend from catalog metadata and
// provider overrides. OutputTokens is already inclusive of ReasoningTokens across
// all 4 protocols, avoiding OpenAI double-billing while including Gemini thoughts.
func ComputeActualCostUSD(modelID string, p config.ProviderConfig, u protocol.Usage) float64 {
	price, _ := catalog.ResolvePricing(modelID, p.Models)
	total := (float64(u.InputTokens)*price.Input +
		float64(u.OutputTokens)*price.Output +
		float64(u.CacheReadTokens)*price.CacheRead +
		float64(u.CacheWriteTokens)*price.CacheWrite) / 1_000_000.0
	if total < 0 {
		return 0
	}
	return total
}

func estimateBlendedCost(modelID string, p config.ProviderConfig) float64 {
	price, known := catalog.ResolvePricing(modelID, p.Models)
	if !known {
		return 1e9
	}
	return (price.Input + 3*price.Output) / 4
}

func (b *BudgetManager) reserveForFrame(caller *CallerIdentity, frame []byte, cands []Candidate) (*BudgetReservation, int64, float64, string, string) {
	estTok := max(int64(len(frame)/4), 1)
	estUSD := EstimateMaxRequestUSD(cands, estTok)
	if caller == nil || caller.IsLocalDaemon || caller.Key == nil {
		return nil, estTok, estUSD, "", ""
	}
	resv, err := b.Reserve(caller.Key, estTok, estUSD)
	if err == nil {
		return resv, estTok, estUSD, "", ""
	}
	if errors.Is(err, ErrBudgetStoreDown) {
		return nil, 0, 0, "budget_store_unavailable", err.Error()
	}
	return nil, 0, 0, "budget_exceeded", err.Error()
}
