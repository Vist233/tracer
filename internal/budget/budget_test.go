package budget

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

var t0 = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

// bank is PostgreSQL in memory for one process, with the same rules as store/money.go: grants only from free
// money, a charge once per request id, the lease and held lowered by the part the lease covers. It can fail a
// statement before or after doing it ("lost": done, reply lost).
type bank struct {
	mu                    sync.Mutex
	balance, held         map[int64]int64
	lease                 map[int64]int64
	seen                  map[string]bool
	registered            bool
	elsewhere             int64
	fail, lost            map[string]int // statement → how many times to fail before / after doing it
	grants, flushes, give int
}

func newBank(balances map[int64]int64) *bank {
	return &bank{balance: balances, held: map[int64]int64{}, lease: map[int64]int64{}, seen: map[string]bool{}, fail: map[string]int{}, lost: map[string]int{}}
}

var errDown = errors.New("down")

func (k *bank) failing(stmt string) (before, after bool) {
	if k.fail[stmt] > 0 {
		k.fail[stmt]--
		return true, false
	}
	if k.lost[stmt] > 0 {
		k.lost[stmt]--
		return false, true
	}
	return false, false
}

func (k *bank) Grant(_ context.Context, account, want, min int64) (Granted, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if b, _ := k.failing("grant"); b {
		return Granted{}, errDown
	}
	k.grants++
	g := Granted{Fresh: !k.registered}
	if !k.registered {
		k.registered = true
		k.lease = map[int64]int64{}
	}
	if free := k.balance[account] - k.held[account]; free >= min {
		g.Got = minI(free, max(want, free/4)) // as the store: a quarter, at least want (D-64)
		k.held[account] += g.Got
		k.lease[account] += g.Got
	} else {
		g.Elsewhere = k.elsewhere
	}
	g.Lease = k.lease[account]
	return g, nil
}

func minI(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func (k *bank) Flush(_ context.Context, es []Entry, _ []Attempt) (map[int64]int64, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	before, after := k.failing("flush")
	if before {
		return nil, errDown
	}
	k.flushes++
	out := map[int64]int64{}
	for _, e := range es {
		if !k.seen[e.RequestID] {
			k.seen[e.RequestID] = true
			spent := -e.Amount
			covered := minI(spent, k.lease[e.AccountID])
			k.balance[e.AccountID] -= spent
			k.lease[e.AccountID] -= covered
			k.held[e.AccountID] -= covered
		}
		out[e.AccountID] = k.lease[e.AccountID]
	}
	if after {
		return nil, errDown
	}
	return out, nil
}

func (k *bank) Beat(context.Context) (map[int64]int64, bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if b, _ := k.failing("beat"); b {
		return nil, false, errDown
	}
	out := map[int64]int64{}
	for a, l := range k.lease {
		out[a] = l
	}
	return out, k.registered, nil
}

// die is another process declaring this one dead: its leases go back.
func (k *bank) die() {
	k.mu.Lock()
	defer k.mu.Unlock()
	for a, l := range k.lease {
		k.held[a] -= l
	}
	k.lease, k.registered = map[int64]int64{}, false
}

func (k *bank) Wanted(context.Context) ([]Want, error) { return nil, nil }

func (k *bank) GiveBackPart(_ context.Context, account, amount int64) (int64, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	back := minI(amount, k.lease[account])
	k.lease[account] -= back
	k.held[account] -= back
	return k.lease[account], nil
}

func (k *bank) GiveBack(_ context.Context, account int64) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.give++
	k.held[account] -= k.lease[account]
	delete(k.lease, account)
	return nil
}

func (k *bank) ReleaseDead(context.Context, time.Duration) (int64, error) { return 0, nil }

// check: held = sum of leases (one process), and nothing reserved or pending after every request ended.
func (k *bank) check(t *testing.T, b *Budget) {
	t.Helper()
	k.mu.Lock()
	for a, h := range k.held {
		if h != k.lease[a] {
			t.Fatalf("account %d: held %d, lease %d", a, h, k.lease[a])
		}
	}
	k.mu.Unlock()
	for _, w := range b.list() {
		w.mu.Lock()
		r, p := w.reserved, w.pending
		w.mu.Unlock()
		if r != 0 || p != 0 {
			t.Fatalf("account %d: reserved %d pending %d after everything ended", w.account, r, p)
		}
	}
}

