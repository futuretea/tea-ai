package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
	"github.com/futuretea/tea-ai/internal/foundation"
	"github.com/futuretea/tea-ai/internal/protocol"
)

func TestRouterRotateIDSuccessorAndSmoothWRRCreditPreservation(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ct := NewCooldownTracker(func() time.Time { return now })
	router := NewRouter()

	cands := []Candidate{
		{ID: "p/m#k1", ProviderID: "p", KeyID: "k1", ModelID: "m", Weight: 2},
		{ID: "p/m#k2", ProviderID: "p", KeyID: "k2", ModelID: "m", Weight: 1},
		{ID: "p/m#k3", ProviderID: "p", KeyID: "k3", ModelID: "m", Weight: 1},
	}

	// ID-successor rotate: k1 -> k2; then cool k2 -> next must be k3 (no starvation).
	o1 := router.Order("grp:r", "rotate", cands, ct, nil, "")
	o2 := router.Order("grp:r", "rotate", cands, ct, nil, "")
	if o1[0].KeyID != "k1" || o2[0].KeyID != "k2" {
		t.Fatalf("rotate sequence = %s,%s, want k1,k2", o1[0].KeyID, o2[0].KeyID)
	}
	ct.RecordFailure("p", "k2", "m", ct.NextSeq(), ClassifyTransportError("temp"), config.RoutingConfig{}, false)
	o3 := router.Order("grp:r", "rotate", cands, ct, nil, "")
	o4 := router.Order("grp:r", "rotate", cands, ct, nil, "")
	if o3[0].KeyID != "k3" || o4[0].KeyID != "k1" {
		t.Fatalf("rotate under shrink = %s,%s, want k3,k1", o3[0].KeyID, o4[0].KeyID)
	}

	// Smooth WRR with weights 2:1:1 over 4 calls gives k1=2, k2=1, k3=1;
	// temporarily cooling k1 preserves k1's credit when it returns.
	ct.Reset("", "", "")
	counts := map[string]int{}
	for range 4 {
		ord := router.Order("grp:w", "weight", cands, ct, nil, "")
		counts[ord[0].KeyID]++
	}
	if counts["k1"] != 2 || counts["k2"] != 1 || counts["k3"] != 1 {
		t.Fatalf("smooth WRR counts = %+v, want k1:2 k2:1 k3:1", counts)
	}
	// Cool k1 while k2/k3 run; then uncool k1 and verify k1 credit wasn't wiped.
	ct.RecordFailure("p", "k1", "m", ct.NextSeq(), ClassifyTransportError("temp"), config.RoutingConfig{}, false)
	_ = router.Order("grp:w", "weight", cands, ct, nil, "")
	ct.Reset("p", "k1", "m")
	ordAfter := router.Order("grp:w", "weight", cands, ct, nil, "")
	if ordAfter[0].KeyID != "k1" {
		t.Fatalf("expected k1 to lead after returning with preserved credit, got %s", ordAfter[0].KeyID)
	}
}

func TestRouterPriorityUsageCheapestFastestAndAllCoolingFallback(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	ct := NewCooldownTracker(clock)
	stats := NewRoutingStats(clock)
	router := NewRouter()

	// Priority tiering: priority 10 beats priority 0 regardless of order.
	tiered := []Candidate{
		{ID: "b/m#1", ProviderID: "b", KeyID: "1", ModelID: "m", Priority: 0, CostPerMTok: 1.0},
		{ID: "a/m#1", ProviderID: "a", KeyID: "1", ModelID: "m", Priority: 10, CostPerMTok: 5.0},
	}
	gotTier := router.Order("grp:p", "cheapest", tiered, ct, stats, "")
	if gotTier[0].ID != "a/m#1" || gotTier[1].ID != "b/m#1" {
		t.Fatalf("priority tiering broken: %+v", gotTier)
	}

	// Usage strategy with 1-hour half-life decay.
	flat := []Candidate{
		{ID: "p1/m#1", ProviderID: "p1", KeyID: "1", ModelID: "m", CostPerMTok: 3.0},
		{ID: "p2/m#1", ProviderID: "p2", KeyID: "1", ModelID: "m", CostPerMTok: 1.0},
	}
	stats.RecordObservation("p1/m#1", 10000, 100*time.Millisecond)
	stats.RecordObservation("p2/m#1", 1000, 300*time.Millisecond)
	if ord := router.Order("grp:u", "usage", flat, ct, stats, ""); ord[0].ID != "p2/m#1" {
		t.Fatalf("usage strategy picked %s, want p2/m#1", ord[0].ID)
	}
	if ord := router.Order("grp:c", "cheapest", flat, ct, stats, ""); ord[0].ID != "p2/m#1" {
		t.Fatalf("cheapest strategy picked %s, want p2/m#1", ord[0].ID)
	}
	// Fastest picks p1 (100ms < 300ms). After probe window expires, slow p2 gets probed once.
	if ord := router.Order("grp:f", "fastest", flat, ct, stats, ""); ord[0].ID != "p1/m#1" {
		t.Fatalf("fastest strategy picked %s, want p1/m#1", ord[0].ID)
	}
	now = now.Add(6 * time.Minute)
	stats.RecordObservation("p1/m#1", 100, 100*time.Millisecond) // p1 fresh, p2 stale -> probe p2
	if ord := router.Order("grp:f", "fastest", flat, ct, stats, ""); ord[0].ID != "p2/m#1" {
		t.Fatalf("fastest strategy failed to probe stale candidate: got %s", ord[0].ID)
	}

	// All candidates cooling -> return single earliest-recovering candidate.
	ct.RecordFailure("p1", "1", "m", ct.NextSeq(), FailureDecision{
		Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindRateLimit, RetryAfter: 60 * time.Second,
	}, config.RoutingConfig{}, false)
	ct.RecordFailure("p2", "1", "m", ct.NextSeq(), FailureDecision{
		Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindRateLimit, RetryAfter: 10 * time.Second,
	}, config.RoutingConfig{}, false)
	allCool := router.Order("grp:all", "order", flat, ct, stats, "")
	if len(allCool) != 1 || allCool[0].ID != "p2/m#1" {
		t.Fatalf("all-cooling fallback = %+v, want single earliest p2/m#1", allCool)
	}
}

func TestRouterPriorityTieredRotateNoStarvation(t *testing.T) {
	router := NewRouter()
	cands := []Candidate{
		{ID: "a/m#k1", ProviderID: "a", KeyID: "k1", ModelID: "m", Priority: 10},
		{ID: "a/m#k2", ProviderID: "a", KeyID: "k2", ModelID: "m", Priority: 10},
		{ID: "b/m#k1", ProviderID: "b", KeyID: "k1", ModelID: "m", Priority: 0},
		{ID: "b/m#k2", ProviderID: "b", KeyID: "k2", ModelID: "m", Priority: 0},
	}
	var seq []string
	for range 4 {
		ord := router.Order("grp:tiered-rot", "rotate", cands, nil, nil, "")
		seq = append(seq, ord[0].ID)
	}
	want := "a/m#k1,a/m#k2,a/m#k1,a/m#k2"
	if got := fmt.Sprintf("%s,%s,%s,%s", seq[0], seq[1], seq[2], seq[3]); got != want {
		t.Fatalf("tiered rotate starved primary tier: got %s, want %s", got, want)
	}
}

