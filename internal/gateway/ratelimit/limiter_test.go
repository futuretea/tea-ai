package ratelimit_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/futuretea/tea-ai/internal/gateway/ratelimit"
)

func TestLimiterConcurrencySiblingShiftFIFOWaitAndTimeout(t *testing.T) {
	lim := ratelimit.New(nil)
	targets := []ratelimit.Target{
		{ProviderID: "sub", KeyID: "k1", MaxConcurrency: 1},
		{ProviderID: "sub", KeyID: "k2", MaxConcurrency: 1},
	}

	// First two requests immediately acquire k1 then sibling k2.
	i1, l1, _, err := lim.Acquire(context.Background(), targets, time.Second)
	if err != nil || i1 != 0 {
		t.Fatalf("req1 = (%d, %v), want (0, nil)", i1, err)
	}
	i2, l2, _, err := lim.Acquire(context.Background(), targets, time.Second)
	if err != nil || i2 != 1 {
		t.Fatalf("req2 = (%d, %v), want (1, nil)", i2, err)
	}

	// Queue two waiters strictly in order (w1 then w2).
	orderCh := make(chan int, 2)
	var wg sync.WaitGroup
	startWaiter := func(id int) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			idx, lease, _, err := lim.Acquire(context.Background(), targets, 2*time.Second)
			if err != nil {
				t.Errorf("waiter %d failed: %v", id, err)
				return
			}
			orderCh <- id
			// Keep slot briefly so next waiter only wakes on second release.
			time.Sleep(15 * time.Millisecond)
			_ = idx
			lease.Release()
		}()
	}

	startWaiter(1)
	time.Sleep(25 * time.Millisecond)
	startWaiter(2)
	time.Sleep(25 * time.Millisecond)

	// A 3rd request with a short queue timeout must return ErrCapacity.
	_, _, retryAfter, err := lim.Acquire(context.Background(), targets, 30*time.Millisecond)
	if !errors.Is(err, ratelimit.ErrCapacity) || retryAfter < time.Second {
		t.Fatalf("expected ErrCapacity with retryAfter>=1s, got err=%v retry=%v", err, retryAfter)
	}

	// Release k1 then k2; w1 must wake strictly before w2 (FIFO).
	l1.Release()
	time.Sleep(25 * time.Millisecond)
	l2.Release()
	wg.Wait()
	close(orderCh)

	var order []int
	for id := range orderCh {
		order = append(order, id)
	}
	if len(order) != 2 || order[0] != 1 || order[1] != 2 {
		t.Fatalf("expected FIFO wakeup [1 2], got %v", order)
	}
}

func TestLimiterAccountsAtOncePerEgressAndSameKeyReuse(t *testing.T) {
	lim := ratelimit.New(nil)
	k1 := ratelimit.Target{ProviderID: "cp", KeyID: "k1", ProxyURL: "http://proxy-a.local:8080", MaxConcurrency: 2, AccountsAtOnce: 1}
	k2 := ratelimit.Target{ProviderID: "cp", KeyID: "k2", ProxyURL: "http://proxy-a.local:8080", MaxConcurrency: 2, AccountsAtOnce: 1}
	k3 := ratelimit.Target{ProviderID: "cp", KeyID: "k3", ProxyURL: "http://proxy-b.local:8080", MaxConcurrency: 2, AccountsAtOnce: 1}

	// Activate k1 on proxy-a.
	_, l1a, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k1}, time.Second)
	if err != nil {
		t.Fatalf("k1 first acquire: %v", err)
	}
	// Second concurrent call on already-active k1 is allowed (max_concurrency=2, does NOT use a 2nd account slot!).
	_, l1b, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k1}, time.Second)
	if err != nil {
		t.Fatalf("k1 second concurrent acquire should reuse active key slot: %v", err)
	}
	// Activating k2 on the SAME proxy-a must be blocked by accounts_at_once=1.
	if _, _, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k2}, 40*time.Millisecond); !errors.Is(err, ratelimit.ErrCapacity) {
		t.Fatalf("k2 on same egress should block on accounts_at_once=1, got %v", err)
	}
	// Activating k3 on a DIFFERENT proxy-b is in an independent egress bucket and succeeds immediately.
	_, l3, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k3}, time.Second)
	if err != nil {
		t.Fatalf("k3 on distinct proxy should succeed: %v", err)
	}
	l3.Release()

	// Releasing only one of k1's two in-flight leases keeps k1 active, so k2 stays blocked.
	l1a.Release()
	if _, _, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k2}, 40*time.Millisecond); !errors.Is(err, ratelimit.ErrCapacity) {
		t.Fatalf("k2 should stay blocked while k1 still has 1 active request, got %v", err)
	}

	// Releasing k1's final lease frees the proxy-a active-account slot so k2 immediately acquires.
	l1b.Release()
	_, l2, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k2}, time.Second)
	if err != nil {
		t.Fatalf("k2 should acquire after k1 fully drained: %v", err)
	}
	l2.Release()
}