var price = Price{Input: 1_000_000, Cached: 100_000, Output: 2_000_000, MaxOutput: 100} // $1 / $0.1 / $2 per M

func who(key, account int64, l reqctx.Limits) *reqctx.Principal {
	return &reqctx.Principal{KeyID: key, AccountID: account, Limits: l}
}

func newTest(t *testing.T, k Bank, sh Shared, clk clock.Clock) *Budget {
	b := New(Options{Bank: k, Shared: sh, Clock: clk, Block: 1000, Wait: 200 * time.Millisecond})
	b.SetPrices(map[string]Price{"paid": price})
	return b
}

func usage(in, out int64) protocol.Usage {
	return protocol.Usage{PromptTokens: in, CompletionTokens: out}
}

func TestBucket(t *testing.T) {
	b := newBucket(60, time.Minute, t0)
	for range 60 {
		if ok, _ := b.take(1, t0); !ok {
			t.Fatal("a full bucket refused")
		}
	}
	ok, wait := b.take(1, t0)
	if ok || wait != time.Second {
		t.Fatalf("empty: ok=%v wait=%v, want a second", ok, wait)
	}
	if ok, _ := b.take(1, t0.Add(time.Second)); !ok {
		t.Fatal("not refilled after a second")
	}
	b.give(-10, t0.Add(time.Second)) // a debt
	if ok, wait := b.take(1, t0.Add(time.Second)); ok || wait < 10*time.Second {
		t.Fatalf("a debt of 10 was not paid first: ok=%v wait=%v", ok, wait)
	}
	b.give(1000, t0.Add(time.Hour))
	if b.tokens != 60 {
		t.Fatalf("given back above burst: %v", b.tokens)
	}
}

func TestCost(t *testing.T) {
	for _, c := range []struct {
		in, cached, out, want int64
	}{
		{0, 0, 0, 0},
		{1, 0, 0, 1}, // rounded up once
		{1_000_000, 0, 0, 1_000_000},
		{1000, 1000, 1000, 2100}, // cached input at its price
		{1000, 5000, 0, 100},     // cached above input is input
		{-5, -5, -5, 0},
		{1 << 62, 1 << 62, 1 << 62, (maxTokens*100_000 + maxTokens*2_000_000 + 999_999) / 1_000_000}, // clamped: no overflow
	} {
		if got := cost(price, c.in, c.cached, c.out); got != c.want {
			t.Errorf("cost(%d,%d,%d) = %d, want %d", c.in, c.cached, c.out, got, c.want)
		}
	}
}

func TestLimitsLocal(t *testing.T) {
	clk := clock.NewFake(t0)
	b := newTest(t, nil, nil, clk)
	ctx := context.Background()
	p := who(1, 1, reqctx.Limits{RPM: 2, TPM: 1000, Concurrency: 1, Models: map[string]reqctx.Limits{"free": {RPM: 5}}})
	t1, e := b.Take(ctx, Request{ID: "1", Who: p, Model: "free", InTokens: 10, MaxTokens: 10})
	if e != nil {
		t.Fatal(e)
	}
	if _, e := b.Take(ctx, Request{ID: "2", Who: p, Model: "free", InTokens: 10, MaxTokens: 10}); e == nil || e.Status != http.StatusTooManyRequests {
		t.Fatalf("a second open request with concurrency 1: %v", e)
	}
	t1.Settle(usage(10, 5), "upstream", nil, 0)
	t1.Settle(usage(10, 5), "upstream", nil, 0) // once
	t2, e := b.Take(ctx, Request{ID: "3", Who: p, Model: "free", InTokens: 10, MaxTokens: 10})
	if e != nil {
		t.Fatalf("after settle: %v", e)
	}
	t2.Settle(usage(10, 5), "upstream", nil, 0)
	e2 := func() *protocol.Error { _, e := b.Take(ctx, Request{ID: "4", Who: p, Model: "free"}); return e }()
	if e2 == nil || e2.Status != http.StatusTooManyRequests || e2.RetryAfter < 1 {
		t.Fatalf("third request in a minute with rpm 2: %v", e2)
	}
	clk.Advance(30 * time.Second)
	if t3, e := b.Take(ctx, Request{ID: "5", Who: p, Model: "free"}); e != nil {
		t.Fatalf("after half a minute one more: %v", e)
	} else {
		t3.Settle(protocol.Usage{}, "", nil, 0)
	}
	if _, e := b.Take(ctx, Request{ID: "6", Who: p, Model: "free", InTokens: 900, MaxTokens: 200}); e == nil || e.Status != http.StatusBadRequest {
		t.Fatalf("a request needing more than the tpm limit: %v", e)
	}
}

