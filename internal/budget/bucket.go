package budget

import (
	"context"
	"math"
	"sync"
	"time"
)

// bucket is a token bucket: at most burst tokens, refilled at rate per second. It is pure: the time is passed
// in, so it is tested without waiting and enumerated without threads. Tokens may go below zero (debt): a
// request that used more than it reserved pays it back before anybody else is admitted.
type bucket struct {
	tokens, burst, rate float64
	at                  time.Time
}

func newBucket(limit int64, per time.Duration, now time.Time) *bucket {
	return &bucket{tokens: float64(limit), burst: float64(limit), rate: float64(limit) / per.Seconds(), at: now}
}

func (b *bucket) refill(now time.Time) {
	if now.After(b.at) {
		b.tokens = math.Min(b.burst, b.tokens+b.rate*now.Sub(b.at).Seconds())
		b.at = now
	}
}

// take takes n tokens, or says how long until n are there.
func (b *bucket) take(n int64, now time.Time) (ok bool, wait time.Duration) {
	b.refill(now)
	if b.tokens >= float64(n) {
		b.tokens -= float64(n)
		return true, 0
	}
	return false, time.Duration((float64(n) - b.tokens) / b.rate * float64(time.Second))
}

// give returns n tokens (or, negative, books a debt). Never above burst.
func (b *bucket) give(n int64, now time.Time) {
	b.refill(now)
	b.tokens = math.Min(b.burst, b.tokens+float64(n))
}

// limiter is one limit of one key (or of one key and model): requests or tokens per minute. Without a shared
// source it is its local bucket and exact. With one (Redis) it takes blocks from the shared bucket and spends
// them here, so the request path talks to Redis only when its block runs out, and never more than the limit is
// admitted in total: a token is used only after it was taken from the shared bucket (D-62). While the shared
// source is down it falls back to the local bucket (R-d).
type limiter struct {
	name  string // carries the limit: a changed limit is a new limiter (state belongs to a configuration)
	limit int64
	mu    sync.Mutex
	local *bucket
	have  int64     // tokens taken from the shared bucket and not used yet; below zero: a debt
	until time.Time // the shared bucket said it is empty until then: refuse here without asking again
	used  time.Time
}

// limitPer is the window of every limit.
const limitPer = time.Minute

// block is how much a limiter takes from the shared bucket at once: a tenth of the limit, at least what this
// request needs. Fewer may be admitted than the limit by at most instances × block; never more.
func (l *limiter) block(need int64) int64 { return max(need, l.limit/10, 1) }

// take takes n tokens. shared is nil when limits count here (no Redis, or Redis down); then the local bucket
// decides. It reports where the tokens came from, so they are given back to the same place (R-f).
func (l *limiter) take(ctx context.Context, n int64, now time.Time, shared Shared) (ok, fromShared bool, wait time.Duration, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.used = now
	if shared == nil {
		ok, wait = l.local.take(n, now)
		return ok, false, wait, nil
	}
	if l.have < n && now.Before(l.until) {
		return false, true, l.until.Sub(now), nil // a flood of refused requests does not reach Redis
	}
	if l.have < n-l.limit {
		l.have = n - l.limit // a debt beyond one window is forgiven: the shared bucket never holds more (BUG-60)
	}
	if l.have < n {
		// Under the lock: concurrent requests of one key wait for one top-up instead of each taking a block.
		cctx, cancel := context.WithTimeout(ctx, sharedTimeout)
		got, w, err := shared.Take(cctx, l.name, l.limit, limitPer, n-l.have, l.block(n-l.have))
		cancel()
		if err != nil {
			ok, wait = l.local.take(n, now)
			return ok, false, wait, err
		}
		l.have += got
		if l.have < n {
			l.until = now.Add(w)
			return false, true, w, nil
		}
	}
	l.have -= n
	return true, true, 0, nil
}

// give returns n tokens (negative: a debt) to where they were taken from.
func (l *limiter) give(n int64, fromShared bool, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.used = now
	if fromShared {
		l.have = min(l.have+n, l.block(1)) // at most a block stays here; more would be spent on top of the shared bucket (BUG-51)
	} else {
		l.local.give(n, now)
	}
}
