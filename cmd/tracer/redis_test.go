package main

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/budget"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/store"
)

// Two gateways share one Redis: never more than the limit admitted in total.
func TestTwoBudgetsShareRedis(t *testing.T) {
	url := os.Getenv("TRACER_REDIS_URL")
	if url == "" {
		t.Skip("TRACER_REDIS_URL not set")
	}
	l, _, err := store.OpenRedis(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	name := strconv.FormatInt(time.Now().UnixNano(), 36)
	ctx := context.Background()
	a := budget.New(budget.Options{Shared: l})
	b := budget.New(budget.Options{Shared: l})
	p := &reqctx.Principal{KeyID: int64(len(name)) + time.Now().UnixNano()%1_000_000, AccountID: 1, Limits: reqctx.Limits{RPM: 50}}
	admitted := 0
	for i := range 300 {
		g := a
		if i%2 == 1 {
			g = b
		}
		if tk, e := g.Take(ctx, budget.Request{ID: "r" + strconv.Itoa(i), Who: p, Model: "m"}); e == nil {
			admitted++
			tk.Settle(protocol.Usage{}, "", nil, 0)
		}
	}
	if admitted > 50 || admitted < 40 {
		t.Fatalf("admitted %d with a shared rpm of 50", admitted)
	}
}
