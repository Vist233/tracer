package budget

import (
	"context"
	"encoding/json"
	"time"
)

// Bank is where money is: PostgreSQL, through store (D-58: store implements this port). Every statement is one
// round trip, can be repeated without harm (R-a), and returns the leases it leaves, which reset memory (R-c).
type Bank interface {
	// Grant moves a block into this process's lease if at least min is free: a quarter of the free money, at
	// least want, never more than is free (D-64).
	Grant(ctx context.Context, account, want, min int64) (Granted, error)
	// Flush writes charges and attempts once (by request id) and returns this process's leases of the accounts.
	Flush(ctx context.Context, es []Entry, as []Attempt) (map[int64]int64, error)
	// Beat says this process is alive and returns all its leases; alive is false when it holds nothing in the
	// database (never took a lease, or was declared dead): then every local block is dropped (R1).
	Beat(ctx context.Context) (leases map[int64]int64, alive bool, err error)
	// Wanted lists accounts other processes could not get money from, with this process's lease.
	Wanted(ctx context.Context) ([]Want, error)
	// GiveBackPart returns up to amount of the lease and returns the lease left.
	GiveBackPart(ctx context.Context, account, amount int64) (int64, error)
	// GiveBack returns the whole lease.
	GiveBack(ctx context.Context, account int64) error
	// ReleaseDead gives back the leases of processes silent for longer than after.
	ReleaseDead(ctx context.Context, after time.Duration) (int64, error)
}

// Granted is the answer to a grant.
type Granted struct {
	Got       int64 // moved into the lease now
	Lease     int64 // the lease after it
	Elsewhere int64 // when nothing was granted: what other processes hold (BUG-37); wait rather than refuse
	Fresh     bool  // the process was registered anew: every other local block is not backed any more (R1)
}

// Entry is one charge (Amount < 0), keyed by its request id.
type Entry struct {
	RequestID string
	AccountID int64
	Amount    int64
	Detail    json.RawMessage
}

// Attempt is one send of a request.
type Attempt struct {
	RequestID             string
	N                     int
	Channel               string
	Input, Cached, Output int64
	Cost                  int64
}

// Want is an account another process needs money from, and how much of it this process holds.
type Want struct{ Account, Lease int64 }

// Shared is where limits are shared between gateways: Redis, through store. Calls on the request path carry a
// short deadline; a failure means "count here" (R-d).
type Shared interface {
	// Take takes at least need and up to want tokens from the shared bucket name (limit per window), or none and
	// how long until need are there.
	Take(ctx context.Context, name string, limit int64, per time.Duration, need, want int64) (got int64, wait time.Duration, err error)
	// Acquire takes a slot of name for id until ttl, if fewer than limit are taken; repeating it for the same id
	// is harmless (R-a), and a slot ends at its ttl without anybody (R-b).
	Acquire(ctx context.Context, name, id string, limit int64, ttl time.Duration) (bool, error)
	// Release gives the slot of id back.
	Release(ctx context.Context, name, id string) error
}

// Intervals of the loop.
const (
	flushEvery = time.Second
	beatEvery  = 10 * time.Second
	deadAfter  = time.Minute
	idleAfter  = 30 * time.Second
	stmtLimit  = 5 * time.Second // one statement
	emptyFor   = time.Second     // after a grant found no free money: answer without asking again (a credit shows within it)
)

// Run is the one loop that talks to the Bank (R-f: one writer of leases): merged grants when a request needs
// money, then each second the flush and the give-backs, every ten seconds a beat and the release of the dead.
// It returns when ctx ends, after a last flush and giving every lease back.
func (b *Budget) Run(ctx context.Context) {
	if b.o.Bank == nil {
		return
	}
	tick := b.o.Clock.NewTimer(flushEvery)
	defer tick.Stop()
	lastBeat := b.o.Clock.Now()
	b.beat(ctx)
	for {
		select {
		case <-ctx.Done():
			b.shutdown()
			return
		case <-b.kick:
			b.grants(ctx, false)
		case <-tick.C():
			tick.Reset(flushEvery)
			b.grants(ctx, true)
			b.flush(ctx)
			b.retryReleases(ctx)
			b.giveBackWanted(ctx)
			b.giveBackIdle(ctx)
			if b.o.Clock.Since(lastBeat) >= beatEvery {
				lastBeat = b.o.Clock.Now()
				b.beat(ctx)
				b.releaseDead(ctx)
			}
		}
	}
}