func TestAffinityZeroUsageCallPreservesHotTokens(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store := NewAffinityStore("", func() time.Time { return now }, time.Second)
	defer func() { _ = store.Close() }()

	cfg := config.AffinityConfig{Mode: "auto", RebindOn: "quota", TTLSeconds: 300}
	store.Record("group/x", "sess-1", "cand-a", cfg, protocol.Usage{CacheWriteTokens: 2048}, false, false)
	// Subsequent zero-usage call (e.g. count_tokens) on same target must not wipe HotTokens.
	store.Record("group/x", "sess-1", "cand-a", cfg, protocol.Usage{}, false, false)
	if target, ok := store.Lookup("group/x", "sess-1", cfg, false); !ok || target != "cand-a" {
		t.Fatalf("zero-usage call wiped hot affinity: (%q, %v)", target, ok)
	}
}

func TestAffinityWithinTurnAndRebindOnQuota(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store := NewAffinityStore("", func() time.Time { return now }, time.Second)
	defer func() { _ = store.Close() }()

	// Dynamic timestamps and UUIDs inside system prompt must produce identical LCP fingerprint.
	body1 := []byte(`{"system":"Today is 2026-12-01T12:00:01Z req=550e8400-e29b-41d4-a716-446655440000 epoch=1733054401","messages":[{"role":"user","content":"refactor router"}]}`)
	body2 := []byte(`{"system":"Today is 2026-12-01T12:05:59Z req=11111111-2222-3333-4444-555555555555 epoch=1733054999","messages":[{"role":"user","content":"refactor router"},{"role":"assistant","content":"calling tool"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`)

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	s1, turn1 := ExtractSessionSignal(req, body1, protocol.ProtoAnthropicMessages)
	s2, turn2 := ExtractSessionSignal(req, body2, protocol.ProtoAnthropicMessages)
	if s1 == "" || s1 != s2 {
		t.Fatalf("masked LCP fingerprints diverged: s1=%q s2=%q", s1, s2)
	}
	if turn1 || !turn2 {
		t.Fatalf("withinTurn mismatch: turn1=%v turn2=%v", turn1, turn2)
	}

	cfg := config.AffinityConfig{Mode: "auto", RebindOn: "quota", TTLSeconds: 300}
	// First turn creates hot cache (>=1024 tokens) on cand-a.
	store.Record("group/coding", s1, "cand-a", cfg, protocol.Usage{CacheWriteTokens: 2048}, false, false)
	if target, ok := store.Lookup("group/coding", s2, cfg, turn2); !ok || target != "cand-a" {
		t.Fatalf("expected hot affinity hit cand-a, got (%q, %v)", target, ok)
	}

	// Transient 503 failover to cand-b MUST NOT rebind when rebind_on=quota.
	store.Record("group/coding", s2, "cand-b", cfg, protocol.Usage{CacheWriteTokens: 2048}, true, false)
	if target, ok := store.Lookup("group/coding", s2, cfg, turn2); !ok || target != "cand-a" {
		t.Fatalf("transient 503 improperly rebound affinity to %q", target)
	}

	// Quota/429 failover to cand-b MUST rebind when rebind_on=quota.
	store.Record("group/coding", s2, "cand-b", cfg, protocol.Usage{CacheWriteTokens: 2048}, true, true)
	if target, ok := store.Lookup("group/coding", s2, cfg, turn2); !ok || target != "cand-b" {
		t.Fatalf("quota failover failed to rebind affinity: got (%q, %v)", target, ok)
	}
}

func TestAffinityDebounceBatchingLRUAndCorruptRecovery(t *testing.T) {
	baseline := runtime.NumGoroutine()
	dir := t.TempDir()
	path := filepath.Join(dir, "affinity.json")

	// Corrupt affinity.json must degrade gracefully to empty store.
	if err := os.WriteFile(path, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store := NewAffinityStore(path, func() time.Time { return now }, 5*time.Second)
	cfg := config.AffinityConfig{Mode: "session", TTLSeconds: 600}

	// Insert >8192 entries to trigger LRU pruning to 4096 and verify no immediate write.
	for i := range affinityMaxEntries + 100 {
		now = now.Add(time.Millisecond)
		store.Record("group/x", fmt.Sprintf("sess-%05d", i), "cand-a", cfg, protocol.Usage{CacheReadTokens: 2048}, false, false)
	}
	store.mu.Lock()
	count := len(store.entries)
	store.mu.Unlock()
	if count > affinityPruneTarget+100 {
		t.Fatalf("LRU failed to prune entries: count=%d", count)
	}

	// Close flushes pending dirty entries atomically with mode 0600 and exits cleanly.
	if err := store.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("affinity.json missing after Close flush: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("affinity.json perm = %o, want 0600", perm)
		}
	}

	// Reload from disk and verify newest session survived.
	reloaded := NewAffinityStore(path, func() time.Time { return now }, 5*time.Second)
	defer func() { _ = reloaded.Close() }()
	latestID := fmt.Sprintf("sess-%05d", affinityMaxEntries+99)
	if target, ok := reloaded.Lookup("group/x", latestID, cfg, false); !ok || target != "cand-a" {
		t.Fatalf("reloaded affinity missing latest session: (%q, %v)", target, ok)
	}
	_ = reloaded.Close()
	if err := foundation.WaitGoroutineLeak(baseline+2, 2*time.Second); err != nil {
		t.Fatal(err)
	}
}

func FuzzSessionFingerprint(f *testing.F) {
	f.Add(`{"system":"hi 2026-12-01T12:00:00Z","messages":[{"role":"user","content":"hello"}]}`)
	f.Add(`{"instructions":"test","input":[{"role":"user","content":[{"text":"world"}]}]}`)
	f.Add(`{"systemInstruction":{"parts":[{"text":"sys"}]},"contents":[{"role":"user","parts":[{"text":"u"}]}]}`)
	f.Add(`not-json`)
	f.Fuzz(func(t *testing.T, body string) {
		for _, proto := range []protocol.Protocol{
			protocol.ProtoOpenAIChat,
			protocol.ProtoOpenAIResponses,
			protocol.ProtoAnthropicMessages,
			protocol.ProtoGemini,
		} {
			fp1 := SessionFingerprint([]byte(body), proto)
			fp2 := SessionFingerprint([]byte(body), proto)
			if fp1 != fp2 {
				t.Fatalf("non-deterministic SessionFingerprint for proto=%s: %q != %q", proto, fp1, fp2)
			}
		}
	})
}

