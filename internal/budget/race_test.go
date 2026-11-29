package budget

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/reqctx"
)

// Real-thread races of budget against invariants. The interleaving tests enumerate statement orders of a model;
// these run the real code on real goroutines (request code, the one sync loop, a clock moved by another
// goroutine), so orders inside request code that a statement model cannot see happen too: a wallet looked up
// under wmu and locked a moment later while the loop forgets it (BUG-47), a waiter woken while a grant fails.
// Run under -race; the seeds are fixed, the schedules are not.

// flaky is the in-memory bank with every statement failing at random: before it does anything, or after it
// (done, reply lost). Wanted names, at random, accounts this process holds a lease of (another process is short).
type flaky struct {
	*bank
	parts     atomic.Int64    // wanted give-backs done
	uncovered atomic.Int64    // charged money no lease covered: spent although this process did not hold it
	unacked   map[int64]int64 // per account: charges applied by a flush whose reply was lost, until a flush is answered
	acked     []int64         // accounts whose unacked charges an answered flush covered (cleared at the next statement)
	mu        sync.Mutex
	rnd       *rand.Rand
	rate      float64 // chance of a failure per statement; 0: none
}

func newFlaky(balances map[int64]int64, seed uint64, rate float64) *flaky {
	return &flaky{bank: newBank(balances), rnd: clock.NewRand(seed), rate: rate, unacked: map[int64]int64{}}
}

// roll takes a statement's time (up to 300 µs, so requests run while the loop waits for the database) and says
// whether it fails before or after doing its work.
func (f *flaky) roll() (before, after bool) {
	f.bank.mu.Lock()
	for _, a := range f.acked { // every statement comes from the one loop: the last answer is applied by now
		delete(f.unacked, a)
	}
	f.acked = nil
	f.bank.mu.Unlock()
	f.mu.Lock()
	lat := time.Duration(f.rnd.IntN(300)) * time.Microsecond
	fail := f.rnd.Float64() < f.rate
	b := f.rnd.IntN(2) == 0
	f.mu.Unlock()
	time.Sleep(lat)
	return fail && b, fail && !b
}

func (f *flaky) quiet() {
	f.mu.Lock()
	f.rate = 0
	f.mu.Unlock()
}

func (f *flaky) Grant(ctx context.Context, account, want, min int64) (Granted, error) {
	before, after := f.roll()
	if before {
		return Granted{}, errDown
	}
	g, err := f.bank.Grant(ctx, account, want, min)
	if after {
		return Granted{}, errDown
	}
	return g, err
}

func (f *flaky) Flush(ctx context.Context, es []Entry, as []Attempt) (map[int64]int64, error) {
	before, after := f.roll()
	if before {
		return nil, errDown
	}
	k := f.bank // the bank's flush, counting what no lease covered
	k.mu.Lock()
	k.flushes++
	out := map[int64]int64{}
	for _, e := range es {
		if !k.seen[e.RequestID] {
			k.seen[e.RequestID] = true
			spent := -e.Amount
			covered := minI(spent, k.lease[e.AccountID])
			f.uncovered.Add(spent - covered)
			k.balance[e.AccountID] -= spent
			k.lease[e.AccountID] -= covered
			k.held[e.AccountID] -= covered
		}
		out[e.AccountID] = k.lease[e.AccountID]
	}
	if after { // done, reply lost: budget still counts these charges as pending while the lease already paid them
		for _, e := range es {
			f.unacked[e.AccountID] -= e.Amount
		}
	} else {
		for a := range out { // the loop applies this answer before its next statement: forget them then
			f.acked = append(f.acked, a)
		}
	}
	k.mu.Unlock()
	if after {
		return nil, errDown
	}
	return out, nil
}

func (f *flaky) Beat(ctx context.Context) (map[int64]int64, bool, error) {
	before, after := f.roll()
	if before {
		return nil, false, errDown
	}
	l, alive, err := f.bank.Beat(ctx)
	if after {
		return nil, false, errDown
	}
	return l, alive, err
}

func (f *flaky) Wanted(context.Context) ([]Want, error) {
	if before, after := f.roll(); before || after {
		return nil, errDown
	}
	f.bank.mu.Lock()
	defer f.bank.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Want
	for a, l := range f.bank.lease {
		if l > 0 && f.rnd.IntN(40) == 0 {
			out = append(out, Want{Account: a, Lease: l})
		}
	}
	return out, nil
}

