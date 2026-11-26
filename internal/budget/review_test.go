package budget

import (
	"context"
	"testing"
	"time"

	"llmgateway/internal/clock"
	"llmgateway/internal/protocol"
	"llmgateway/internal/reqctx"
)

// Found by the review of the first budget code (BUG-47..BUG-52); each test failed first.

// hooked is a bank that runs a function in the middle of a give-back: a request arriving while the loop waits
// for PostgreSQL.
type hooked struct {
	*bank
	during func()
	wanted []Want
}

func (h *hooked) GiveBack(ctx context.Context, account int64) error {
	if h.during != nil {
		h.during()
	}
	return h.bank.GiveBack(ctx, account)
}

func (h *hooked) GiveBackPart(ctx context.Context, account, amount int64) (int64, error) {
	if h.during != nil {
		h.during()
	}
	return h.bank.GiveBackPart(ctx, account, amount)
}

func (h *hooked) Wanted(context.Context) ([]Want, error) { return h.wanted, nil }

func cancelled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func funded(t *testing.T, k Bank, clk clock.Clock, block int64) *Budget {
	t.Helper()
	b := New(Options{Bank: k, Clock: clk, Block: block, Wait: time.Second})
	b.SetPrices(map[string]Price{"paid": {Input: 1_000_000, MaxOutput: 1}}) // worst case = input tokens in µ$
	b.wallet(1).need = 1
	b.grants(context.Background(), false)
	return b
}

// BUG-47: a request arriving while the loop gives an idle lease back reserved against the lease being returned.
func TestBUG47NoSpendingDuringTheIdleGiveBack(t *testing.T) {
	clk := clock.NewFake(t0)
	h := &hooked{bank: newBank(map[int64]int64{1: 10_000})}
	b := funded(t, h, clk, 1000)
	p := who(1, 1, reqctx.Limits{})
	var admitted *Ticket
	h.during = func() {
		admitted, _ = b.Take(cancelled(), Request{ID: "late", Who: p, Model: "paid", InTokens: 100})
	}
	clk.Advance(31 * time.Second)
	b.beat(context.Background())
	b.giveBackIdle(context.Background())
	if admitted != nil {
		t.Fatal("a request was admitted against the lease being given back")
	}
	h.check(t, b)
}

// BUG-48: the same during a partial give-back to another process.
func TestBUG48NoSpendingDuringAPartialGiveBack(t *testing.T) {
	clk := clock.NewFake(t0)
	h := &hooked{bank: newBank(map[int64]int64{1: 10_000})}
	b := funded(t, h, clk, 1000)
	h.wanted = []Want{{Account: 1, Lease: 1000}}
	p := who(1, 1, reqctx.Limits{})
	var admitted *Ticket
	h.during = func() {
		admitted, _ = b.Take(cancelled(), Request{ID: "late", Who: p, Model: "paid", InTokens: 100})
	}
	b.giveBackWanted(context.Background())
	w := b.wallet(1)
	if admitted != nil || w.availableLocked() < 0 {
		t.Fatalf("admitted %v, available %d: money given away was spent", admitted != nil, w.availableLocked())
	}
}

// BUG-49: a grant asked for the whole worst case although part of it was already in the wallet, and a refusal
// then said 402 with enough money (held here plus free in the database).
func TestBUG49AGrantAsksOnlyForWhatIsMissing(t *testing.T) {
	h := &hooked{bank: newBank(map[int64]int64{1: 700})}
	b := funded(t, h, clock.Real{}, 300) // lease 300, free 400
	p := who(1, 1, reqctx.Limits{})
	t1, e := b.Take(context.Background(), Request{ID: "a", Who: p, Model: "paid", InTokens: 100})
	if e != nil {
		t.Fatal(e)
	}
	go b.loopOnce(context.Background())
	t2, e := b.Take(context.Background(), Request{ID: "b", Who: p, Model: "paid", InTokens: 500}) // 200 here + 400 free
	if e != nil {
		t.Fatalf("refused with 200 in the wallet and 400 free: %v", e)
	}
	t1.Settle(protocol.Usage{}, "", nil)
	t2.Settle(protocol.Usage{}, "", nil)
}

// BUG-50: a lost reply to a slot acquire left the slot in Redis until its deadline (30 minutes for a stream).
func TestBUG50ALostAcquireIsReleased(t *testing.T) {
	clk := clock.NewFake(t0)
	sh := &lostAcquire{shared: newShared(clk)}
	b := newTest(t, nil, sh, clk)
	p := who(1, 1, reqctx.Limits{Concurrency: 1})
	tk, e := b.Take(context.Background(), Request{ID: "a", Who: p, Model: "free"}) // counted here, Redis has a ghost
	if e != nil {
		t.Fatal(e)
	}
	tk.Settle(protocol.Usage{}, "", nil)
	b.retryReleases(context.Background())
	for name, m := range sh.slots {
		if len(m) != 0 {
			t.Fatalf("%s still holds %v in Redis", name, m)
		}
	}
}

type lostAcquire struct{ *shared }

func (l *lostAcquire) Acquire(ctx context.Context, name, id string, limit int64, ttl time.Duration) (bool, error) {
	l.shared.Acquire(ctx, name, id, limit, ttl)
	return false, errDown
}

// BUG-51: refunds of shared tokens piled up here without bound, to be spent later on top of the shared bucket.
func TestBUG51RefundsKeepAtMostABlock(t *testing.T) {
	l := &limiter{limit: 1000, local: newBucket(1000, limitPer, t0)}
	l.give(5000, true, t0)
	if l.have > l.block(1) {
		t.Fatalf("kept %d tokens here, a block is %d", l.have, l.block(1))
	}
	l.give(-50, true, t0) // a debt still counts
	if l.have != l.block(1)-50 {
		t.Fatalf("debt not booked: %d", l.have)
	}
}

// BUG-52: a request that gave up waiting left its worst case in the wallet's need, inflating the next grant.
func TestBUG52AWaiterThatGivesUpTakesItsNeedBack(t *testing.T) {
	h := &hooked{bank: newBank(map[int64]int64{1: 10})}
	b := funded(t, h, clock.NewFake(t0), 10)
	p := who(1, 1, reqctx.Limits{})
	if _, e := b.Take(cancelled(), Request{ID: "a", Who: p, Model: "paid", InTokens: 500}); e == nil {
		t.Fatal("admitted")
	}
	if w := b.wallet(1); w.need != 0 {
		t.Fatalf("need %d left by a request that is gone", w.need)
	}
}

// BUG-54: the ticket names the output cap its worst case assumed, only when the client's max_tokens is missing
// or larger; the stage puts it on the request so the translation sends it.
func TestBUG54TheTicketNamesTheCap(t *testing.T) {
	b := newTest(t, nil, nil, clock.NewFake(t0)) // price "paid": MaxOutput 100
	for _, c := range []struct{ max, want int64 }{{0, 100}, {5000, 100}, {50, 0}, {100, 0}} {
		tk, e := b.Take(context.Background(), Request{ID: "a", Who: who(1, 1, reqctx.Limits{}), Model: "paid", MaxTokens: c.max})
		if e != nil {
			t.Fatal(e)
		}
		if tk.Cap != c.want {
			t.Errorf("max_tokens %d: cap %d, want %d", c.max, tk.Cap, c.want)
		}
		tk.Settle(protocol.Usage{}, "", nil)
	}
}