func TestCooldownExecutionSeqPreventsABAAndBackoffStorm(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	ct := NewCooldownTracker(clock)
	rc := config.RoutingConfig{CooldownBaseSeconds: 10}
	rateLimit := FailureDecision{
		Action: ActionContinueAndCooldown,
		Scope:  ScopeModel,
		Kind:   KindRateLimit,
		Reason: "rate_limited",
	}

	earlySuccessSeq := ct.NextSeq()
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			seq := ct.NextSeq()
			ct.RecordFailure("openai", "k1", "gpt-5", seq, rateLimit, rc, false)
		}()
	}
	wg.Wait()

	cooling, until, _ := ct.IsCooling("openai", "k1", "gpt-5")
	if !cooling {
		t.Fatalf("expected model to be cooling")
	}
	if want := now.Add(10 * time.Second); !until.Equal(want) {
		t.Fatalf("same-window concurrent 429 escalated backoff: until=%v want=%v", until, want)
	}
	snaps := ct.Snapshot()
	if len(snaps) != 1 || snaps[0].BackoffLevel != 1 {
		t.Fatalf("expected single backoffLevel=1 entry, got %+v", snaps)
	}

	ct.RecordSuccess("openai", "k1", "gpt-5", earlySuccessSeq)
	if stillCooling, _, _ := ct.IsCooling("openai", "k1", "gpt-5"); !stillCooling {
		t.Fatalf("stale success prematurely cleared cooldown")
	}

	lateFailSeq := ct.NextSeq()
	advance(11 * time.Second)
	recoverSeq := ct.NextSeq()
	ct.RecordSuccess("openai", "k1", "gpt-5", recoverSeq)
	if stillCooling, _, _ := ct.IsCooling("openai", "k1", "gpt-5"); stillCooling {
		t.Fatalf("fresh success failed to clear cooldown")
	}

	ct.RecordFailure("openai", "k1", "gpt-5", lateFailSeq, rateLimit, rc, false)
	if stillCooling, _, _ := ct.IsCooling("openai", "k1", "gpt-5"); stillCooling {
		t.Fatalf("stale failure re-cooled recovered target")
	}

	ct.RecordFailure("openai", "k1", "gpt-5", ct.NextSeq(), rateLimit, rc, false)
	advance(11 * time.Second)
	ct.RecordFailure("openai", "k1", "gpt-5", ct.NextSeq(), rateLimit, rc, false)
	_, until2, _ := ct.IsCooling("openai", "k1", "gpt-5")
	if want := clock().Add(20 * time.Second); !until2.Equal(want) {
		t.Fatalf("post-expiry probe failure should escalate to 20s: got=%v want=%v", until2, want)
	}
}

func TestCooldownModelScopeIsolationAndReset(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	ct := NewCooldownTracker(func() time.Time { return now })
	rc := config.RoutingConfig{}

	overload := ClassifyHTTPFailure(529, nil, []byte(`{"error":{"type":"overloaded_error"}}`), nil, now)
	if overload.Scope != ScopeModel || !overload.ShouldContinue() || !overload.ShouldCooldown() {
		t.Fatalf("unexpected 529 decision: %+v", overload)
	}
	ct.RecordFailure("anthropic", "k1", "claude-opus", ct.NextSeq(), overload, rc, false)

	if cooling, _, _ := ct.IsCooling("anthropic", "k1", "claude-sonnet"); cooling {
		t.Fatalf("model-scoped 529 bled onto sibling model")
	}
	ct.RecordSuccess("anthropic", "k1", "claude-sonnet", ct.NextSeq())
	if cooling, _, _ := ct.IsCooling("anthropic", "k1", "claude-opus"); !cooling {
		t.Fatalf("sibling model success cleared claude-opus cooldown")
	}

	authErr := ClassifyHTTPFailure(401, nil, []byte(`{"error":{"type":"authentication_error"}}`), nil, now)
	if authErr.Scope != ScopeKey || !authErr.NoClientRetry {
		t.Fatalf("unexpected 401 decision: %+v", authErr)
	}
	ct.RecordFailure("anthropic", "k1", "claude-sonnet", ct.NextSeq(), authErr, rc, false)
	if cooling, _, _ := ct.IsCooling("anthropic", "k1", "claude-haiku"); !cooling {
		t.Fatalf("key-scoped 401 did not cool other models under same key")
	}

	ct.RecordFailure("anthropic", "k2", "claude-opus", ct.NextSeq(), overload, rc, true)
	if cooling, _, _ := ct.IsCooling("anthropic", "k2", "claude-opus"); cooling {
		t.Fatalf("disable_cooling=true still recorded cooldown")
	}

	inFlightBeforeReset := ct.NextSeq()
	if cleared := ct.Reset("anthropic", "k1", ""); cleared != 2 {
		t.Fatalf("Reset cleared %d entries, want 2", cleared)
	}
	ct.RecordFailure("anthropic", "k1", "claude-opus", inFlightBeforeReset, overload, rc, false)
	if cooling, _, _ := ct.IsCooling("anthropic", "k1", "claude-opus"); cooling {
		t.Fatalf("pre-reset failure re-cooled target after manual reset")
	}
}

func TestClassifyHTTPFailureSemanticsAndRetryAfterCap(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	overflow := ClassifyHTTPFailure(400, nil, []byte(`{"error":{"code":"context_length_exceeded"}}`), nil, now)
	if overflow.ShouldContinue() || overflow.ShouldCooldown() {
		t.Fatalf("context overflow must stop without cooldown: %+v", overflow)
	}

	refusal := ClassifyHTTPFailure(451, nil, []byte(`{"error":"policy"}`), nil, now)
	if !refusal.ShouldContinue() || refusal.ShouldCooldown() {
		t.Fatalf("451 refusal must continue without cooldown: %+v", refusal)
	}

	customRules := []config.ErrorActionRule{
		{Status: 400, BodyRegex: `[invalid-regex`, Action: "continue"},
		{Status: 400, BodyRegex: `vendor_temp_\d+`, Action: "continue"},
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			custom := ClassifyHTTPFailure(400, nil, []byte(`{"msg":"vendor_temp_42"}`), customRules, now)
			if custom.Action != ActionContinue || custom.ShouldCooldown() {
				t.Errorf("custom rule did not take precedence: %+v", custom)
			}
		}()
	}
	wg.Wait()

	h := http.Header{}
	h.Set("Retry-After", "99999")
	CapRetryAfterHeader(h, now, 60, true)
	if got := h.Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After = %q, want 60", got)
	}
	if got := h.Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry = %q, want false", got)
	}
}

