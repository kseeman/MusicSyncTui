// Package limiter provides the small, deterministic hardening primitives M6
// needs: a token-bucket rate limiter and a counting cap (semaphore). Both take
// an injected clock so every behaviour (burst, throttle, refill, at-cap
// rejection, slot release on disconnect) is unit-testable without sleeping.
//
// Zero third-party dependencies (stdlib only). These primitives are transport
// agnostic; the SSH/audio layers wire them with config-derived limits.
package limiter

import (
	"sync"
	"time"
)

// Clock is the minimal time source the limiter needs. Production passes
// time.Now; tests pass a controllable fake so refill/expiry is deterministic.
type Clock func() time.Time

// TokenBucket is a classic token-bucket rate limiter. It starts full (capacity
// tokens), refills at rate tokens/second up to capacity, and Allow consumes one
// token if available. It is safe for concurrent use. A zero/negative capacity
// disables limiting (Allow always returns true) so a feature can be turned off
// via config without special-casing every call site.
type TokenBucket struct {
	now      Clock
	capacity float64
	rate     float64 // tokens per second

	mu     sync.Mutex
	tokens float64
	last   time.Time
}

// NewTokenBucket builds a bucket with the given capacity (max burst) and
// refillPerSec (sustained rate). It starts full. now must be non-nil.
func NewTokenBucket(capacity, refillPerSec float64, now Clock) *TokenBucket {
	if now == nil {
		now = time.Now
	}
	return &TokenBucket{
		now:      now,
		capacity: capacity,
		rate:     refillPerSec,
		tokens:   capacity,
		last:     now(),
	}
}

// refillLocked advances the token count for elapsed time. Caller holds mu.
func (b *TokenBucket) refillLocked() {
	t := b.now()
	if t.After(b.last) {
		elapsed := t.Sub(b.last).Seconds()
		b.tokens += elapsed * b.rate
		if b.tokens > b.capacity {
			b.tokens = b.capacity
		}
		b.last = t
	}
}

// Allow consumes one token and reports whether it was available. With a
// non-positive capacity limiting is disabled and Allow always returns true.
func (b *TokenBucket) Allow() bool {
	if b.capacity <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked()
	if b.tokens >= 1 {
		b.tokens--
		return true
	}
	return false
}

// Tokens returns the current (post-refill) token count. Test/diagnostic.
func (b *TokenBucket) Tokens() float64 {
	if b.capacity <= 0 {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked()
	return b.tokens
}

// KeyedLimiter applies an independent TokenBucket per key (e.g. per client IP).
// Buckets are created lazily and reaped when idle for the configured TTL so a
// flood of distinct keys cannot grow the map unbounded.
type KeyedLimiter struct {
	now          Clock
	capacity     float64
	refillPerSec float64
	idleTTL      time.Duration

	mu      sync.Mutex
	buckets map[string]*keyedEntry
}

type keyedEntry struct {
	b        *TokenBucket
	lastSeen time.Time
}

// NewKeyedLimiter builds a per-key limiter. idleTTL bounds memory: a key's
// bucket is dropped after idleTTL with no activity (a returning key just gets a
// fresh full bucket, which is the desired forgiving behaviour). now must be
// non-nil for deterministic tests.
func NewKeyedLimiter(capacity, refillPerSec float64, idleTTL time.Duration, now Clock) *KeyedLimiter {
	if now == nil {
		now = time.Now
	}
	if idleTTL <= 0 {
		idleTTL = time.Hour
	}
	return &KeyedLimiter{
		now:          now,
		capacity:     capacity,
		refillPerSec: refillPerSec,
		idleTTL:      idleTTL,
		buckets:      make(map[string]*keyedEntry),
	}
}

// Allow consumes a token for key. Disabled (always true) when capacity<=0.
func (k *KeyedLimiter) Allow(key string) bool {
	if k.capacity <= 0 {
		return true
	}
	now := k.now()
	k.mu.Lock()
	defer k.mu.Unlock()
	k.reapLocked(now)
	e := k.buckets[key]
	if e == nil {
		e = &keyedEntry{b: NewTokenBucket(k.capacity, k.refillPerSec, k.now)}
		k.buckets[key] = e
	}
	e.lastSeen = now
	return e.b.Allow()
}

// reapLocked drops buckets idle longer than idleTTL. Caller holds mu.
func (k *KeyedLimiter) reapLocked(now time.Time) {
	for key, e := range k.buckets {
		if now.Sub(e.lastSeen) > k.idleTTL {
			delete(k.buckets, key)
		}
	}
}

// Size returns the number of live per-key buckets. Test/diagnostic.
func (k *KeyedLimiter) Size() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	return len(k.buckets)
}

// Cap is a counting semaphore: a fixed number of slots that can be acquired and
// released. It enforces resource ceilings (max rooms, max listeners per room,
// max SSH sessions). A non-positive max disables the cap (Acquire always
// succeeds) so a limit can be turned off via config.
type Cap struct {
	max int

	mu   sync.Mutex
	used int
}

// NewCap builds a cap allowing at most max concurrent holders. max<=0 disables
// the cap.
func NewCap(max int) *Cap {
	return &Cap{max: max}
}

// Acquire takes a slot, returning false if the cap is full. A disabled cap
// (max<=0) always returns true and does not track usage.
func (c *Cap) Acquire() bool {
	if c.max <= 0 {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used >= c.max {
		return false
	}
	c.used++
	return true
}

// Release frees a previously-acquired slot. Releasing more than acquired is
// clamped at zero (defensive; a double-release is a bug but must not underflow).
func (c *Cap) Release() {
	if c.max <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used > 0 {
		c.used--
	}
}

// InUse returns the number of currently-held slots. Test/diagnostic.
func (c *Cap) InUse() int {
	if c.max <= 0 {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

// Max returns the configured ceiling (0 = unlimited).
func (c *Cap) Max() int { return c.max }