func (b *Budget) list() []*wallet {
	b.wmu.RLock()
	defer b.wmu.RUnlock()
	out := make([]*wallet, 0, len(b.wallets))
	for _, w := range b.wallets {
		out = append(out, w)
	}
	return out
}

func (b *Budget) ok() {
	now := b.o.Clock.Now()
	b.lastOK.Store(&now)
}

// grants asks for money for every wallet a request waits on, one grant per account however many wait, and, with
// topUp (once a second, not per request), tops up wallets that used half of their block.
func (b *Budget) grants(ctx context.Context, topUp bool) {
	for _, w := range b.list() {
		w.mu.Lock()
		need, low, avail := w.need, topUp && w.lowLocked(), w.availableLocked()
		w.mu.Unlock()
		if need == 0 && !low {
			continue
		}
		// Ask for what is missing (BUG-49), at least Options.Block ($0.1); the store gives a quarter of the free
		// money when that is more (D-64). Take whatever is free (min 1): a waiter whose worst
		// case still does not fit waits for the next grant, and hears 402 only when a grant found nothing free.
		sctx, cancel := context.WithTimeout(ctx, stmtLimit)
		g, err := b.o.Bank.Grant(sctx, w.account, max(need-avail, b.o.Block), 1)
		cancel()
		if err != nil {
			b.m.grantFail.Inc()
		} else {
			b.ok()
			if g.Fresh { // R1: registered anew; nothing else this process thought it held is backed
				for _, o := range b.list() {
					if o != w {
						o.mu.Lock()
						o.lease = 0
						o.mu.Unlock()
					}
				}
			}
		}
		w.mu.Lock()
		w.failed = err != nil
		if err == nil {
			w.lease, w.elsewhere, w.granted = g.Lease, g.Elsewhere, g.Got // a refused top-up is not retried until a grant succeeds
			w.empty = time.Time{}
			if g.Got == 0 { // nothing free: the same answer for a second, without asking again (BUG-69)
				w.empty = b.o.Clock.Now().Add(emptyFor)
			}
		}
		if need > 0 { // wake the requests waiting for this grant, answered or not
			w.need = 0
			close(w.asked)
			w.asked = make(chan struct{})
		}
		w.mu.Unlock()
	}
}

// flush writes the queued charges once a second. A failed flush keeps them and tries again: repeating it is
// harmless (R-a). pending falls only when PostgreSQL has them, and the lease is what it says (R-c).
func (b *Budget) flush(ctx context.Context) {
	b.qmu.Lock()
	es, as := b.entries, b.attempts
	b.entries, b.attempts = nil, nil
	b.qmu.Unlock()
	if len(es) == 0 && len(as) == 0 {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, stmtLimit)
	leases, err := b.o.Bank.Flush(sctx, es, as)
	cancel()
	if err != nil {
		b.m.flushFail.Inc()
		b.qmu.Lock()
		b.entries, b.attempts = append(es, b.entries...), append(as, b.attempts...)
		b.qmu.Unlock()
		return
	}
	paid := map[int64]int64{}
	for _, e := range es {
		paid[e.AccountID] -= e.Amount
	}
	for account, p := range paid {
		w := b.wallet(account)
		w.mu.Lock()
		w.pending -= p
		if l, ok := leases[account]; ok {
			w.lease = l
		}
		w.mu.Unlock()
	}
}

// beat tells PostgreSQL this process lives and takes the leases it reports as the truth.
func (b *Budget) beat(ctx context.Context) {
	sctx, cancel := context.WithTimeout(ctx, stmtLimit)
	leases, _, err := b.o.Bank.Beat(sctx)
	cancel()
	if err != nil {
		return
	}
	b.ok()
	known := map[int64]bool{}
	for _, w := range b.list() {
		known[w.account] = true
		w.mu.Lock()
		w.lease = leases[w.account] // absent: nothing held (or declared dead: R1)
		w.mu.Unlock()
	}
	for account, lease := range leases { // a lease no wallet knows: an idle give-back that failed (BUG-64)
		if !known[account] && lease > 0 {
			sctx, cancel := context.WithTimeout(ctx, stmtLimit)
			_ = b.o.Bank.GiveBack(sctx, account)
			cancel()
		}
	}
}