// Take is all or nothing: a refusal by a later limit gives back what earlier ones took.
func TestTakeIsAllOrNothing(t *testing.T) {
	clk := clock.NewFake(t0)
	b := newTest(t, nil, nil, clk)
	ctx := context.Background()
	p := who(1, 1, reqctx.Limits{RPM: 10, Models: map[string]reqctx.Limits{"free": {RPM: 1}}})
	t1, e := b.Take(ctx, Request{ID: "1", Who: p, Model: "free"})
	if e != nil {
		t.Fatal(e)
	}
	t1.Settle(protocol.Usage{}, "", nil, 0)
	for i := range 20 { // refused by the model's limit; the key's must not be spent by the refusals
		if _, e := b.Take(ctx, Request{ID: "x", Who: p, Model: "free"}); e == nil {
			t.Fatalf("refusal %d admitted", i)
		}
	}
	if t2, e := b.Take(ctx, Request{ID: "2", Who: p, Model: "other"}); e != nil {
		t.Fatalf("the key's limit was spent by refused requests: %v", e)
	} else {
		t2.Settle(protocol.Usage{}, "", nil, 0)
	}
}

// Money for 100 requests, 500 users at once: exactly 100 admitted, the balance ends at 0, nothing reserved,
// pending or held.
func TestMoneyForAHundred(t *testing.T) {
	const worst = 2 * 100 // in 0 tokens... InTokens 1 → 1 µ$, out 100 → 200 µ$; see below
	k := newBank(map[int64]int64{1: 100 * 201})
	b := newTest(t, k, nil, clock.Real{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	p := who(1, 1, reqctx.Limits{})
	var admitted, refused atomic.Int64
	var wg sync.WaitGroup
	for i := range 500 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tk, e := b.Take(context.Background(), Request{ID: "r" + itoa(i), Who: p, Model: "paid", InTokens: 1, MaxTokens: 100})
			if e != nil {
				refused.Add(1)
				return
			}
			admitted.Add(1)
			tk.Settle(usage(1, 100), "upstream", nil, 0) // used its worst case: 201 µ$
		}()
	}
	wg.Wait()
	_ = worst
	b.flush(context.Background())
	cancel()
	<-done
	if admitted.Load() != 100 {
		t.Fatalf("admitted %d, refused %d; money for exactly 100", admitted.Load(), refused.Load())
	}
	if k.balance[1] != 0 {
		t.Fatalf("balance %d", k.balance[1])
	}
	k.check(t, b)
}

func itoa(i int) string {
	return string(rune('a'+i%26)) + string(rune('a'+i/26%26)) + string(rune('a'+i/676))
}