func (f *flaky) GiveBackPart(ctx context.Context, account, amount int64) (int64, error) {
	before, after := f.roll()
	if before {
		return 0, errDown
	}
	l, err := f.bank.GiveBackPart(ctx, account, amount)
	f.parts.Add(1)
	if after {
		return 0, errDown
	}
	return l, err
}

func (f *flaky) GiveBack(ctx context.Context, account int64) error {
	before, after := f.roll()
	f.mu.Lock()
	slow := time.Duration(f.rnd.IntN(3000)) * time.Microsecond // a give-back under load: requests arrive meanwhile
	f.mu.Unlock()
	time.Sleep(slow)
	if before {
		return errDown
	}
	err := f.bank.GiveBack(ctx, account)
	if after {
		return errDown
	}
	return err
}

// advance moves the fake clock by step every pause until stop is closed, then closes done.
func advance(clk *clock.Fake, step time.Duration, pause time.Duration, stop <-chan struct{}) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			clk.Advance(step)
			time.Sleep(pause)
		}
	}()
	return done
}

// TestUsersRaceMoney: a few hundred users on three accounts (one rich, one modest, one nearly empty) take and
// settle in three bursts, plus a trickle, while the real loop grants, flushes, gives idle and wanted leases back
// and beats, against a bank that fails or loses a reply on one statement in ten; once, mid-burst, another process
// declares this one dead (R1, the subtest "death"). At the end every settled request is charged exactly once, each
// balance is its credit minus exactly those charges, nothing is reserved or pending, and after shutdown no lease
// is left.
func TestUsersRaceMoney(t *testing.T) {
	t.Run("flaky", func(t *testing.T) { moneyRace(t, false) })
	t.Run("death", func(t *testing.T) { moneyRace(t, true) })
}

