package budget

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// The loop itself, driven by a fake clock: a request's need is answered at once (the kick), charges are flushed
// each second, a beat comes every ten seconds, and stopping flushes and gives every lease back.
func TestTheLoop(t *testing.T) {
	clk := clock.NewFake(t0)
	k := newBank(map[int64]int64{1: 1_000_000})
	b := New(Options{Bank: k, Clock: clk, Block: 1000, Wait: 10 * time.Second})
	b.SetPrices(map[string]Price{"paid": {Input: 1_000_000, MaxOutput: 1}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	p := who(1, 1, reqctx.Limits{})
	tk, e := b.Take(context.Background(), Request{ID: "a", Who: p, Model: "paid", InTokens: 100}) // waits for the kick
	if e != nil {
		t.Fatal(e)
	}
	tk.Settle(protocol.Usage{PromptTokens: 100}, "upstream", nil, 0)
	until := func(what string, ok func() bool) {
		t.Helper()
		for t1 := time.Now(); !ok(); time.Sleep(time.Millisecond) {
			if time.Since(t1) > 2*time.Second {
				t.Fatal(what)
			}
			clk.Advance(100 * time.Millisecond)
		}
	}
	until("not flushed within a second", func() bool { return b.Pending() == 0 })
	k.mu.Lock()
	k.lease[1] = 7 // the database says otherwise: the next beat is the truth (R-c)
	k.held[1] = 7
	k.mu.Unlock()
	until("no beat within ten seconds", func() bool { w := b.wallet(1); w.mu.Lock(); defer w.mu.Unlock(); return w.lease == 7 })
	cancel()
	<-done
	if k.give == 0 || k.held[1] != 0 {
		t.Fatalf("stopping did not give the lease back: give %d held %d", k.give, k.held[1])
	}
	if k.balance[1] != 1_000_000-100 {
		t.Fatalf("balance %d", k.balance[1])
	}
}

// The stage: the input is estimated from the body, the output cap is put on the request, and the settle runs
// when the request finishes, once.
func TestTheStage(t *testing.T) {
	k := newBank(map[int64]int64{1: 1_000_000})
	b := newTest(t, k, nil, clock.NewFake(t0)) // "paid": MaxOutput 100
	b.wallet(1).need = 1
	b.grants(context.Background(), false)
	body := []byte(`{"model":"paid","messages":[{"role":"user","content":"hello"}]}`)
	c, perr := protocol.ParseChat(body)
	if perr != nil {
		t.Fatal(perr)
	}
	rc := reqctx.New("req-1", t0)
	rc.SetBody(body, func() {})
	rc.Req, rc.Who = c, who(1, 1, reqctx.Limits{})
	s := &Stage{B: b}
	if s.Name() != "budget" {
		t.Fatal(s.Name())
	}
	if err := s.Run(context.Background(), httptest.NewRecorder(), rc); err != nil {
		t.Fatal(err)
	}
	if rc.Req.CapTokens != 100 {
		t.Fatalf("cap %d", rc.Req.CapTokens)
	}
	if w := b.wallet(1); w.reserved == 0 {
		t.Fatal("nothing reserved")
	}
	rc.Outcome.Usage, rc.Outcome.UsageSource = protocol.Usage{PromptTokens: 20, CompletionTokens: 5}, "upstream"
	rc.Finish()
	if w := b.wallet(1); w.reserved != 0 || b.Pending() != 1 {
		t.Fatalf("after finish: reserved %d, queued %d", w.reserved, b.Pending())
	}
	anon := reqctx.New("req-2", t0) // a gateway without keys: nothing to take
	anon.Req = c
	if err := s.Run(context.Background(), httptest.NewRecorder(), anon); err != nil {
		t.Fatal(err)
	}
}

// Limiters unused for ten minutes are forgotten; a request then gets a new one.
func TestPruneLimiters(t *testing.T) {
	clk := clock.NewFake(t0)
	b := newTest(t, nil, nil, clk)
	p := who(1, 1, reqctx.Limits{RPM: 1})
	if tk, e := b.Take(context.Background(), Request{ID: "a", Who: p, Model: "free"}); e != nil {
		t.Fatal(e)
	} else {
		tk.Settle(protocol.Usage{}, "", nil, 0)
	}
	clk.Advance(11 * time.Minute)
	b.pruneLimiters(clk.Now())
	if len(b.limiters) != 0 {
		t.Fatalf("%d limiters kept", len(b.limiters))
	}
	if _, e := b.Take(context.Background(), Request{ID: "b", Who: p, Model: "free"}); e != nil {
		t.Fatalf("after pruning: %v", e)
	}
}