func TestRefusals(t *testing.T) {
	ctx := context.Background()
	p := who(1, 1, reqctx.Limits{})
	req := Request{ID: "1", Who: p, Model: "paid", InTokens: 10, MaxTokens: 10}

	t.Run("no money is 402", func(t *testing.T) {
		b := newTest(t, newBank(map[int64]int64{1: 5}), nil, clock.Real{})
		go func() { b.loopOnce(ctx); b.loopOnce(ctx) }() // the first grant takes the 5 that are free, the second finds nothing
		if _, e := b.Take(ctx, req); e == nil || e.Status != http.StatusPaymentRequired {
			t.Fatalf("%v", e)
		}
	})
	t.Run("money held elsewhere is 503 retry", func(t *testing.T) {
		k := newBank(map[int64]int64{1: 5})
		k.elsewhere = 1000
		b := newTest(t, k, nil, clock.Real{})
		go b.loopOnce(ctx)
		if _, e := b.Take(ctx, req); e == nil || e.Status != http.StatusServiceUnavailable || e.RetryAfter != 1 {
			t.Fatalf("%v", e)
		}
	})
	t.Run("PostgreSQL failing is 503, not 402", func(t *testing.T) {
		k := newBank(map[int64]int64{1: 1_000_000})
		k.fail["grant"] = 1
		b := newTest(t, k, nil, clock.Real{})
		go b.loopOnce(ctx)
		if _, e := b.Take(ctx, req); e == nil || e.Status != http.StatusServiceUnavailable {
			t.Fatalf("%v", e)
		}
	})
	t.Run("no beat for 30 s stops spending", func(t *testing.T) {
		clk := clock.NewFake(t0)
		k := newBank(map[int64]int64{1: 1_000_000})
		b := newTest(t, k, nil, clk)
		b.wallet(1).need = 1
		b.grants(ctx, false)
		clk.Advance(31 * time.Second)
		if _, e := b.Take(ctx, req); e == nil || e.Status != http.StatusServiceUnavailable {
			t.Fatalf("%v", e)
		}
		b.beat(ctx)
		if tk, e := b.Take(ctx, req); e != nil {
			t.Fatalf("after a beat: %v", e)
		} else {
			tk.Settle(protocol.Usage{}, "", nil, 0)
		}
	})
	t.Run("a free model takes no money", func(t *testing.T) {
		b := newTest(t, newBank(map[int64]int64{}), nil, clock.Real{})
		tk, e := b.Take(ctx, Request{ID: "1", Who: p, Model: "free", InTokens: 10})
		if e != nil {
			t.Fatal(e)
		}
		tk.Settle(usage(10, 10), "upstream", nil, 0)
		if b.Pending() != 0 {
			t.Fatal("a free request was charged")
		}
	})
}

// loopOnce answers one request for money, as the loop would.
func (b *Budget) loopOnce(ctx context.Context) {
	<-b.kick
	b.grants(ctx, false)
}

// A flush that fails, before or after it did the work, is repeated; the charge is written once and pending
// returns to zero exactly once (R-a, R-c).
func TestFlushFailsAndIsRepeated(t *testing.T) {
	for _, mode := range []string{"before", "after"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			clk := clock.NewFake(t0)
			k := newBank(map[int64]int64{1: 10_000})
			b := newTest(t, k, nil, clk)
			b.wallet(1).need = 1
			b.grants(ctx, false)
			p := who(1, 1, reqctx.Limits{})
			tk, e := b.Take(ctx, Request{ID: "r1", Who: p, Model: "paid", InTokens: 10, MaxTokens: 10})
			if e != nil {
				t.Fatal(e)
			}
			tk.Settle(usage(10, 10), "upstream", []reqctx.Attempt{{Channel: "a"}, {Channel: "b"}}, 0)
			if mode == "before" {
				k.fail["flush"] = 1
			} else {
				k.lost["flush"] = 1
			}
			b.flush(ctx)
			if b.Pending() != 1 {
				t.Fatalf("a failed flush lost the charge: %d pending", b.Pending())
			}
			b.flush(ctx)
			if b.Pending() != 0 || k.balance[1] != 10_000-30 {
				t.Fatalf("pending %d balance %d", b.Pending(), k.balance[1])
			}
			k.check(t, b)
			w := b.wallet(1)
			if w.lease != k.lease[1] {
				t.Fatalf("memory lease %d, bank %d", w.lease, k.lease[1])
			}
		})
	}
}

