package limiter

import (
	"sync"
	"testing"
	"time"
)

// fakeClock is a deterministic, manually-advanced clock. No sleeping anywhere
// in these tests: every refill/expiry is driven by advancing this clock.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}
func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}
func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}

// ---------------------------------------------------------------------------
// TokenBucket
// ---------------------------------------------------------------------------

// TestTokenBucketBurstThenThrottle: a fresh bucket allows exactly `capacity`
// immediate calls (the burst) and then throttles, with NO time advance.
func TestTokenBucketBurstThenThrottle(t *testing.T) {
	clk := newFakeClock()
	b := NewTokenBucket(3, 1, clk.Now) // cap 3, 1 token/sec

	for i := 0; i < 3; i++ {
		if !b.Allow() {
			t.Fatalf("burst call %d denied; the first `capacity` calls must succeed", i+1)
		}
	}
	// Bucket now empty; with no time advance the next call must be throttled.
	if b.Allow() {
		t.Fatal("4th call allowed: bucket should be empty and throttled (no refill yet)")
	}
}

// TestTokenBucketRefill: after the bucket is drained, advancing the clock
// refills proportionally to the rate, and capacity is the ceiling.
func TestTokenBucketRefill(t *testing.T) {
	clk := newFakeClock()
	b := NewTokenBucket(2, 2, clk.Now) // cap 2, 2 tokens/sec

	// Drain the burst.
	if !b.Allow() || !b.Allow() {
		t.Fatal("initial burst (2) must succeed")
	}
	if b.Allow() {
		t.Fatal("third call must be throttled before any refill")
	}

	// 0.5s at 2 tokens/sec => exactly 1 token back.
	clk.Advance(500 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("after 0.5s one token should have refilled (1 call allowed)")
	}
	if b.Allow() {
		t.Fatal("only one token refilled; a second immediate call must be throttled")
	}

	// Advance long enough to refill well past capacity; it must clamp at cap.
	clk.Advance(10 * time.Second)
	if got := b.Tokens(); got != 2 {
		t.Fatalf("tokens after long idle = %v, want clamped at capacity 2", got)
	}
	if !b.Allow() || !b.Allow() {
		t.Fatal("a full bucket must allow `capacity` calls again")
	}
	if b.Allow() {
		t.Fatal("bucket drained again; next call must throttle")
	}
}

// TestTokenBucketDisabled: a non-positive capacity disables limiting entirely
// (Allow always true) so a feature can be turned off via config.
func TestTokenBucketDisabled(t *testing.T) {
	b := NewTokenBucket(0, 0, nil)
	for i := 0; i < 1000; i++ {
		if !b.Allow() {
			t.Fatalf("disabled bucket denied call %d; capacity<=0 must always allow", i)
		}
	}
}

// ---------------------------------------------------------------------------
// KeyedLimiter
// ---------------------------------------------------------------------------

// TestKeyedLimiterPerKeyIsolation: each key has an independent bucket — one
// key exhausting its burst must not affect another.
func TestKeyedLimiterPerKeyIsolation(t *testing.T) {
	clk := newFakeClock()
	k := NewKeyedLimiter(2, 1, time.Hour, clk.Now)

	if !k.Allow("1.1.1.1") || !k.Allow("1.1.1.1") {
		t.Fatal("first IP burst (2) must succeed")
	}
	if k.Allow("1.1.1.1") {
		t.Fatal("first IP should now be throttled")
	}
	// A different IP has its own fresh full bucket.
	if !k.Allow("2.2.2.2") || !k.Allow("2.2.2.2") {
		t.Fatal("second IP must get an independent full bucket")
	}
	if k.Allow("2.2.2.2") {
		t.Fatal("second IP now throttled (independent of first)")
	}
}