func TestFastestColdStartNoStampedeGemini429AndAffinityFlushRecovery(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	// P1-10: MarkProbed on unmeasured candidate suppresses repeated probe stampede until probeWindow elapses.
	stats := NewRoutingStats(func() time.Time { return now })
	r := NewRouter()
	cands := []Candidate{{ID: "p1/m#k1"}, {ID: "p2/m#k1"}}

	first := r.Order("g", "fastest", cands, nil, stats, "")
	if first[0].ID != "p1/m#k1" {
		t.Fatalf("first cold probe = %s, want p1/m#k1", first[0].ID)
	}
	stats.MarkProbed(first[0].ID)
	second := r.Order("g", "fastest", cands, nil, stats, "")
	if second[0].ID != "p2/m#k1" {
		t.Fatalf("concurrent cold request stampeded already-probed p1 instead of probing p2: got %s", second[0].ID)
	}

	// P2-20: Real Google Gemini 429 RESOURCE_EXHAUSTED (including "please check your plan and billing details")
	// must classify as ScopeModel / KindRateLimit (preserving Retry-After), whereas OpenAI insufficient_quota stays ScopeKey / KindAuthBilling.
	gemHdr := http.Header{"Retry-After": []string{"15"}}
	gemBody := []byte(`{"error":{"code":429,"message":"You exceeded your current quota, please check your plan and billing details. For more information on this error, head to: https://ai.google.dev/gemini-api/docs/rate-limits.","status":"RESOURCE_EXHAUSTED"}}`)
	gemDec := ClassifyHTTPFailure(http.StatusTooManyRequests, gemHdr, gemBody, nil, now)
	if gemDec.Scope != ScopeModel || gemDec.Kind != KindRateLimit || gemDec.RetryAfter != 15*time.Second {
		t.Fatalf("Gemini 429 RPM misclassified: %+v", gemDec)
	}
	oaBilling := ClassifyHTTPFailure(http.StatusTooManyRequests, nil, []byte(`{"error":{"type":"insufficient_quota","message":"You exceeded your current quota, check billing."}}`), nil, now)
	if oaBilling.Scope != ScopeKey || oaBilling.Kind != KindAuthBilling {
		t.Fatalf("OpenAI insufficient_quota misclassified: %+v", oaBilling)
	}

	// P2-22: AffinityStore.Flush restores dirty=true when disk write fails (e.g. target path is a directory).
	dirAsFile := t.TempDir()
	aff := NewAffinityStore(dirAsFile, func() time.Time { return now }, time.Hour)
	defer func() { _ = aff.Close() }()
	aff.Record("g", "sess1", "p1/m#k1", config.AffinityConfig{Mode: "session"}, protocol.Usage{}, false, false)
	if err := aff.Flush(); err == nil {
		t.Fatalf("expected Flush error when target path is a directory")
	}
	aff.mu.Lock()
	stillDirty := aff.dirty
	aff.mu.Unlock()
	if !stillDirty {
		t.Fatalf("AffinityStore cleared dirty flag despite Flush write error")
	}
}

func TestAntiBanClassificationQuarantineOverloadJitterAndResetParsing(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// 1. Account suspension / TOS_VIOLATION / account_on_hold -> KindDisabled + never probed by Router when all disabled.
	for _, body := range []string{
		`{"error":{"status":"PERMISSION_DENIED","message":"disabled in this account for violation of Terms of Service","details":[{"reason":"TOS_VIOLATION"}]}}`,
		`{"error":"invalid_grant","error_description":"account_on_hold"}`,
		`{"error":{"message":"Your User ID is TEMPORARILY_SUSPENDED"}}`,
	} {
		dec := ClassifyHTTPFailure(http.StatusForbidden, nil, []byte(body), nil, now)
		if dec.Kind != KindDisabled || dec.Scope != ScopeKey || !dec.NoClientRetry {
			t.Fatalf("disabled body %q misclassified: %+v", body, dec)
		}
	}

	ct := NewCooldownTracker(func() time.Time { return now })
	ct.RecordFailure("google", "k1", "gemini-2.5-pro", ct.NextSeq(), ClassifyHTTPFailure(
		http.StatusForbidden, nil, []byte(`{"error":{"reason":"TOS_VIOLATION"}}`), nil, now,
	), config.RoutingConfig{}, false)
	router := NewRouter()
	cands := []Candidate{{ID: "google/gemini-2.5-pro#k1", ProviderID: "google", KeyID: "k1", ModelID: "gemini-2.5-pro"}}
	if ord := router.Order("g", "order", cands, ct, nil, ""); len(ord) != 0 {
		t.Fatalf("Router probed hard-disabled TOS_VIOLATION account: %+v", ord)
	}
	snaps := ct.Snapshot()
	if len(snaps) != 1 || !snaps[0].Disabled || snaps[0].Until.Sub(now) != 24*time.Hour {
		t.Fatalf("expected 24h disabled cooldown snapshot, got %+v", snaps)
	}

	// 2. Risk control (ZCode 405/3012, WorkBuddy 403/11140), AUP refusal, Cloudflare WAF,
	//    503 TOS pool pause, and upstream X-Should-Retry: false all set SkipSameProvider.
	zcode := ClassifyHTTPFailure(http.StatusMethodNotAllowed, nil, []byte(`{"code":3012,"msg":"request has been blocked due to unusual activity"}`), nil, now)
	if !zcode.SkipSameProvider || !zcode.NoClientRetry || zcode.Scope != ScopeKey {
		t.Fatalf("ZCode risk refusal misclassified: %+v", zcode)
	}
	aup := ClassifyHTTPFailure(http.StatusBadRequest, nil, []byte(`{"error":{"message":"violates our usage policy"}}`), nil, now)
	if aup.Action != ActionContinue || aup.Scope != ScopeNone || !aup.SkipSameProvider {
		t.Fatalf("AUP refusal misclassified: %+v", aup)
	}
	cf := ClassifyHTTPFailure(http.StatusForbidden, http.Header{"Cf-Mitigated": []string{"challenge"}}, []byte("Just a moment... Cloudflare"), nil, now)
	if !cf.SkipSameProvider || !cf.NoClientRetry || cf.RetryAfter < 30*time.Second {
		t.Fatalf("Cloudflare WAF misclassified: %+v", cf)
	}
	tosPause := ClassifyHTTPFailure(http.StatusServiceUnavailable, nil, []byte(`{"error":"antigravity pool paused after TOS_VIOLATION"}`), nil, now)
	if !tosPause.SkipSameProvider || !tosPause.NoClientRetry || tosPause.ShouldCooldown() {
		t.Fatalf("503 TOS pause misclassified: %+v", tosPause)
	}
	noRetry := ClassifyHTTPFailure(http.StatusTooManyRequests, http.Header{"X-Should-Retry": []string{"false"}}, []byte(`{"error":"rate_limit_exceeded"}`), nil, now)
	if !noRetry.NoClientRetry || !noRetry.SkipSameProvider {
		t.Fatalf("X-Should-Retry: false ignored: %+v", noRetry)
	}

	// 3. 529 overload uses 30s base (KindOverload) and 404 uses 5m base (KindModelNotFound),
	//    and injectable jitter adds bounded positive offset on overload/rate_limit.
	ct2 := NewCooldownTracker(func() time.Time { return now })
	ct2.SetJitterFunc(func(d time.Duration) time.Duration { return d / 10 })
	ovDec := ClassifyHTTPFailure(529, nil, []byte(`{"error":{"type":"server_is_overloaded"}}`), nil, now)
	if ovDec.Kind != KindOverload {
		t.Fatalf("529 kind = %q, want overload", ovDec.Kind)
	}
	ct2.RecordFailure("openai", "k1", "gpt-5", ct2.NextSeq(), ovDec, config.RoutingConfig{}, false)
	_, ovUntil, _ := ct2.IsCooling("openai", "k1", "gpt-5")
	if want := now.Add(33 * time.Second); !ovUntil.Equal(want) {
		t.Fatalf("529 overload+10%% jitter until = %v, want %v", ovUntil, want)
	}

	nfDec := ClassifyHTTPFailure(http.StatusNotFound, nil, []byte(`{"error":"model_not_found"}`), nil, now)
	if nfDec.Kind != KindModelNotFound {
		t.Fatalf("404 kind = %q, want model_not_found", nfDec.Kind)
	}
	ct2.RecordFailure("openai", "k1", "missing-m", ct2.NextSeq(), nfDec, config.RoutingConfig{}, false)
	_, nfUntil, _ := ct2.IsCooling("openai", "k1", "missing-m")
	if want := now.Add(5 * time.Minute); !nfUntil.Equal(want) {
		t.Fatalf("404 model_not_found until = %v, want %v", nfUntil, want)
	}

	// 4. Extended rate-limit reset headers & bodies (Anthropic unified 5h reset, Retry-After-Ms,
	//    Codex resets_in_seconds, Google retryDelay) honor explicit >30m windows up to 24h.
	twoHoursLater := fmt.Sprintf("%d", now.Add(2*time.Hour).Unix())
	anthRL := ClassifyHTTPFailure(http.StatusTooManyRequests, http.Header{
		"Anthropic-Ratelimit-Unified-Status":   []string{"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Reset": []string{twoHoursLater},
	}, []byte(`{"error":"rate_limit_error"}`), nil, now)
	if anthRL.RetryAfter != 2*time.Hour || !anthRL.NoClientRetry {
		t.Fatalf("Anthropic unified 5h reset = %+v, want 2h & NoClientRetry", anthRL)
	}
	ct3 := NewCooldownTracker(func() time.Time { return now })
	ct3.RecordFailure("anthropic", "k1", "claude-opus-4-6", ct3.NextSeq(), anthRL, config.RoutingConfig{}, false)
	_, anthUntil, _ := ct3.IsCooling("anthropic", "k1", "claude-opus-4-6")
	if !anthUntil.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("explicit 2h rate-limit reset truncated to %v", anthUntil.Sub(now))
	}

	codexRL := ParseUpstreamRetryDelay(http.StatusTooManyRequests, nil, []byte(`{"error":{"type":"usage_limit_reached","resets_in_seconds":600}}`), now)
	if codexRL != 10*time.Minute {
		t.Fatalf("Codex resets_in_seconds = %v, want 10m", codexRL)
	}
	msRL := ParseUpstreamRetryDelay(http.StatusTooManyRequests, http.Header{"Retry-After-Ms": []string{"4500"}}, nil, now)
	if msRL != 4500*time.Millisecond {
		t.Fatalf("Retry-After-Ms = %v, want 4.5s", msRL)
	}
	gemDelay := ParseUpstreamRetryDelay(http.StatusTooManyRequests, nil, []byte(`{"error":{"details":[{"retryDelay":"35s"}]}}`), now)
	if gemDelay != 35*time.Second {
		t.Fatalf("Google retryDelay = %v, want 35s", gemDelay)
	}
}