// R1: when the process was declared dead and registers anew, every other local block is dropped; requests
// still open only lower reserved when they end and cannot bring given-back money back.
func TestDeclaredDeadDropsEveryBlock(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(t0)
	k := newBank(map[int64]int64{1: 10_000, 2: 10_000})
	b := newTest(t, k, nil, clk)
	p1, p2 := who(1, 1, reqctx.Limits{}), who(2, 2, reqctx.Limits{})
	b.wallet(1).need = 1
	b.wallet(2).need = 1
	b.grants(ctx, false)
	open, e := b.Take(ctx, Request{ID: "open", Who: p1, Model: "paid", InTokens: 10, MaxTokens: 10})
	if e != nil {
		t.Fatal(e)
	}
	k.die()
	b.beat(ctx) // alive = false: nothing is held
	if w := b.wallet(1); w.lease != 0 || w.availableLocked() >= 0 {
		t.Fatalf("after death: lease %d available %d", w.lease, w.availableLocked())
	}
	open.Settle(usage(10, 10), "upstream", nil, 0)
	if w := b.wallet(1); w.availableLocked() > 0 {
		t.Fatalf("an open request brought money back: available %d", w.availableLocked())
	}
	// A grant for account 2 registers the process anew: account 1's lease (re-set by nothing) stays 0.
	b.wallet(2).need = 1
	b.grants(ctx, false)
	if b.wallet(1).lease != 0 {
		t.Fatal("a fresh grant left another block in place")
	}
	if tk, e := b.Take(ctx, Request{ID: "after", Who: p2, Model: "paid", InTokens: 10, MaxTokens: 10}); e != nil {
		t.Fatal(e)
	} else {
		tk.Settle(protocol.Usage{}, "", nil, 0)
	}
	b.flush(ctx)
}

// An idle wallet gives its lease back and is forgotten; a request that arrives later gets a new wallet.
func TestIdleGiveBack(t *testing.T) {
	ctx := context.Background()
	clk := clock.NewFake(t0)
	k := newBank(map[int64]int64{1: 10_000})
	b := newTest(t, k, nil, clk)
	p := who(1, 1, reqctx.Limits{})
	b.wallet(1).need = 1
	b.grants(ctx, false)
	tk, e := b.Take(ctx, Request{ID: "a", Who: p, Model: "paid", InTokens: 10, MaxTokens: 10})
	if e != nil {
		t.Fatal(e)
	}
	tk.Settle(usage(10, 10), "upstream", nil, 0)
	b.flush(ctx)
	clk.Advance(29 * time.Second)
	b.giveBackIdle(ctx)
	if k.give != 0 {
		t.Fatal("given back before 30 s idle")
	}
	clk.Advance(2 * time.Second)
	b.beat(ctx) // the loop beats every 10 s; without it, spending stops after 30 s (tested elsewhere)
	b.giveBackIdle(ctx)
	if k.give != 1 || k.held[1] != 0 || len(b.list()) != 0 {
		t.Fatalf("idle: give %d held %d wallets %d", k.give, k.held[1], len(b.list()))
	}
	go b.loopOnce(ctx)
	if tk, e := b.Take(ctx, Request{ID: "b", Who: p, Model: "paid", InTokens: 10, MaxTokens: 10}); e != nil {
		t.Fatalf("after idle: %v", e)
	} else {
		tk.Settle(protocol.Usage{}, "", nil, 0)
	}
	k.check(t, b)
}

// shared is Redis in memory: a bucket per name and slots per name, with failures on demand.
type shared struct {
	mu      sync.Mutex
	buckets map[string]*bucket
	slots   map[string]map[string]time.Time
	clk     clock.Clock
	fail    int
	takes   int
}

func newShared(clk clock.Clock) *shared {
	return &shared{buckets: map[string]*bucket{}, slots: map[string]map[string]time.Time{}, clk: clk}
}

func (s *shared) Take(_ context.Context, name string, limit int64, per time.Duration, need, want int64) (int64, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail > 0 {
		s.fail--
		return 0, 0, errDown
	}
	s.takes++
	now := s.clk.Now()
	bk := s.buckets[name]
	if bk == nil {
		bk = newBucket(limit, per, now)
		s.buckets[name] = bk
	}
	bk.refill(now)
	if bk.tokens < float64(need) {
		_, wait := bk.take(need, now)
		return 0, wait, nil
	}
	got := minI(want, int64(bk.tokens))
	bk.tokens -= float64(got)
	return got, 0, nil
}