// giveBackWanted returns what this process does not need of accounts somebody else could not get money from.
func (b *Budget) giveBackWanted(ctx context.Context) {
	sctx, cancel := context.WithTimeout(ctx, stmtLimit)
	defer cancel()
	ws, err := b.o.Bank.Wanted(sctx)
	if err != nil {
		return
	}
	for _, want := range ws {
		w := b.wallet(want.Account)
		w.mu.Lock()
		spare := w.availableLocked()
		if spare > 0 {
			w.lease -= spare // out of reach before the statement, so no request spends it meanwhile (BUG-48)
		}
		w.mu.Unlock()
		if spare <= 0 {
			continue
		}
		left, err := b.o.Bank.GiveBackPart(sctx, want.Account, spare)
		if err != nil {
			return // the lease stays lowered here; the next beat reports the truth (R-c)
		}
		w.mu.Lock()
		w.lease, w.granted = left, 0
		w.mu.Unlock()
	}
}

// giveBackIdle returns the lease of an account nobody used for idleAfter and forgets its wallet. The wallet is
// forgotten first, under its lock, so a request arriving during the statement gets a new wallet and asks for
// money instead of spending the lease being returned (BUG-47). If the statement fails, the lease stays in
// PostgreSQL and the next grant reports it (R-c).
func (b *Budget) giveBackIdle(ctx context.Context) {
	now := b.o.Clock.Now()
	for _, w := range b.list() {
		b.wmu.Lock()
		w.mu.Lock()
		idle := now.Sub(w.used) >= idleAfter && w.reserved == 0 && w.pending == 0 && w.need == 0
		lease := w.lease
		if idle {
			w.gone = true // a request holding it looks the account up again and gets a new wallet
			delete(b.wallets, w.account)
		}
		w.mu.Unlock()
		b.wmu.Unlock()
		if idle && lease != 0 {
			sctx, cancel := context.WithTimeout(ctx, stmtLimit)
			_ = b.o.Bank.GiveBack(sctx, w.account)
			cancel()
		}
	}
	b.pruneLimiters(now)
}

// pruneLimiters forgets limiters unused for ten minutes (their windows are long over).
func (b *Budget) pruneLimiters(now time.Time) {
	b.lmu.Lock()
	defer b.lmu.Unlock()
	for name, l := range b.limiters {
		l.mu.Lock()
		if now.Sub(l.used) >= 10*time.Minute {
			delete(b.limiters, name)
		}
		l.mu.Unlock()
	}
}

func (b *Budget) releaseDead(ctx context.Context) {
	sctx, cancel := context.WithTimeout(ctx, stmtLimit)
	_, _ = b.o.Bank.ReleaseDead(sctx, deadAfter)
	cancel()
}

// retryReleases tries failed shared slot releases again; one that keeps failing ends at its deadline (R-b).
func (b *Budget) retryReleases(ctx context.Context) {
	b.qmu.Lock()
	rs := b.releases
	b.releases = nil
	b.qmu.Unlock()
	if len(rs) == 0 || b.o.Shared == nil {
		return
	}
	for _, s := range rs {
		sctx, cancel := context.WithTimeout(ctx, sharedTimeout)
		err := b.o.Shared.Release(sctx, s.name, s.id)
		cancel()
		if err != nil {
			b.qmu.Lock()
			b.releases = append(b.releases, s)
			b.qmu.Unlock()
		}
	}
}

// shutdown flushes once more and gives every lease back, with a fresh deadline (ctx is already over). What to
// give back comes from PostgreSQL (R-c): memory can hold less than the database after a grant whose reply was
// lost (BUG-68). Without an answer, the wallets with a lease are given back; the rest ends at the minute (R-b).
func (b *Budget) shutdown() {
	ctx, cancel := context.WithTimeout(context.Background(), 4*stmtLimit)
	defer cancel()
	b.flush(ctx)
	give := map[int64]bool{}
	if leases, _, err := b.o.Bank.Beat(ctx); err == nil {
		for account, lease := range leases {
			give[account] = lease > 0
		}
	}
	for _, w := range b.list() {
		w.mu.Lock()
		give[w.account] = give[w.account] || w.lease != 0
		w.mu.Unlock()
	}
	for account, yes := range give {
		if yes && b.o.Bank.GiveBack(ctx, account) == nil {
			if w := b.find(account); w != nil {
				w.mu.Lock()
				w.lease = 0
				w.mu.Unlock()
			}
		}
	}
}

// find returns the account's wallet if there is one, without creating it.
func (b *Budget) find(account int64) *wallet {
	b.wmu.RLock()
	defer b.wmu.RUnlock()
	return b.wallets[account]
}

// Pending reports how many charges wait for the flush, for tests and a gauge.
func (b *Budget) Pending() int {
	b.qmu.Lock()
	defer b.qmu.Unlock()
	return len(b.entries)
}
