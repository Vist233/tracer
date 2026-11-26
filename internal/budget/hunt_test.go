package budget

import (
	"context"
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
	long.Settle(protocol.Usage{PromptTokens: 100, CompletionTokens: 900}, "upstream", nil) // 900 more than reserved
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
	long.Settle(protocol.Usage{PromptTokens: 100, CompletionTokens: 400}, "upstream", nil) // 400 more than reserved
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