func (s *shared) Acquire(_ context.Context, name, id string, limit int64, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail > 0 {
		s.fail--
		return false, errDown
	}
	now := s.clk.Now()
	m := s.slots[name]
	if m == nil {
		m = map[string]time.Time{}
		s.slots[name] = m
	}
	for k, until := range m {
		if !now.Before(until) {
			delete(m, k)
		}
	}
	if _, ok := m[id]; ok {
		return true, nil
	}
	if int64(len(m)) >= limit {
		return false, nil
	}
	m[id] = now.Add(ttl)
	return true, nil
}

func (s *shared) Release(_ context.Context, name, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail > 0 {
		s.fail--
		return errDown
	}
	delete(s.slots[name], id)
	return nil
}

// Two gateways share one Redis: never more than the limit in total (blocks are taken before tokens are used).
func TestSharedLimitAcrossGateways(t *testing.T) {
	clk := clock.NewFake(t0)
	sh := newShared(clk)
	a, b := newTest(t, nil, sh, clk), newTest(t, nil, sh, clk)
	p := who(1, 1, reqctx.Limits{RPM: 100})
	ctx := context.Background()
	admitted := 0
	for i := range 400 {
		g := a
		if i%2 == 1 {
			g = b
		}
		if tk, e := g.Take(ctx, Request{ID: "r", Who: p, Model: "free"}); e == nil {
			admitted++
			tk.Settle(protocol.Usage{}, "", nil, 0)
		}
	}
	if admitted > 100 || admitted < 80 {
		t.Fatalf("admitted %d with a shared limit of 100 (fewer by at most two blocks)", admitted)
	}
	if sh.takes > 30 {
		t.Fatalf("%d calls to the shared store for %d requests: blocks are not used", sh.takes, admitted)
	}
}

// Redis failing: the decision is taken here, Redis is left alone for a second, a metric counts it.
func TestSharedDownCountsHere(t *testing.T) {
	clk := clock.NewFake(t0)
	sh := newShared(clk)
	b := newTest(t, nil, sh, clk)
	p := who(1, 1, reqctx.Limits{RPM: 3})
	ctx := context.Background()
	sh.fail = 1
	for i := range 3 {
		if tk, e := b.Take(ctx, Request{ID: "r", Who: p, Model: "free"}); e != nil {
			t.Fatalf("request %d while Redis is down: %v", i, e)
		} else {
			tk.Settle(protocol.Usage{}, "", nil, 0)
		}
	}
	if _, e := b.Take(ctx, Request{ID: "r", Who: p, Model: "free"}); e == nil {
		t.Fatal("the local count let a fourth through")
	}
	if b.m.sharedFallback.Value() != 1 || sh.takes != 0 {
		t.Fatalf("fallbacks %d, shared takes %d: Redis was asked again within the second", b.m.sharedFallback.Value(), sh.takes)
	}
	clk.Advance(1100 * time.Millisecond)
	if tk, e := b.Take(ctx, Request{ID: "r", Who: p, Model: "free"}); e != nil || sh.takes != 1 {
		t.Fatalf("after a second Redis is used again: %v, takes %d", e, sh.takes)
	} else {
		tk.Settle(protocol.Usage{}, "", nil, 0)
	}
}