// TestKeyedLimiterIdleReap: a bucket idle longer than the TTL is dropped so a
// scan of many distinct keys cannot grow memory unbounded; a returning key
// gets a fresh full bucket.
func TestKeyedLimiterIdleReap(t *testing.T) {
	clk := newFakeClock()
	k := NewKeyedLimiter(1, 1, time.Minute, clk.Now)

	if !k.Allow("a") {
		t.Fatal("first call for key a must succeed")
	}
	if k.Size() != 1 {
		t.Fatalf("Size = %d, want 1 live bucket", k.Size())
	}
	if k.Allow("a") {
		t.Fatal("key a burst (1) exhausted; second immediate call must throttle")
	}

	// Idle past the TTL, then a different key triggers the reap of "a".
	clk.Advance(2 * time.Minute)
	if !k.Allow("b") {
		t.Fatal("key b first call must succeed")
	}
	if k.Size() != 1 {
		t.Fatalf("Size = %d, want 1 (stale 'a' reaped, only 'b' live)", k.Size())
	}
	// "a" returning after reap gets a fresh full bucket (forgiving by design).
	if !k.Allow("a") {
		t.Fatal("key a after reap must get a fresh full bucket")
	}
}

// TestKeyedLimiterDisabled: capacity<=0 disables and never tracks keys.
func TestKeyedLimiterDisabled(t *testing.T) {
	k := NewKeyedLimiter(0, 0, time.Hour, nil)
	for i := 0; i < 100; i++ {
		if !k.Allow("x") {
			t.Fatalf("disabled keyed limiter denied call %d", i)
		}
	}
	if k.Size() != 0 {
		t.Fatalf("disabled keyed limiter Size = %d, want 0 (no tracking)", k.Size())
	}
}

// ---------------------------------------------------------------------------
// Cap
// ---------------------------------------------------------------------------

// TestCapAcquireRejectRelease: under-cap acquires succeed, the at-cap acquire
// is rejected, and releasing a slot (e.g. a disconnect) lets the next acquire
// in — the exact caps↔disconnect interaction the milestone requires.
func TestCapAcquireRejectRelease(t *testing.T) {
	c := NewCap(2)

	if !c.Acquire() {
		t.Fatal("1st acquire (under cap) must succeed")
	}
	if !c.Acquire() {
		t.Fatal("2nd acquire (at cap boundary) must succeed")
	}
	if c.InUse() != 2 {
		t.Fatalf("InUse = %d, want 2", c.InUse())
	}
	// At cap: rejected.
	if c.Acquire() {
		t.Fatal("3rd acquire must be rejected (cap is 2)")
	}
	// A holder disconnects -> slot freed -> next acquire admitted.
	c.Release()
	if c.InUse() != 1 {
		t.Fatalf("InUse after release = %d, want 1", c.InUse())
	}
	if !c.Acquire() {
		t.Fatal("acquire after a release must succeed (freed slot)")
	}
	if c.InUse() != 2 {
		t.Fatalf("InUse = %d, want 2 after re-acquire", c.InUse())
	}
}

// TestCapOverReleaseClamped: releasing more than acquired must not underflow.
func TestCapOverReleaseClamped(t *testing.T) {
	c := NewCap(1)
	c.Release() // never acquired
	c.Release()
	if c.InUse() != 0 {
		t.Fatalf("InUse = %d, want 0 (release clamped at zero)", c.InUse())
	}
	if !c.Acquire() {
		t.Fatal("acquire after spurious releases must still work")
	}
}

// TestCapDisabled: max<=0 disables the cap (always acquirable, untracked).
func TestCapDisabled(t *testing.T) {
	c := NewCap(0)
	for i := 0; i < 1000; i++ {
		if !c.Acquire() {
			t.Fatalf("disabled cap rejected acquire %d", i)
		}
	}
	if c.InUse() != 0 || c.Max() != 0 {
		t.Fatalf("disabled cap InUse=%d Max=%d, want 0/0", c.InUse(), c.Max())
	}
}

// TestCapConcurrent exercises the cap under the race detector: N goroutines
// acquire/release; InUse must never exceed the cap and ends at zero.
func TestCapConcurrent(t *testing.T) {
	const cap = 8
	c := NewCap(cap)
	var wg sync.WaitGroup
	for i := 0; i < 200; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if c.Acquire() {
				if n := c.InUse(); n > cap {
					t.Errorf("InUse = %d exceeded cap %d", n, cap)
				}
				c.Release()
			}
		}()
	}
	wg.Wait()
	if c.InUse() != 0 {
		t.Fatalf("InUse = %d after all release, want 0", c.InUse())
	}
}