func moneyRace(t *testing.T, death bool) {
	const waves, users, rounds = 3, 100, 15
	start := map[int64]int64{1: 10_000_000, 2: 2_000_000, 3: 200_000}
	k := newFlaky(map[int64]int64{1: start[1], 2: start[2], 3: start[3]}, 42, 0.1)
	clk := clock.NewFake(t0)
	b := New(Options{Bank: k, Clock: clk, Block: 1000, Wait: 5 * time.Second})
	b.SetPrices(map[string]Price{"paid": price})

	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() { defer close(loopDone); b.Run(ctx) }()
	stopClock := make(chan struct{})
	clockDone := advance(clk, 200*time.Millisecond, 50*time.Microsecond, stopClock) // about 4 s of loop time per real ms
	defer func() { close(stopClock); <-clockDone }()

	var mu sync.Mutex
	charged := map[string]int64{} // request id → what its settle costs
	byAccount := map[int64]int64{}
	var admitted, refused atomic.Int64
	user := func(name string, account int64, r *rand.Rand, rounds int, pause time.Duration) {
		p := who(1, account, reqctx.Limits{})
		for i := range rounds {
			id := fmt.Sprintf("%s-%d", name, i)
			in, maxTok := int64(1+r.IntN(1000)), int64(1+r.IntN(100))
			tk, perr := b.Take(context.Background(), Request{ID: id, Who: p, Model: "paid", InTokens: in, MaxTokens: maxTok})
			if perr != nil {
				refused.Add(1)
			} else {
				admitted.Add(1)
				useIn, useOut := r.Int64N(in+1), r.Int64N(maxTok+1)
				c := cost(price, useIn, 0, useOut)
				mu.Lock()
				charged[id] = c
				byAccount[account] += c
				mu.Unlock()
				if r.IntN(10) == 0 { // a settle raced by a second one (a panic finalizer and the normal end)
					var two sync.WaitGroup
					for range 2 {
						two.Add(1)
						go func() { defer two.Done(); tk.Settle(usage(useIn, useOut), "upstream", nil, 0) }()
					}
					two.Wait()
				} else {
					tk.Settle(usage(useIn, useOut), "upstream", nil, 0)
				}
			}
			if pause > 0 {
				time.Sleep(time.Duration(r.Int64N(int64(pause))))
			}
		}
	}
	// A trickle per account during the whole run: its requests land while the loop gives the idle wallet back
	// (BUG-47: the wallet looked up under wmu, then locked after it was forgotten).
	stopTrickle := make(chan struct{})
	var trickle sync.WaitGroup
	for a := int64(1); a <= 3; a++ {
		trickle.Add(1)
		go func() {
			defer trickle.Done()
			r := clock.NewRand(uint64(1000 + a))
			for i := 0; ; i++ {
				select {
				case <-stopTrickle:
					return
				default:
				}
				user(fmt.Sprintf("t%d-%d", a, i), a, r, 1, 0)
				time.Sleep(time.Duration(5+r.IntN(7)) * time.Millisecond) // 20 to 48 s of loop time: about the idle limit
			}
		}()
	}
	// Without a death, a request never reserves money the wallet does not hold: available ≥ 0 at every moment,
	// except by the charges of a flush whose reply was lost: a beat or grant then reports a lease that already
	// paid them while they are still pending here, so available is understated (the safe side) until the next
	// answered flush. That much is allowed; anything below it is a reservation the lease does not cover.
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	var negative atomic.Int64
	go func() {
		defer close(watchDone)
		for {
			select {
			case <-stopWatch:
				return
			default:
			}
			for _, w := range b.list() {
				k.bank.mu.Lock() // the bank's lock first, as the flush takes it: the two numbers are of one moment
				w.mu.Lock()
				if a := w.availableLocked(); a+k.unacked[w.account] < 0 && !w.gone {
					negative.Add(1)
				}
				w.mu.Unlock()
				k.bank.mu.Unlock()
			}
			time.Sleep(20 * time.Microsecond)
		}
	}()
	for w := range waves { // bursts with quiet between them, so wallets go idle and are forgotten
		var wg sync.WaitGroup
		for u := range users {
			wg.Add(1)
			go func() {
				defer wg.Done()
				user(fmt.Sprintf("w%d-u%d", w, u), int64(1+u%3), clock.NewRand(uint64(w*users+u)+1), rounds, 300*time.Microsecond)
			}()
		}
		if w == 1 && death { // mid-burst, another process declares this one dead and gives its leases back (R1)
			time.Sleep(2 * time.Millisecond)
			k.die()
		}
		wg.Wait()
		time.Sleep(time.Duration(7000+w*700) * time.Microsecond) // about 30 s of loop time: the next burst meets the give-back
	}
	close(stopTrickle)
	trickle.Wait()
	close(stopWatch)
	<-watchDone
	if n := negative.Load(); n > 0 && !death {
		t.Errorf("a wallet reserved more than it held, seen %d times", n)
	}

	// Let the store answer again, wait for every charge to be flushed and one beat to report the truth, then stop.
	k.quiet()
	for t1 := time.Now(); b.Pending() > 0; time.Sleep(time.Millisecond) {
		if time.Since(t1) > 10*time.Second {
			t.Fatalf("%d charges never flushed", b.Pending())
		}
	}
	for t1 := clk.Now(); clk.Since(t1) < 2*beatEvery; time.Sleep(time.Millisecond) {
	}
	cancel()
	<-loopDone

	k.bank.mu.Lock()
	defer k.bank.mu.Unlock()
	want := 0
	for id, c := range charged {
		if c > 0 {
			want++
			if !k.seen[id] {
				t.Errorf("request %s (cost %d) was never charged", id, c)
			}
		} else if k.seen[id] {
			t.Errorf("request %s cost nothing and was charged", id)
		}
	}
	if len(k.seen) != want {
		t.Errorf("%d charges written, %d requests cost something", len(k.seen), want)
	}
	for a, credit := range start {
		if got := k.balance[a]; got != credit-byAccount[a] {
			t.Errorf("account %d: balance %d, want %d − %d = %d", a, got, credit, byAccount[a], credit-byAccount[a])
		}
		if k.held[a] != 0 || k.lease[a] != 0 {
			t.Errorf("account %d: held %d, lease %d after shutdown", a, k.held[a], k.lease[a])
		}
	}
	for _, w := range b.list() {
		w.mu.Lock()
		if w.reserved != 0 || w.pending != 0 || w.need != 0 {
			t.Errorf("account %d: reserved %d pending %d need %d after everything ended", w.account, w.reserved, w.pending, w.need)
		}
		w.mu.Unlock()
	}
	if admitted.Load() == 0 || refused.Load() == 0 {
		t.Errorf("admitted %d, refused %d: the race did not reach both answers", admitted.Load(), refused.Load())
	}
	// Without a death every charge is covered by a lease: no request spent money this process did not hold (the
	// BUG-47 and BUG-48 windows). A death allows it until the next grant or beat says so (R1, R-b).
	if u := k.uncovered.Load(); u != 0 && !death {
		t.Errorf("%d micro-dollars charged that no lease covered", u)
	}
	if k.give+int(k.parts.Load()) == 0 {
		t.Errorf("give-backs %d, wanted give-backs %d: the loop's give-backs did not race the users", k.give, k.parts.Load())
	}
	t.Logf("admitted %d, refused %d, charges %d, grants %d, flushes %d, give-backs %d, wanted give-backs %d, uncovered %d, loop time %v",
		admitted.Load(), refused.Load(), want, k.grants, k.flushes, k.give, k.parts.Load(), k.uncovered.Load(), clk.Since(t0).Round(time.Second))
}

