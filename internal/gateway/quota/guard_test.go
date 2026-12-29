package quota_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/gateway/quota"
)

func TestQuotaGuardRolling5hRPDTokensFailoverAndRollover(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	g := quota.New(nil, nowFn)
	k1 := quota.Target{ProviderID: "sub", KeyID: "k1", Max5hRequests: 2, MaxRPD: 3, MaxDayTokens: 1000}
	k2 := quota.Target{ProviderID: "sub", KeyID: "k2", Max5hRequests: 2, MaxRPD: 3, MaxDayTokens: 1000}

	// 1. Reserve 2 concurrent requests on k1 -> k1 hits Max5hRequests=2; FilterEligible shifts cleanly to k2.
	r1, _, _, err := g.ReserveOne(k1, 100)
	if err != nil {
		t.Fatalf("r1: %v", err)
	}
	r2, _, _, err := g.ReserveOne(k1, 100)
	if err != nil {
		t.Fatalf("r2: %v", err)
	}
	elig, _, _, err := g.FilterEligible([]quota.Target{k1, k2}, 100)
	if err != nil || len(elig) != 1 || elig[0] != 1 {
		t.Fatalf("FilterEligible with k1 full = (%v, %v), want [1]", elig, err)
	}

	// Settle r1 consumed, r2 NOT consumed (local error) -> k1 now has 1/2 used and becomes eligible again.
	r1.Settle(true, 400)
	r2.Settle(false, 0)
	r2.Settle(true, 9999) // Idempotent check: second settle must be no-op.

	r3, _, _, err := g.ReserveOne(k1, 200)
	if err != nil {
		t.Fatalf("r3 after non-consumed settle: %v", err)
	}
	r3.Settle(true, 400) // k1 now has 2/2 5h requests, 800/1000 day tokens.

	// k1 is now blocked by max_5h_requests with ~5h retry-after.
	_, wait, reason, err := g.ReserveOne(k1, 100)
	if !errors.Is(err, quota.ErrQuotaExceeded) || reason != "max_5h_requests" || wait < 4*time.Hour+59*time.Minute {
		t.Fatalf("expected max_5h_requests block ~5h, got err=%v reason=%q wait=%v", err, reason, wait)
	}

	// Advance 5h+1m -> crosses UTC midnight (01:01 next day): both 5h window and UTC day counters reset!
	advance(5*time.Hour + time.Minute)
	r4, _, _, err := g.ReserveOne(k1, 900)
	if err != nil {
		t.Fatalf("k1 should reset after 5h + UTC rollover: %v", err)
	}
	r4.Settle(true, 950)

	// Next request with est=100 exceeds MaxDayTokens=1000 -> blocked until next UTC midnight.
	_, tokWait, tokReason, err := g.ReserveOne(k1, 100)
	if !errors.Is(err, quota.ErrQuotaExceeded) || tokReason != "max_day_tokens" || tokWait < 22*time.Hour {
		t.Fatalf("expected max_day_tokens block until UTC midnight, got err=%v reason=%q wait=%v", err, tokReason, tokWait)
	}
}

func TestQuotaGuardPersistedLoaderRecoveryAndFailClosed(t *testing.T) {
	now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
	loadedSnap := quota.WindowSnapshot{
		Recent5h:    []time.Time{now.Add(-2 * time.Hour), now.Add(-1 * time.Hour)},
		DayRequests: 2,
		DayTokens:   500,
	}
	g := quota.New(func(provider, keyID string, _ time.Time) (quota.WindowSnapshot, error) {
		if provider == "broken" {
			return quota.WindowSnapshot{}, errors.New("sqlite IO error")
		}
		return loadedSnap, nil
	}, func() time.Time { return now })

	// Cold-loaded slot with 2/2 5h requests must block with exact ~3h Retry-After (5h - 2h).
	t1 := quota.Target{ProviderID: "sub", KeyID: "k1", Max5hRequests: 2}
	_, wait, reason, err := g.ReserveOne(t1, 10)
	if !errors.Is(err, quota.ErrQuotaExceeded) || reason != "max_5h_requests" || wait != 3*time.Hour {
		t.Fatalf("persisted 5h recovery = (err=%v, reason=%q, wait=%v), want 3h", err, reason, wait)
	}

	// Store error fails closed with ErrQuotaStoreDown.
	tBad := quota.Target{ProviderID: "broken", KeyID: "k1", MaxRPD: 10}
	_, _, _, err = g.ReserveOne(tBad, 10)
	if !errors.Is(err, quota.ErrQuotaStoreDown) {
		t.Fatalf("expected ErrQuotaStoreDown on loader failure, got %v", err)
	}
}