func TestLimiterRPMSiblingShiftWindowExpiryAndAcquireRPMSlot(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	lim := ratelimit.New(nowFn)
	targets := []ratelimit.Target{
		{ProviderID: "sub", KeyID: "k1", MaxRPM: 1},
		{ProviderID: "sub", KeyID: "k2", MaxRPM: 1},
	}

	i1, l1, _, err := lim.Acquire(context.Background(), targets, time.Second)
	if err != nil || i1 != 0 {
		t.Fatalf("first acquire = (%d, %v)", i1, err)
	}
	l1.Release()

	// k1 is at RPM=1; next call shifts immediately to k2 without waiting.
	i2, l2, _, err := lim.Acquire(context.Background(), targets, time.Second)
	if err != nil || i2 != 1 {
		t.Fatalf("second acquire should shift to k2: (%d, %v)", i2, err)
	}
	l2.Release()

	// Both k1 and k2 are at RPM=1; still blocked at +60s (61s window slack!).
	advance(60 * time.Second)
	if _, _, _, err := lim.Acquire(context.Background(), targets, 30*time.Millisecond); !errors.Is(err, ratelimit.ErrCapacity) {
		t.Fatalf("expected RPM still saturated at +60s (61s slack), got %v", err)
	}

	// Advancing past 61s frees k1 immediately.
	advance(2 * time.Second)
	i3, l3, _, err := lim.Acquire(context.Background(), targets, time.Second)
	if err != nil || i3 != 0 {
		t.Fatalf("expected k1 free after 62s, got (%d, %v)", i3, err)
	}
	defer l3.Release()

	// AcquireRPMSlot enforces subsequent WS turns on k1 without blocking on concurrency.
	if _, err := lim.AcquireRPMSlot(context.Background(), targets[0], 30*time.Millisecond); !errors.Is(err, ratelimit.ErrCapacity) {
		t.Fatalf("expected AcquireRPMSlot saturated immediately after RPM=1 hit, got %v", err)
	}
	advance(62 * time.Second)
	if _, err := lim.AcquireRPMSlot(context.Background(), targets[0], time.Second); err != nil {
		t.Fatalf("expected AcquireRPMSlot to succeed after window expiry, got %v", err)
	}
}