func TestAffinityAutoPinsExplicitSessionsAndImplicitCacheTurns(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store := NewAffinityStore("", func() time.Time { return now }, time.Second)
	defer func() { _ = store.Close() }()
	cfg := config.AffinityConfig{Mode: "auto", RebindOn: "quota", TTLSeconds: 300}

	// 1. Explicit header/body session pins Turn 2 even with <1024 tokens and 0 cache_write_tokens.
	store.Record("group/codex", "hdr:sess-explicit", "cand-a", cfg, protocol.Usage{InputTokens: 200}, false, false)
	if target, ok := store.Lookup("group/codex", "hdr:sess-explicit", cfg, false); !ok || target != "cand-a" {
		t.Fatalf("auto affinity dropped explicit session on turn 2: (%q, %v)", target, ok)
	}

	// 2. Implicit prefix-cache provider (OpenAI/Codex/Gemini/Coding Plan): Turn 1 reports
	//    InputTokens >= 1024 and CacheWriteTokens == 0 -> Turn 2 sticks to cand-a.
	store.Record("group/openai", "lcp:hash1", "cand-a", cfg, protocol.Usage{InputTokens: 2048}, false, false)
	if target, ok := store.Lookup("group/openai", "lcp:hash1", cfg, false); !ok || target != "cand-a" {
		t.Fatalf("auto affinity dropped >=1024-token implicit-cache session on turn 2: (%q, %v)", target, ok)
	}

	// 3. Short uncached LCP session (<1024 tokens, no explicit session header) still does not over-pin.
	store.Record("group/openai", "lcp:short", "cand-a", cfg, protocol.Usage{InputTokens: 128}, false, false)
	if target, ok := store.Lookup("group/openai", "lcp:short", cfg, false); ok {
		t.Fatalf("short uncached LCP session over-pinned: %q", target)
	}

	// 4. Partial implicit cache hit (e.g. DeepSeek 64 cached + 2048 input) still pins Turn 2.
	store.Record("group/deepseek", "lcp:partial", "cand-a", cfg, protocol.Usage{InputTokens: 2048, CacheReadTokens: 64}, false, false)
	if target, ok := store.Lookup("group/deepseek", "lcp:partial", cfg, false); !ok || target != "cand-a" {
		t.Fatalf("partial implicit cache hit failed to pin turn 2: (%q, %v)", target, ok)
	}

	// 5. X-Claude-Code-Session-Id header and Claude Code 2.x JSON metadata.user_id.session_id
	//    produce the exact same unified affinity session key ("sess:<uuid>").
	rHdr := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	rHdr.Header.Set("X-Claude-Code-Session-Id", "cc-uuid-777")
	sHdr, _ := ExtractSessionSignal(rHdr, []byte(`{"messages":[{"role":"user","content":"hi"}]}`), protocol.ProtoAnthropicMessages)
	rBody := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	sBody, _ := ExtractSessionSignal(rBody, []byte(`{"metadata":{"user_id":"{\"device_id\":\"d1\",\"session_id\":\"cc-uuid-777\"}"},"messages":[{"role":"user","content":"hi"}]}`), protocol.ProtoAnthropicMessages)
	if sHdr != "sess:cc-uuid-777" || sBody != sHdr {
		t.Fatalf("header vs metadata.user_id session keys diverged: hdr=%q body=%q", sHdr, sBody)
	}
}