// flakyShared is the in-memory Redis failing at random, before or after doing the work (a lost reply).
type flakyShared struct {
	*shared
	mu   sync.Mutex
	rnd  *rand.Rand
	rate float64
}

func (f *flakyShared) roll() (before, after bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.rnd.Float64() >= f.rate {
		return false, false
	}
	b := f.rnd.IntN(2) == 0
	return b, !b
}

func (f *flakyShared) quiet() {
	f.mu.Lock()
	f.rate = 0
	f.mu.Unlock()
}

func (f *flakyShared) Take(ctx context.Context, name string, limit int64, per time.Duration, need, want int64) (int64, time.Duration, error) {
	before, after := f.roll()
	if before {
		return 0, 0, errDown
	}
	got, wait, err := f.shared.Take(ctx, name, limit, per, need, want)
	if after {
		return 0, 0, errDown
	}
	return got, wait, err
}

func (f *flakyShared) Acquire(ctx context.Context, name, id string, limit int64, ttl time.Duration) (bool, error) {
	before, after := f.roll()
	if before {
		return false, errDown
	}
	ok, err := f.shared.Acquire(ctx, name, id, limit, ttl)
	if after {
		return false, errDown
	}
	return ok, err
}

func (f *flakyShared) Release(ctx context.Context, name, id string) error {
	before, after := f.roll()
	if before {
		return errDown
	}
	err := f.shared.Release(ctx, name, id)
	if after {
		return errDown
	}
	return err
}