func TestQuotaGuardMidnightRolloverPreservesSettledUsageAndExact5hWait(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 29, 23, 59, 59, 0, time.UTC)
	nowFn := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	loadCalls := 0

	// Loader returns 0 for Day 2 to verify in-memory rollover does NOT reload and drop settled Day-2 usage.
	g := quota.New(func(provider, keyID string, ts time.Time) (quota.WindowSnapshot, error) {
		loadCalls++
		return quota.WindowSnapshot{}, nil
	}, nowFn)

	target := quota.Target{ProviderID: "sub", KeyID: "k1", Max5hRequests: 10, MaxRPD: 1, MaxDayTokens: 500}
	r1, _, _, err := g.ReserveOne(target, 100)
	if err != nil {
		t.Fatalf("r1: %v", err)
	}
	// Cross UTC midnight before r1 settles.
	mu.Lock()
	now = time.Date(2026, 12, 30, 0, 0, 1, 0, time.UTC)
	mu.Unlock()
	r1.Settle(true, 300)

	// Day-2 MaxRPD=1 MUST already be consumed (loader must NOT have wiped settled usage).
	_, wait, reason, err := g.ReserveOne(target, 100)
	if !errors.Is(err, quota.ErrQuotaExceeded) || reason != "max_rpd" || wait < 23*time.Hour {
		t.Fatalf("post-midnight settle lost Day-2 usage: err=%v reason=%q wait=%v", err, reason, wait)
	}
	if loadCalls != 1 {
		t.Fatalf("loader called %d times, want 1 (cold load only)", loadCalls)
	}

	// Verify compute5hWait selects the exact expiring index when len(recent5h) > Max5hRequests.
	base := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	g2 := quota.New(func(provider, keyID string, _ time.Time) (quota.WindowSnapshot, error) {
		return quota.WindowSnapshot{
			Recent5h: []time.Time{base.Add(-4 * time.Hour), base.Add(-3 * time.Hour), base.Add(-1 * time.Hour)},
		}, nil
	}, func() time.Time { return base })
	// 3 requests in window, limit lowered to 2 -> both -4h and -3h must expire -> wait = 2h (not 1h).
	_, wait5h, reason5h, err := g2.ReserveOne(quota.Target{ProviderID: "sub", KeyID: "k2", Max5hRequests: 2}, 0)
	if !errors.Is(err, quota.ErrQuotaExceeded) || reason5h != "max_5h_requests" || wait5h != 2*time.Hour {
		t.Fatalf("compute5hWait over-cap = (err=%v, reason=%q, wait=%v), want 2h", err, reason5h, wait5h)
	}

	// Blocked purely by in-flight requests -> 5s short retry-after.
	g3 := quota.New(nil, func() time.Time { return base })
	tInFlight := quota.Target{ProviderID: "sub", KeyID: "k3", Max5hRequests: 1}
	resv, _, _, err := g3.ReserveOne(tInFlight, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer resv.Settle(false, 0)
	_, inFlightWait, _, err := g3.ReserveOne(tInFlight, 0)
	if !errors.Is(err, quota.ErrQuotaExceeded) || inFlightWait != 5*time.Second {
		t.Fatalf("in-flight 5h wait = (%v, %v), want 5s", inFlightWait, err)
	}
}