func TestLimiterCancelVsReleaseRaceNeverLeaksSlot(t *testing.T) {
	lim := ratelimit.New(nil)
	target := []ratelimit.Target{{ProviderID: "p", KeyID: "k1", MaxConcurrency: 1}}

	for range 80 {
		_, hold, _, err := lim.Acquire(context.Background(), target, time.Second)
		if err != nil {
			t.Fatalf("initial acquire: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var acquired atomic.Bool
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, lease, _, err := lim.Acquire(ctx, target, time.Second)
			if err == nil {
				acquired.Store(true)
				lease.Release()
			}
		}()
		time.Sleep(time.Millisecond)
		// Race cancel() and hold.Release() concurrently.
		var race sync.WaitGroup
		race.Add(2)
		go func() { defer race.Done(); cancel() }()
		go func() { defer race.Done(); hold.Release() }()
		race.Wait()
		wg.Wait()

		// After both finish, slot MUST be completely free (never leaked!).
		_, check, _, err := lim.Acquire(context.Background(), target, 100*time.Millisecond)
		if err != nil {
			t.Fatalf("slot leaked after cancel/release race (acquired=%v): %v", acquired.Load(), err)
		}
		check.Release()
	}
}

func TestLimiterHotReloadProxyChangeNoPermanentEgressLeakAndRPMFIFO(t *testing.T) {
	// 1. P1-5: Changing a key's proxy_url via hot reload while a previous request
	//    is still active on proxyA must NOT leak k1 in egressActive[proxyA].
	lim := ratelimit.New(nil)
	k1ProxyA := ratelimit.Target{ProviderID: "cp", KeyID: "k1", ProxyURL: "HTTP://Proxy-A.Local:8080/", MaxConcurrency: 2, AccountsAtOnce: 1}
	k1ProxyB := ratelimit.Target{ProviderID: "cp", KeyID: "k1", ProxyURL: "http://proxy-b.local:8080", MaxConcurrency: 2, AccountsAtOnce: 1}
	k2ProxyA := ratelimit.Target{ProviderID: "cp", KeyID: "k2", ProxyURL: "http://proxy-a.local:8080", MaxConcurrency: 2, AccountsAtOnce: 1}

	_, l1, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k1ProxyA}, time.Second)
	if err != nil {
		t.Fatalf("k1 proxyA acquire: %v", err)
	}
	// k2 on canonicalized same proxyA must block while k1 is active on proxyA.
	if _, _, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k2ProxyA}, 30*time.Millisecond); !errors.Is(err, ratelimit.ErrCapacity) {
		t.Fatalf("k2 on same canonicalized proxyA should block: %v", err)
	}
	// Hot-reload moves k1 to proxyB while l1 is still active on proxyA.
	_, l2, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k1ProxyB}, time.Second)
	if err != nil {
		t.Fatalf("k1 proxyB acquire: %v", err)
	}
	// Release l1 (proxyA) while l2 (proxyB) is still in flight -> proxyA slot MUST free immediately!
	l1.Release()
	_, l3, _, err := lim.Acquire(context.Background(), []ratelimit.Target{k2ProxyA}, time.Second)
	if err != nil {
		t.Fatalf("k2 on proxyA permanently deadlocked after hot-reload proxy switch: %v", err)
	}
	l3.Release()
	l2.Release()

	// 2. P1-5: When an RPM window expires, a new arrival calling Acquire must NOT
	//    jump the line ahead of an already-queued older FIFO waiter.
	var mu sync.Mutex
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	rpmLim := ratelimit.New(nowFn)
	rpmTarget := []ratelimit.Target{{ProviderID: "sub", KeyID: "k1", MaxRPM: 1}}
	_, initL, _, err := rpmLim.Acquire(context.Background(), rpmTarget, time.Second)
	if err != nil {
		t.Fatalf("init RPM acquire: %v", err)
	}
	initL.Release()

	olderDone := make(chan error, 1)
	go func() {
		_, l, _, err := rpmLim.Acquire(context.Background(), rpmTarget, 2*time.Second)
		if err == nil {
			l.Release()
		}
		olderDone <- err
	}()
	time.Sleep(30 * time.Millisecond)

	// Advance clock past 61s window, then immediately send a new caller BEFORE older waiter's timer fires.
	advance(62 * time.Second)
	_, _, _, newErr := rpmLim.Acquire(context.Background(), rpmTarget, 40*time.Millisecond)
	if !errors.Is(newErr, ratelimit.ErrCapacity) {
		t.Fatalf("new arrival jumped FIFO line ahead of older queued RPM waiter: err=%v", newErr)
	}
	if err := <-olderDone; err != nil {
		t.Fatalf("older queued RPM waiter did not receive freed slot: %v", err)
	}
}

