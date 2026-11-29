package budget

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// BUG-82: a limiter unused for ten minutes was forgotten while a long stream still held it; the stream's settle
// then booked its debt (it wrote more than it reserved) into the forgotten limiter, and the key's next request
// met a fresh, full one: the tokens per minute were exceeded.
func TestBUG82ADebtSettledAfterThePruneStillCounts(t *testing.T) {
	clk := clock.NewFake(t0)
	b := New(Options{Clock: clk})
	who := &reqctx.Principal{KeyID: 1, AccountID: 1, Limits: reqctx.Limits{TPM: 1000}}
	long, perr := b.Take(context.Background(), Request{ID: "long", Who: who, Model: "free", InTokens: 100, Stream: true})
	if perr != nil {
		t.Fatal(perr)
	}
	clk.Advance(11 * time.Minute) // a stream of eleven minutes; the loop prunes meanwhile
	b.pruneLimiters(clk.Now())
	long.Settle(protocol.Usage{PromptTokens: 100, CompletionTokens: 900}, "upstream", nil, 0) // 900 more than reserved
	if _, perr := b.Take(context.Background(), Request{ID: "next", Who: who, Model: "free", InTokens: 200}); perr == nil {
		t.Fatal("the debt of the long stream was lost: 1000 + 200 tokens admitted in one minute with a limit of 1000")
	}
}

// BUG-82 with the shared bucket: the debt left in the forgotten limiter was never taken from Redis.
func TestBUG82ASharedDebtSettledAfterThePruneIsTakenFromTheSharedBucket(t *testing.T) {
	clk := clock.NewFake(t0)
	sh := newShared(clk)
	b := New(Options{Clock: clk, Shared: sh})
	who := &reqctx.Principal{KeyID: 1, AccountID: 1, Limits: reqctx.Limits{TPM: 1000}}
	long, perr := b.Take(context.Background(), Request{ID: "long", Who: who, Model: "free", InTokens: 100, Stream: true})
	if perr != nil {
		t.Fatal(perr)
	}
	clk.Advance(11 * time.Minute)
	b.pruneLimiters(clk.Now())
	long.Settle(protocol.Usage{PromptTokens: 100, CompletionTokens: 400}, "upstream", nil, 0) // 400 more than reserved
	if _, perr := b.Take(context.Background(), Request{ID: "next", Who: who, Model: "free", InTokens: 200}); perr != nil {
		t.Fatal(perr)
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	for name, bk := range sh.buckets {
		bk.refill(clk.Now())
		if bk.tokens > 400+1e-6 { // full again after 11 min, then the debt (400) and the request (200) taken
			t.Errorf("%s: %.0f tokens left, want 400: the debt was not taken from the shared bucket", name, bk.tokens)
		}
	}
}

// BUG-83: max_tokens near the int64 maximum (the parser takes any positive integer) on a model without a price
// overflowed input + max_tokens to a negative need: the "more than the key's tokens per minute" refusal passed,
// and taking a negative amount filled the bucket instead of emptying it.
func TestBUG83AHugeMaxTokensDoesNotOverflowTheNeed(t *testing.T) {
	for _, sh := range []bool{false, true} {
		clk := clock.NewFake(t0)
		o := Options{Clock: clk}
		if sh {
			o.Shared = newShared(clk)
		}
		b := New(o)
		who := &reqctx.Principal{KeyID: 1, AccountID: 1, Limits: reqctx.Limits{TPM: 1000}}
		huge := int64(math.MaxInt64)
		if tk, perr := b.Take(context.Background(), Request{ID: "huge", Who: who, Model: "free", InTokens: 10, MaxTokens: huge}); perr == nil || perr.Status != 400 {
			if tk != nil {
				tk.Settle(protocol.Usage{}, "", nil, 0)
			}
			t.Fatalf("shared %v: max_tokens %d with a limit of 1000 per minute: %v, want 400", sh, huge, perr)
		}
		for i := range 3 { // the bucket is as it was: 1000 tokens, so the third request of 400 is refused
			_, perr := b.Take(context.Background(), Request{ID: string(rune('a' + i)), Who: who, Model: "free", InTokens: 400})
			if (perr == nil) != (i < 2) {
				t.Fatalf("shared %v: request %d of 400 tokens: %v", sh, i+1, perr)
			}
		}
	}
}

// BUG-84: the price bound the store enforces (1e10 per million) keeps the worst cost positive and exact.
func TestBUG84TheWorstCostAtThePriceBoundDoesNotOverflow(t *testing.T) {
	const bound = 10_000_000_000
	got := cost(Price{Input: bound, Cached: bound, Output: bound}, math.MaxInt64, math.MaxInt64, math.MaxInt64)
	if want := 2 * int64(maxTokens) * bound / 1_000_000; got != want { // all input cached, and the output
		t.Fatalf("cost %d, want %d", got, want)
	}
	if got := cost(Price{Input: bound, Output: bound}, maxTokens, 0, maxTokens); got != 2*int64(maxTokens)*bound/1_000_000 {
		t.Fatalf("cost %d", got)
	}
}