// Shared slots: idempotent by request id, released at settle, a failed release retried by the loop, and a slot
// nobody releases ends at its deadline (R-a, R-b).
func TestSharedSlots(t *testing.T) {
	clk := clock.NewFake(t0)
	sh := newShared(clk)
	b := newTest(t, nil, sh, clk)
	ctx := context.Background()
	p := who(1, 1, reqctx.Limits{Concurrency: 1})
	t1, e := b.Take(ctx, Request{ID: "a", Who: p, Model: "free"})
	if e != nil {
		t.Fatal(e)
	}
	if ok, _ := sh.Acquire(ctx, t1.slots[0].name, "a", 1, time.Minute); !ok {
		t.Fatal("acquiring again with the same id was refused")
	}
	if _, e := b.Take(ctx, Request{ID: "b", Who: p, Model: "free"}); e == nil {
		t.Fatal("a second slot with concurrency 1")
	}
	sh.fail = 1 // the release fails
	t1.Settle(protocol.Usage{}, "", nil, 0)
	if _, e := b.Take(ctx, Request{ID: "c", Who: p, Model: "free"}); e == nil {
		t.Fatal("the slot was free although its release failed")
	}
	b.retryReleases(ctx)
	t2, e := b.Take(ctx, Request{ID: "d", Who: p, Model: "free"})
	if e != nil {
		t.Fatalf("after the retried release: %v", e)
	}
	_ = t2                                                    // never settled: a crashed gateway
	clk.Advance(3*10*time.Minute + time.Minute + time.Second) // three attempts and the settle (BUG-61)
	if t3, e := b.Take(ctx, Request{ID: "e", Who: p, Model: "free"}); e != nil {
		t.Fatalf("a slot nobody released did not end at its deadline: %v", e)
	} else {
		t3.Settle(protocol.Usage{}, "", nil, 0)
	}
}

// Tokens: a request reserves input + max_tokens and gives back what it did not use; one that used more pays a
// debt before others are admitted.
func TestTokensGivenBackAndDebts(t *testing.T) {
	clk := clock.NewFake(t0)
	b := newTest(t, nil, nil, clk)
	ctx := context.Background()
	p := who(1, 1, reqctx.Limits{TPM: 1000})
	tk, e := b.Take(ctx, Request{ID: "a", Who: p, Model: "free", InTokens: 100, MaxTokens: 900})
	if e != nil {
		t.Fatal(e)
	}
	tk.Settle(usage(100, 100), "upstream", nil, 0) // used 200 of 1000
	tk2, e := b.Take(ctx, Request{ID: "b", Who: p, Model: "free", InTokens: 100, MaxTokens: 700})
	if e != nil {
		t.Fatalf("the unused tokens were not given back: %v", e)
	}
	tk2.Settle(usage(100, 2000), "upstream", nil, 0) // used more than reserved: a debt
	if _, e := b.Take(ctx, Request{ID: "c", Who: p, Model: "free", InTokens: 1, MaxTokens: 1}); e == nil {
		t.Fatal("admitted while the key owes tokens")
	}
}

// The request path's cost (D-62: budget for limits and money together is 0.05 ms).
func BenchmarkTakeSettleLimits(b *testing.B) {
	bud := New(Options{})
	p := who(1, 1, reqctx.Limits{RPM: 1 << 40, TPM: 1 << 40})
	ctx := context.Background()
	u := usage(100, 10)
	for b.Loop() {
		tk, e := bud.Take(ctx, Request{ID: "r", Who: p, Model: "free", InTokens: 100, MaxTokens: 10})
		if e != nil {
			b.Fatal(e)
		}
		tk.Settle(u, "upstream", nil, 0)
	}
}

func BenchmarkTakeSettleMoney(b *testing.B) {
	k := newBank(map[int64]int64{1: 1 << 60})
	bud := New(Options{Bank: k, Clock: clock.Real{}, Block: 1 << 50})
	bud.SetPrices(map[string]Price{"paid": price})
	bud.wallet(1).need = 1
	bud.grants(context.Background(), false)
	p := who(1, 1, reqctx.Limits{RPM: 1 << 40, TPM: 1 << 40})
	ctx := context.Background()
	u := usage(100, 10)
	for i := 0; b.Loop(); i++ {
		tk, e := bud.Take(ctx, Request{ID: "r", Who: p, Model: "paid", InTokens: 100, MaxTokens: 10})
		if e != nil {
			b.Fatal(e)
		}
		tk.Settle(u, "upstream", nil, 0)
		if i%1000 == 999 {
			bud.flush(ctx) // as the loop does each second
		}
	}
}