// TestUsersRaceLimits: two gateways, each with many users, take and settle against three keys, each with one limit
// that binds (rpm, tpm, concurrency), alone, through a shared store, and through a shared store failing one call
// in five (before or after doing it). The clock creeps (a millisecond at a time), so the bounds hold for the
// window plus what the limit refilled:
//
//	counted here: the limit once per gateway (no store to share it through)
//	shared without failures: never above the limit (D-62: "never more")
//	shared with failures: each gateway counts here while it is down (R-d), so at most the limit once more per gateway
//
// At the end every slot is released, here and in the shared store.
func TestUsersRaceLimits(t *testing.T) {
	const (
		gateways, users, rounds = 2, 150, 30
		rpm, tpm, conc          = 300, 20_000, 5
	)
	keys := []*reqctx.Principal{
		who(1, 1, reqctx.Limits{RPM: rpm}),
		who(2, 1, reqctx.Limits{TPM: tpm}),
		who(3, 1, reqctx.Limits{Concurrency: conc}),
	}
	for _, mode := range []string{"here", "shared", "shared-failing"} {
		t.Run(mode, func(t *testing.T) {
			clk := clock.NewFake(t0)
			var sh *flakyShared
			if mode != "here" {
				rate := 0.0
				if mode == "shared-failing" {
					rate = 0.2
				}
				sh = &flakyShared{shared: newShared(clk), rnd: clock.NewRand(7), rate: rate}
			}
			bs := make([]*Budget, gateways)
			for g := range bs {
				o := Options{Clock: clk, SharedDown: time.Millisecond}
				if sh != nil {
					o.Shared = sh
				}
				bs[g] = New(o)
			}
			stopClock := make(chan struct{})
			clockDone := advance(clk, time.Millisecond, 50*time.Microsecond, stopClock)
			began := clk.Now()

			var admitted [3]atomic.Int64 // per key
			var used atomic.Int64        // tokens of the tpm key
			var open, maxOpen [gateways + 1]atomic.Int64
			peak := func(i int) {
				n := open[i].Add(1)
				for m := maxOpen[i].Load(); n > m && !maxOpen[i].CompareAndSwap(m, n); m = maxOpen[i].Load() {
				}
			}
			var wg sync.WaitGroup
			for g := range gateways {
				for u := range users {
					wg.Add(1)
					go func() {
						defer wg.Done()
						r := clock.NewRand(uint64(g*users+u) + 1)
						key := u % 3
						for i := range rounds {
							in, maxTok := int64(1+r.IntN(200)), int64(1+r.IntN(200))
							tk, perr := bs[g].Take(context.Background(), Request{ID: fmt.Sprintf("g%d-u%d-%d", g, u, i), Who: keys[key], Model: "free", InTokens: in, MaxTokens: maxTok})
							if perr != nil {
								if perr.Status != 429 {
									t.Errorf("refused with %d: %s", perr.Status, perr.Message)
								}
								continue
							}
							admitted[key].Add(1)
							useIn, useOut := r.Int64N(in+1), r.Int64N(maxTok+1) // never more than reserved: no debt
							if key == 1 {
								used.Add(useIn + useOut)
							}
							if key == 2 {
								peak(g)        // this gateway
								peak(gateways) // all of them
								time.Sleep(time.Duration(100+r.IntN(400)) * time.Microsecond)
								open[g].Add(-1)
								open[gateways].Add(-1)
							}
							tk.Settle(usage(useIn, useOut), "upstream", nil, 0)
						}
					}()
				}
			}
			wg.Wait()
			close(stopClock)
			<-clockDone
			elapsed := clk.Since(began)

			times := int64(1) // how many times a limit may be counted: once when shared
			switch mode {
			case "here":
				times = gateways // each gateway counts its own
			case "shared-failing":
				times = 1 + gateways
			}
			refill := func(limit int64) int64 {
				return int64(math.Ceil(float64(limit)*elapsed.Seconds()/limitPer.Seconds())) + 1
			}
			if a, max := admitted[0].Load(), times*(rpm+refill(rpm)); a > max {
				t.Errorf("admitted %d requests in %v with rpm %d: more than %d", a, elapsed, rpm, max)
			}
			if u, max := used.Load(), times*(tpm+refill(tpm)); u > max {
				t.Errorf("used %d tokens in %v with tpm %d: more than %d", u, elapsed, tpm, max)
			}
			for g := range gateways { // counted here, each gateway alone never passes the limit
				if m := maxOpen[g].Load(); mode == "here" && m > conc {
					t.Errorf("gateway %d: %d requests open at once with concurrency %d", g, m, conc)
				}
			}
			if m, max := maxOpen[gateways].Load(), times*conc; m > max {
				t.Errorf("%d requests open at once with concurrency %d: more than %d", m, conc, max)
			}
			// Every slot is released: here at once, in the shared store once its releases are retried.
			if sh != nil {
				sh.quiet()
			}
			for _, b := range bs {
				b.retryReleases(context.Background())
				b.lmu.Lock()
				if len(b.slots) != 0 {
					t.Errorf("slots still counted here: %v", b.slots)
				}
				b.lmu.Unlock()
			}
			if sh != nil {
				sh.shared.mu.Lock()
				for name, m := range sh.slots {
					for id, until := range m {
						if clk.Now().Before(until) {
							t.Errorf("shared slot %s/%s still held", name, id)
						}
					}
				}
				sh.shared.mu.Unlock()
			}
			per := int64(gateways * users / 3 * rounds)
			for k := range admitted {
				if a := admitted[k].Load(); a == 0 || a == per {
					t.Errorf("key %d: admitted %d of %d: its limit was not reached", k+1, a, per)
				}
			}
			t.Logf("%s in %v: rpm key %d of %d admitted, tpm key %d tokens used, concurrency key at most %d open (%d, %d per gateway)",
				mode, elapsed, admitted[0].Load(), per, used.Load(), maxOpen[gateways].Load(), maxOpen[0].Load(), maxOpen[1].Load())
		})
	}
}