func TestLimiterMinIntervalPacingJitterAndWSTurns(t *testing.T) {
	// 1. Multi-key pacing bypasses cooling key immediately to ready sibling.
	var mu sync.Mutex
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }

	lim := ratelimit.New(nowFn)
	lim.SetJitterFunc(func(base time.Duration) time.Duration { return base / 5 }) // +20% deterministic jitter

	pair := []ratelimit.Target{
		{ProviderID: "cp", KeyID: "k1", MinInterval: 100 * time.Millisecond},
		{ProviderID: "cp", KeyID: "k2", MinInterval: 100 * time.Millisecond},
	}
	idx1, l1, _, err := lim.Acquire(context.Background(), pair, time.Second)
	if err != nil || idx1 != 0 {
		t.Fatalf("first acquire = (%d, %v), want idx=0", idx1, err)
	}
	l1.Release()

	// Within k1's 120ms jittered interval, Acquire immediately shifts to k2 without blocking.
	idx2, l2, _, err := lim.Acquire(context.Background(), pair, time.Second)
	if err != nil || idx2 != 1 {
		t.Fatalf("second acquire during k1 pacing window = (%d, %v), want sibling idx=1", idx2, err)
	}
	l2.Release()

	// Both keys are now inside 120ms window: advancing only 100ms is NOT enough due to +20ms jitter.
	advance(100 * time.Millisecond)
	_, _, _, capErr := lim.Acquire(context.Background(), pair[:1], 10*time.Millisecond)
	if !errors.Is(capErr, ratelimit.ErrCapacity) {
		t.Fatalf("expected ErrCapacity inside +20%% jittered pacing window, got %v", capErr)
	}
	advance(25 * time.Millisecond)
	idx3, l3, _, err := lim.Acquire(context.Background(), pair[:1], time.Second)
	if err != nil || idx3 != 0 {
		t.Fatalf("acquire after jittered pacing window expired = (%d, %v), want idx=0", idx3, err)
	}
	l3.Release()

	// 2. Real-clock single-key pacing transparently queues and enforces WebSocket turn spacing.
	realLim := ratelimit.New(nil)
	realLim.SetJitterFunc(nil)
	single := ratelimit.Target{ProviderID: "cp", KeyID: "solo", MinInterval: 60 * time.Millisecond}

	start := time.Now()
	_, rl, _, err := realLim.Acquire(context.Background(), []ratelimit.Target{single}, time.Second)
	if err != nil {
		t.Fatalf("real acquire 1: %v", err)
	}
	rl.Release()

	if _, err := realLim.AcquireRPMSlot(context.Background(), single, time.Second); err != nil {
		t.Fatalf("WS turn pacing AcquireRPMSlot: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 45*time.Millisecond {
		t.Fatalf("WS turn pacing did not wait MinInterval: elapsed=%v", elapsed)
	}

	// 3. P0-1 regression: combined MaxConcurrency=2 + MinInterval=80ms MUST NOT lose wakeup
	//    when queued waiters enter after nextAllowed expired and an earlier waiter finishes
	//    faster than MinInterval.
	if !ratelimit.New(nil).HasJitter() || ratelimit.New(nowFn).HasJitter() {
		t.Fatalf("HasJitter mismatch: prod=%v customClock=%v", ratelimit.New(nil).HasJitter(), ratelimit.New(nowFn).HasJitter())
	}
	combLim := ratelimit.New(nil)
	combLim.SetJitterFunc(nil)
	combTarget := []ratelimit.Target{{ProviderID: "kimi-code", KeyID: "k1", MaxConcurrency: 2, MinInterval: 80 * time.Millisecond}}

	_, cl1, _, err := combLim.Acquire(context.Background(), combTarget, time.Second)
	if err != nil {
		t.Fatalf("comb req1: %v", err)
	}
	time.Sleep(90 * time.Millisecond)
	_, cl2, _, err := combLim.Acquire(context.Background(), combTarget, time.Second)
	if err != nil {
		t.Fatalf("comb req2: %v", err)
	}
	// Wait until nextAllowed has passed so both w3 and w4 enqueue solely on MaxConcurrency=2.
	time.Sleep(90 * time.Millisecond)

	w3Ch := make(chan *ratelimit.Lease, 1)
	w4ErrCh := make(chan error, 1)
	go func() {
		_, l, _, err := combLim.Acquire(context.Background(), combTarget, 2*time.Second)
		if err != nil {
			w3Ch <- nil
			return
		}
		w3Ch <- l
	}()
	time.Sleep(15 * time.Millisecond)
	go func() {
		_, l, _, err := combLim.Acquire(context.Background(), combTarget, 2*time.Second)
		if err == nil {
			l.Release()
		}
		w4ErrCh <- err
	}()
	time.Sleep(15 * time.Millisecond)

	// Release req1 -> dispatches w3 (sets fresh nextAllowed=+80ms). Then immediately release req2 & w3
	// so key becomes completely idle while w4 is still inside w3's 80ms pacing window.
	cl1.Release()
	cl3 := <-w3Ch
	if cl3 == nil {
		t.Fatalf("w3 failed to acquire after req1 release")
	}
	cl2.Release()
	cl3.Release()

	waitStart := time.Now()
	select {
	case err := <-w4ErrCh:
		if err != nil {
			t.Fatalf("w4 suffered lost wakeup under MaxConcurrency+MinInterval: %v", err)
		}
		if elapsed := time.Since(waitStart); elapsed > 600*time.Millisecond {
			t.Fatalf("w4 took too long to wake up after pacing window: %v", elapsed)
		}
	case <-time.After(1 * time.Second):
		t.Fatalf("w4 hung due to lost wakeup under MaxConcurrency+MinInterval")
	}
}
