package budget

import (
	"context"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/reqctx"
)

// BUG-69 (found by the money stress test: 27,000 refusals in 20 s, the budget stage at 430 µs): a client
// hammering an account without money made the loop ask PostgreSQL for a grant for (almost) every refused request.
// Once a grant found nothing free and nobody else holding any, the answer stays "no money" for a second.
func TestBUG69AnEmptyAccountAsksPostgreSQLAtMostOnceASecond(t *testing.T) {
	k := newBank(map[int64]int64{1: 0})
	b := newTest(t, k, nil, clock.Real{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	req := Request{Who: who(1, 1, reqctx.Limits{}), Model: "paid", InTokens: 10, MaxTokens: 10}
	start := time.Now()
	for i := range 200 {
		req.ID = strconv.Itoa(i)
		if _, e := b.Take(ctx, req); e == nil || e.Status != http.StatusPaymentRequired {
			t.Fatalf("request %d: %v, want 402", i, e)
		}
	}
	k.mu.Lock()
	grants := k.grants
	k.mu.Unlock()
	if limit := 2 + int(time.Since(start)/time.Second); grants > limit {
		t.Fatalf("200 refused requests in %v asked PostgreSQL %d times (at most %d)", time.Since(start).Round(time.Millisecond), grants, limit)
	}
}

// The same with the money held elsewhere (dust another gateway cannot use either): 503 retry, still at most one
// grant a second.
func TestBUG69MoneyHeldElsewhereAsksAtMostOnceASecond(t *testing.T) {
	k := newBank(map[int64]int64{1: 0})
	k.elsewhere = 1
	b := newTest(t, k, nil, clock.Real{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	req := Request{Who: who(1, 1, reqctx.Limits{}), Model: "paid", InTokens: 10, MaxTokens: 10}
	start := time.Now()
	for i := range 200 {
		req.ID = strconv.Itoa(i)
		if _, e := b.Take(ctx, req); e == nil || e.Status != http.StatusServiceUnavailable {
			t.Fatalf("request %d: %v, want 503", i, e)
		}
	}
	k.mu.Lock()
	grants := k.grants
	k.mu.Unlock()
	if limit := 2 + int(time.Since(start)/time.Second); grants > limit {
		t.Fatalf("200 requests in %v asked PostgreSQL %d times (at most %d)", time.Since(start).Round(time.Millisecond), grants, limit)
	}
}