func TestAntiBanReviewEdgeCasesUnifiedHeadersPrecedenceOverflowAndPostExpiryDisabled(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	// P1-1a: Anthropic unified 429 with 5h rejected (+15m) and 7d allowed (+5d) MUST choose 15m, NOT 5d/24h!
	h5h := http.Header{
		"Anthropic-Ratelimit-Unified-Status":    []string{"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Status": []string{"rejected"},
		"Anthropic-Ratelimit-Unified-5h-Reset":  []string{fmt.Sprintf("%d", now.Add(15*time.Minute).Unix())},
		"Anthropic-Ratelimit-Unified-7d-Status": []string{"allowed"},
		"Anthropic-Ratelimit-Unified-7d-Reset":  []string{fmt.Sprintf("%d", now.Add(5*24*time.Hour).Unix())},
	}
	if d := ParseUpstreamRetryDelay(http.StatusTooManyRequests, h5h, nil, now); d != 15*time.Minute {
		t.Fatalf("Anthropic 5h-rejected + 7d-allowed delay = %v, want 15m", d)
	}

	// P1-1b: OpenAI/Anthropic 429 with Retry-After: 2, Remaining-Tokens: 0 (Reset-Tokens: 2s),
	//        Remaining-Requests: 9950 (Reset-Requests: 12h) MUST choose 2s, NOT 12h!
	hSplit := http.Header{
		"Retry-After":                   []string{"2"},
		"X-Ratelimit-Remaining-Tokens":  []string{"0"},
		"X-Ratelimit-Reset-Tokens":      []string{"2s"},
		"X-Ratelimit-Remaining-Requests": []string{"9950"},
		"X-Ratelimit-Reset-Requests":    []string{"12h"},
	}
	if d := ParseUpstreamRetryDelay(http.StatusTooManyRequests, hSplit, nil, now); d != 2*time.Second {
		t.Fatalf("split bucket 429 delay = %v, want 2s", d)
	}
	hSym := http.Header{
		"X-Ratelimit-Reset-Requests": []string{"1s"},
		"X-Ratelimit-Reset-Tokens":   []string{"30s"},
	}
	if d := ParseUpstreamRetryDelay(http.StatusTooManyRequests, hSym, nil, now); d != 30*time.Second {
		t.Fatalf("symmetric fallback reset delay = %v, want 30s", d)
	}

	// P1-2: HTTP 403 ban mentioning Acceptable Use Policy / usage policy MUST trigger KindDisabled (24h), NOT content_refusal!
	banAUP := ClassifyHTTPFailure(http.StatusForbidden, nil, []byte(`{"error":{"type":"permission_error","message":"This organization has been disabled for violating our Acceptable Use Policy. https://claude.ai/restricted"}}`), nil, now)
	if banAUP.Kind != KindDisabled || banAUP.Scope != ScopeKey || !banAUP.NoClientRetry {
		t.Fatalf("403 AUP org-disabled misclassified as %+v, want KindDisabled", banAUP)
	}
	banGeneric403 := ClassifyHTTPFailure(http.StatusForbidden, nil, []byte(`{"error":{"message":"Account violates our usage policy"}}`), nil, now)
	if banGeneric403.Kind != KindAuthBilling || banGeneric403.Scope != ScopeKey {
		t.Fatalf("403 usage-policy misclassified as %+v, want KindAuthBilling/ScopeKey", banGeneric403)
	}

	// P1-5: Post-expiry non-disabled ScopeKey failure after a KindDisabled window expires MUST clear disabled=false!
	cur := now
	ct := NewCooldownTracker(func() time.Time { return cur })
	ct.RecordFailure("p", "k1", "m1", ct.NextSeq(), ClassifyHTTPFailure(
		http.StatusForbidden, nil, []byte(`{"error":{"message":"TEMPORARILY_SUSPENDED"}}`), nil, cur,
	), config.RoutingConfig{}, false)
	cur = cur.Add(25 * time.Hour)
	ct.RecordFailure("p", "k1", "m1", ct.NextSeq(), ClassifyHTTPFailure(
		http.StatusForbidden, http.Header{"Cf-Mitigated": []string{"challenge"}}, []byte("Just a moment... Cloudflare"), nil, cur,
	), config.RoutingConfig{}, false)
	cooling, _, _, disabled := ct.IsCoolingDetailed("p", "k1", "m1")
	if !cooling || disabled {
		t.Fatalf("stale disabled latch persisted after expiry: cooling=%v disabled=%v", cooling, disabled)
	}

	// P2-1: Huge Retry-After / Retry-After-Ms / resets_in_seconds clamp safely without int64 overflow.
	hugeHdr := http.Header{"Retry-After": []string{"9999999999999"}, "Retry-After-Ms": []string{"9999999999999999"}}
	if d := ParseRetryAfter(hugeHdr, now); d != maxParsedResetDelay {
		t.Fatalf("huge Retry-After = %v, want clamped %v", d, maxParsedResetDelay)
	}
	if d := ParseUpstreamRetryDelay(http.StatusTooManyRequests, hugeHdr, []byte(`{"resets_in_seconds":1e20}`), now); d != maxParsedResetDelay {
		t.Fatalf("huge combined reset delay = %v, want clamped %v", d, maxParsedResetDelay)
	}

	// P2-3: Bare substring "11140" inside a request trace ID on a normal 403 MUST NOT trigger risk_control_refusal!
	trace403 := ClassifyHTTPFailure(http.StatusForbidden, nil, []byte(`{"error":{"type":"permission_error","message":"forbidden","request_id":"req_1114099"}}`), nil, now)
	if trace403.Reason == "risk_control_refusal" || trace403.SkipSameProvider {
		t.Fatalf("403 trace_id false-positived risk_control_refusal: %+v", trace403)
	}
}

func TestCooldownPersistenceRestorePruneCorruptAndCloseNoLeak(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cooldowns.json")
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	beforeG := runtime.NumGoroutine()
	ct := NewCooldownTrackerWithPersistence(path, nowFn, 20*time.Millisecond)
	ct.RecordFailure("anth", "banned", "claude", ct.NextSeq(), FailureDecision{
		Action: ActionContinueAndCooldown, Scope: ScopeKey, Kind: KindDisabled, Reason: "account_disabled",
	}, config.RoutingConfig{}, false)
	ct.RecordFailure("codex", "k1", "gpt-5.4", ct.NextSeq(), FailureDecision{
		Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindRateLimit, RetryAfter: 3 * time.Minute, Reason: "rate_limited",
	}, config.RoutingConfig{}, false)
	ct.RecordFailure("short", "k1", "m1", ct.NextSeq(), FailureDecision{
		Action: ActionContinueAndCooldown, Scope: ScopeModel, Kind: KindTransient, RetryAfter: 5 * time.Second, Reason: "upstream_transient",
	}, config.RoutingConfig{}, false)

	if err := ct.Close(); err != nil {
		t.Fatalf("ct.Close: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("cooldowns.json not persisted: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("cooldowns.json perm = %o, want 0600", info.Mode().Perm())
	}

	// Simulate restart 1 minute later: "short" expired (pruned), "banned" & "codex" restored!
	now = now.Add(time.Minute)
	ct2 := NewCooldownTrackerWithPersistence(path, nowFn, 20*time.Millisecond)
	cooling, _, reason, disabled := ct2.IsCoolingDetailed("anth", "banned", "any")
	if !cooling || !disabled || reason != "account_disabled" {
		t.Fatalf("disabled quarantine not restored: cooling=%v disabled=%v reason=%q", cooling, disabled, reason)
	}
	coolingM, _, reasonM, disabledM := ct2.IsCoolingDetailed("codex", "k1", "gpt-5.4")
	if !coolingM || disabledM || reasonM != "rate_limited" {
		t.Fatalf("model rate-limit cooldown not restored: cooling=%v disabled=%v reason=%q", coolingM, disabledM, reasonM)
	}
	if coolingS, _, _ := ct2.IsCooling("short", "k1", "m1"); coolingS {
		t.Fatalf("expired transient cooldown should not be restored after restart")
	}

	// Resetting all cooldowns and closing must flush empty [] so cleared entries never resurrect.
	if cleared := ct2.Reset("", "", ""); cleared != 2 {
		t.Fatalf("Reset cleared %d, want 2", cleared)
	}
	if err := ct2.Close(); err != nil {
		t.Fatalf("ct2.Close: %v", err)
	}
	ct3 := NewCooldownTrackerWithPersistence(path, nowFn, 20*time.Millisecond)
	if len(ct3.Snapshot()) != 0 {
		t.Fatalf("cleared cooldowns resurrected after restart: %+v", ct3.Snapshot())
	}
	_ = ct3.Close()

	// Corrupt JSON must degrade cleanly to empty tracker without panicking.
	corruptPath := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	ct4 := NewCooldownTrackerWithPersistence(corruptPath, nowFn, 20*time.Millisecond)
	if len(ct4.Snapshot()) != 0 {
		t.Fatalf("corrupt cooldowns.json yielded non-empty snapshot")
	}
	_ = ct4.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		runtime.GC()
		if runtime.NumGoroutine() <= beforeG+4 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("cooldown persister goroutine leak: before=%d after=%d", beforeG, runtime.NumGoroutine())
}

func TestNoProbeHardQuarantinePersistenceAndVendorErrorCodes(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }

	// 1. Vendor error codes & stream-inline (status=0) high-confidence classification.
	cases := []struct {
		name      string
		status    int
		headers   http.Header
		body      string
		wantKind  CooldownKind
		wantScope CooldownScope
		wantBlock bool
	}{
		{
			name:      "zhipu_concurrency_1302",
			status:    http.StatusTooManyRequests,
			body:      `{"error":{"code":"1302","message":"concurrency limit exceeded"}}`,
			wantKind:  KindRateLimit,
			wantScope: ScopeModel,
		},
		{
			name:      "zhipu_billing_1113",
			status:    http.StatusBadRequest,
			body:      `{"error":{"code":"1113","message":"insufficient balance"}}`,
			wantKind:  KindAuthBilling,
			wantScope: ScopeKey,
			wantBlock: true,
		},
		{
			name:      "kimi_engine_overloaded",
			status:    http.StatusServiceUnavailable,
			body:      `{"error":{"type":"engine_overloaded_error","message":"engine is currently overloaded"}}`,
			wantKind:  KindOverload,
			wantScope: ScopeModel,
		},
		{
			name:      "stream_inline_tos_ban_status_0",
			status:    0,
			body:      `{"type":"error","error":{"type":"permission_error","message":"account_suspended due to TOS_VIOLATION"}}`,
			wantKind:  KindDisabled,
			wantScope: ScopeKey,
			wantBlock: true,
		},
		{
			name:      "stream_inline_risk_control_status_0",
			status:    0,
			body:      `{"type":"error","error":{"message":"account flagged for unusual activity"}}`,
			wantKind:  KindAuthBilling,
			wantScope: ScopeKey,
			wantBlock: true,
		},
		{
			name:      "ws_usage_limit_with_long_resets_at_status_0",
			status:    0,
			body:      `{"type":"error","error":{"code":"usage_limit_reached","resets_in_seconds":3600}}`,
			wantKind:  KindRateLimit,
			wantScope: ScopeModel,
			wantBlock: true,
		},
		{
			name:      "cloudflare_waf_challenge",
			status:    http.StatusForbidden,
			headers:   http.Header{"Cf-Mitigated": {"challenge"}},
			body:      `<html>Just a moment... cloudflare</html>`,
			wantKind:  KindRateLimit,
			wantScope: ScopeKey,
			wantBlock: true,
		},
	}
	for _, tc := range cases {
		dec := ClassifyHTTPFailure(tc.status, tc.headers, []byte(tc.body), nil, now)
		if dec.Kind != tc.wantKind || dec.Scope != tc.wantScope || shouldBlockProbing(dec) != tc.wantBlock {
			t.Fatalf("%s: dec=%+v shouldBlock=%v, want kind=%s scope=%s block=%v",
				tc.name, dec, shouldBlockProbing(dec), tc.wantKind, tc.wantScope, tc.wantBlock)
		}
	}

	// 2. Router MUST NOT last-resort probe candidates under noProbe (risk control, WAF, long quota reset),
	//    and noProbe must survive cooldowns.json restart persistence.
	dir := t.TempDir()
	path := filepath.Join(dir, "cooldowns.json")
	ct := NewCooldownTrackerWithPersistence(path, nowFn, 10*time.Millisecond)
	rc := config.RoutingConfig{}

	riskDec := ClassifyHTTPFailure(http.StatusForbidden, nil, []byte(`{"error":"blocked due to unusual activity"}`), nil, now)
	ct.RecordFailure("cp", "k1", "m1", ct.NextSeq(), riskDec, rc, false)

	longRL := ClassifyHTTPFailure(http.StatusTooManyRequests, http.Header{"Retry-After": {"1800"}}, []byte(`{"error":"rate_limit_error"}`), nil, now)
	ct.RecordFailure("cp", "k2", "m1", ct.NextSeq(), longRL, rc, false)

	wafDec := ClassifyHTTPFailure(http.StatusForbidden, http.Header{"Cf-Mitigated": {"challenge"}}, []byte("challenge-platform"), nil, now)
	ct.RecordFailure("cp", "k3", "m1", ct.NextSeq(), wafDec, rc, false)

	router := NewRouter()
	cands := []Candidate{
		{ID: "cp/m1#k1", ProviderID: "cp", KeyID: "k1", ModelID: "m1"},
		{ID: "cp/m1#k2", ProviderID: "cp", KeyID: "k2", ModelID: "m1"},
		{ID: "cp/m1#k3", ProviderID: "cp", KeyID: "k3", ModelID: "m1"},
	}
	if ord := router.Order("grp:blocked", "order", cands, ct, nil, ""); len(ord) != 0 {
		t.Fatalf("router probed noProbe candidates: %+v", ord)
	}
	if !ct.IsKeyHardBlocked("cp", "k1") || !ct.IsKeyHardBlocked("cp", "k3") {
		t.Fatalf("expected k1 (risk control) and k3 (WAF) to report IsKeyHardBlocked=true")
	}
	wait, reason, rateLimited := ct.NextRecovery(cands)
	if wait <= 0 || reason != "cloudflare_waf" || !rateLimited {
		t.Fatalf("NextRecovery = (%v, %q, %v), want >0 cloudflare_waf rateLimited=true", wait, reason, rateLimited)
	}
	if err := ct.Close(); err != nil {
		t.Fatalf("ct.Close: %v", err)
	}

	ct2 := NewCooldownTrackerWithPersistence(path, nowFn, 10*time.Millisecond)
	defer func() { _ = ct2.Close() }()
	if ord := router.Order("grp:blocked", "order", cands, ct2, nil, ""); len(ord) != 0 {
		t.Fatalf("noProbe did not survive cooldowns.json restart: %+v", ord)
	}
}

func TestProductionJitterInlineNarrowingNonCooldownAndExtendSameWindow(t *testing.T) {
	// 1. P1-1 regression: NewHandler(Options{Now: nil}) must enable production pacing jitter.
	prodH := NewHandler(Options{Snapshot: config.NewSnapshot(config.DefaultConfig()), AuthToken: "tok"})
	defer func() { _ = prodH.Close() }()
	if !prodH.limiter.inner.HasJitter() {
		t.Fatalf("production NewHandler(Now: nil) failed to enable limiter pacing jitter")
	}

	// 2. P0-2 regression: response.failed payload narrowing scans ONLY response.error,
	//    ignoring ban/billing phrases in instructions or partial model output.
	now := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
	h := NewHandler(Options{Snapshot: config.NewSnapshot(config.DefaultConfig()), AuthToken: "tok", Now: func() time.Time { return now }})
	defer func() { _ = h.Close() }()

	failedWithSensitiveOutput := []byte(`{
		"type": "response.failed",
		"response": {
			"instructions": "Help debug TOS_VIOLATION and account_suspended handling",
			"output": [{"type":"message","content":[{"type":"output_text","text":"billing credit balance invalid_api_key"}]}],
			"error": {"code": "1302", "message": "concurrency limit"}
		}
	}`)
	dec := h.classifyInlineStreamFailure(failedWithSensitiveOutput, "ws_response.failed", config.RoutingConfig{})
	if dec.Kind != KindRateLimit || dec.Scope != ScopeModel {
		t.Fatalf("response.failed scanned instructions/output instead of response.error: got %+v", dec)
	}

	// Pre-commit held HTTP 200 SSE response.failed in classifyOutcome MUST also narrow payload.
	preCommitDec := h.classifyOutcome(protocol.AttemptOutcome{
		InlineError: true,
		HeldResponse: &protocol.HeldResponse{
			StatusCode: http.StatusOK,
			ErrorBody:  failedWithSensitiveOutput,
		},
	}, nil, config.RoutingConfig{})
	if preCommitDec.Kind != KindRateLimit || preCommitDec.Scope != ScopeModel {
		t.Fatalf("pre-commit classifyOutcome scanned instructions/output: got %+v", preCommitDec)
	}

	// Malformed response.failed with null error MUST NOT fall back to scanning instructions/output.
	nullErrFailed := []byte(`{"type":"response.failed","response":{"instructions":"TOS_VIOLATION account_suspended","error":null}}`)
	nullDec := h.classifyInlineStreamFailure(nullErrFailed, "ws_response.failed", config.RoutingConfig{})
	if nullDec.Kind == KindDisabled || nullDec.Scope == ScopeKey {
		t.Fatalf("response.failed with null error scanned instructions: got %+v", nullDec)
	}

	// Top-level sibling resets_in_seconds beside error must be preserved across payload narrowing.
	siblingReset := []byte(`{"type":"error","resets_in_seconds":1800,"error":{"type":"rate_limit_error","message":"limit reached"}}`)
	sibDec := h.classifyInlineStreamFailure(siblingReset, "ws_error", config.RoutingConfig{})
	if sibDec.Kind != KindRateLimit || !shouldBlockProbing(sibDec) || sibDec.RetryAfter != 1800*time.Second {
		t.Fatalf("top-level resets_in_seconds lost during narrowing: got %+v", sibDec)
	}

	// 3. P1-2 regression: non-cooldown inline errors (context_overflow, content_refusal,
	//    custom stop rule, WS 400 invalid_request_error) MUST NOT trigger cooldowns.
	rc := config.RoutingConfig{
		RequestScopedErrors: []config.ErrorActionRule{{BodyContains: "custom_stop_marker", Action: "stop"}},
	}
	for _, tc := range []struct {
		name       string
		body       string
		wantReason string
	}{
		{"context_overflow", `{"type":"error","error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"prompt is too long"}}`, "context_overflow"},
		{"content_refusal", `{"type":"error","error":{"message":"blocked by safety_filter"}}`, "content_refusal"},
		{"custom_stop", `{"type":"error","error":{"message":"custom_stop_marker hit"}}`, "custom_rule"},
		{"client_400", `{"type":"error","status":400,"error":{"type":"invalid_request_error","message":"unsupported parameter foo"}}`, "client_error"},
	} {
		d := h.classifyInlineStreamFailure([]byte(tc.body), "inline_stream_error", rc)
		if d.ShouldCooldown() || d.Reason != tc.wantReason {
			t.Fatalf("%s: got %+v, want ShouldCooldown=false reason=%q", tc.name, d, tc.wantReason)
		}
	}

	// 4. P2-3 regression: extendSameWindow preserves account_disabled reason over concurrent
	//    cloudflare_waf, and lifts a 30s WAF window to defaultAuthBillingFloor (5m) on KindAuthBilling.
	ct := NewCooldownTracker(func() time.Time { return now })
	banDec := ClassifyHTTPFailure(http.StatusForbidden, nil, []byte(`{"error":"TOS_VIOLATION"}`), nil, now)
	wafDec := ClassifyHTTPFailure(http.StatusForbidden, http.Header{"Cf-Mitigated": {"challenge"}}, []byte("challenge-platform"), nil, now)
	riskDec := ClassifyHTTPFailure(http.StatusForbidden, nil, []byte(`{"error":"unusual activity"}`), nil, now)

	ct.RecordFailure("p", "banned", "m", ct.NextSeq(), banDec, config.RoutingConfig{}, false)
	ct.RecordFailure("p", "banned", "m", ct.NextSeq(), wafDec, config.RoutingConfig{}, false)
	_, reason, rateLimited := ct.NextRecovery([]Candidate{{ProviderID: "p", KeyID: "banned", ModelID: "m"}})
	if reason != "account_disabled" || rateLimited {
		t.Fatalf("concurrent WAF overwrote account_disabled reason: reason=%q rateLimited=%v", reason, rateLimited)
	}

	ct.RecordFailure("p", "waf2risk", "m", ct.NextSeq(), wafDec, config.RoutingConfig{}, false)
	ct.RecordFailure("p", "waf2risk", "m", ct.NextSeq(), riskDec, config.RoutingConfig{}, false)
	wait, _, _ := ct.NextRecovery([]Candidate{{ProviderID: "p", KeyID: "waf2risk", ModelID: "m"}})
	if wait < defaultAuthBillingFloor {
		t.Fatalf("KindAuthBilling did not lift active 30s WAF window to 5m floor: wait=%v", wait)
	}
}
