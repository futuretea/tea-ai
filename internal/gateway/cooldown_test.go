package gateway

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/config"
)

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

	// Simulate 10 concurrent 429s hitting in the same window -> backoffLevel must stay 1.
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

	// Late success from before cooldown must NOT clear cooldown (ABA guard).
	ct.RecordSuccess("openai", "k1", "gpt-5", earlySuccessSeq)
	if stillCooling, _, _ := ct.IsCooling("openai", "k1", "gpt-5"); !stillCooling {
		t.Fatalf("stale success prematurely cleared cooldown")
	}

	// Window expires and probe succeeds with a newer seq -> recovers.
	lateFailSeq := ct.NextSeq()
	advance(11 * time.Second)
	recoverSeq := ct.NextSeq()
	ct.RecordSuccess("openai", "k1", "gpt-5", recoverSeq)
	if stillCooling, _, _ := ct.IsCooling("openai", "k1", "gpt-5"); stillCooling {
		t.Fatalf("fresh success failed to clear cooldown")
	}

	// Late failure from before recovery must NOT re-cool (reverse ABA guard).
	ct.RecordFailure("openai", "k1", "gpt-5", lateFailSeq, rateLimit, rc, false)
	if stillCooling, _, _ := ct.IsCooling("openai", "k1", "gpt-5"); stillCooling {
		t.Fatalf("stale failure re-cooled recovered target")
	}

	// Subsequent fresh failure cools at level 1 again, then after expiry escalates to level 2 (20s).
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

	// Sibling model on same key remains healthy, and its success must NOT clear claude-opus.
	if cooling, _, _ := ct.IsCooling("anthropic", "k1", "claude-sonnet"); cooling {
		t.Fatalf("model-scoped 529 bled onto sibling model")
	}
	ct.RecordSuccess("anthropic", "k1", "claude-sonnet", ct.NextSeq())
	if cooling, _, _ := ct.IsCooling("anthropic", "k1", "claude-opus"); !cooling {
		t.Fatalf("sibling model success cleared claude-opus cooldown")
	}

	// Key-scoped 401 cools all models under that key.
	authErr := ClassifyHTTPFailure(401, nil, []byte(`{"error":{"type":"authentication_error"}}`), nil, now)
	if authErr.Scope != ScopeKey || !authErr.NoClientRetry {
		t.Fatalf("unexpected 401 decision: %+v", authErr)
	}
	ct.RecordFailure("anthropic", "k1", "claude-sonnet", ct.NextSeq(), authErr, rc, false)
	if cooling, _, _ := ct.IsCooling("anthropic", "k1", "claude-haiku"); !cooling {
		t.Fatalf("key-scoped 401 did not cool other models under same key")
	}

	// DisableCooling bypasses recording entirely.
	ct.RecordFailure("anthropic", "k2", "claude-opus", ct.NextSeq(), overload, rc, true)
	if cooling, _, _ := ct.IsCooling("anthropic", "k2", "claude-opus"); cooling {
		t.Fatalf("disable_cooling=true still recorded cooldown")
	}

	// Manual reset clears entries and bumps recoveredSeq watermark.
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
		{Status: 400, BodyRegex: `vendor_temp_\d+`, Action: "continue"},
	}
	custom := ClassifyHTTPFailure(400, nil, []byte(`{"msg":"vendor_temp_42"}`), customRules, now)
	if custom.Action != ActionContinue || custom.ShouldCooldown() {
		t.Fatalf("custom rule did not take precedence: %+v", custom)
	}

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
