package dispatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/proxy"
	"github.com/Vist233/tracer/internal/reqctx"
)

// Whose a miss is: the gateway's when it moved the conversation to another channel within the cache's life;
// the provider's on the same channel; nobody's on a first turn or after the cache would have expired.
func TestTheCacheBookBillsOnlyMissesTheGatewayCaused(t *testing.T) {
	b := newCacheBook()
	t0 := time.Unix(1_800_000_000, 0)
	steps := []struct {
		channel        string
		prompt, cached int64
		after          time.Duration
		want           int64
	}{
		{"a", 1000, 0, 0, 0},                         // first turn: nothing to lose
		{"a", 1500, 200, time.Second, 0},             // same channel, the provider missed: the client pays
		{"b", 2000, 0, time.Second, 1500},            // moved: the earlier turn's 1,500 would have been cached
		{"a", 2500, 1500, time.Second, 500},          // moved back: a still holds 1,500 of b's 2,000
		{"b", 3000, 2900, time.Second, 0},            // moved, but cached more than the earlier turn: nothing lost
		{"a", 1000, 0, time.Second, 1000},            // a shorter turn: at most its own prompt
		{"b", 4000, 0, cacheMemory + time.Second, 0}, // the cache would have expired anyway
	}
	at := t0
	for i, s := range steps {
		at = at.Add(s.after)
		if got := b.served(7, s.channel, s.prompt, s.cached, at); got != s.want {
			t.Fatalf("step %d: credit %d, want %d", i, got, s.want)
		}
	}
	if b.served(0, "a", 10, 0, at) != 0 || b.served(8, "", 10, 0, at) != 0 || b.served(9, "a", 0, 0, at) != 0 {
		t.Fatal("no key, no channel or no prompt: no credit and nothing remembered")
	}
}

// The book stays bounded: expired turns go first, then any one.
func TestTheCacheBookIsBounded(t *testing.T) {
	b := newCacheBook()
	t0 := time.Unix(1_800_000_000, 0)
	for k := range uint64(bookSize) {
		b.served(k+1, "a", 10, 0, t0)
	}
	b.served(1<<40, "a", 10, 0, t0.Add(time.Second))
	if len(b.m) != bookSize {
		t.Fatalf("%d entries, want %d", len(b.m), bookSize)
	}
	b.served(1<<41, "a", 10, 0, t0.Add(cacheMemory+time.Second/2)) // the first 65,535 have expired, the last not yet
	if len(b.m) != 2 {
		t.Fatalf("%d entries after the expired ones were dropped, want 2", len(b.m))
	}
}

// Through the stage: a conversation's turn moved by a rest to another channel carries a credit to the bill; a
// turn on its own channel does not.
func TestAConversationMovedByARestIsCredited(t *testing.T) {
	clk := clock.NewFake(t0)
	refuse := ""
	s := affinityStage(t, func(_ context.Context, _ http.ResponseWriter, rc *reqctx.RequestContext, u *proxy.Upstream, _ protocol.Pieces) (proxy.Failure, error) {
		if u.Name == refuse {
			return proxy.Failure{Status: http.StatusTooManyRequests, Header: http.Header{"Retry-After": {"30"}}}, errUp
		}
		rc.Upstream = u.Name
		rc.Outcome.Status, rc.Outcome.UsageSource = http.StatusOK, "upstream"
		rc.Outcome.Usage = protocol.Usage{PromptTokens: int64(1000 * (rc.Req.Messages)), CachedTokens: 0}
		return proxy.Failure{}, nil
	}, clk, "a", "b", "c")
	credit := func(n int) int64 {
		rc := request(t, turn("task", n))
		if err := s.Run(context.Background(), httptest.NewRecorder(), rc); err != nil {
			t.Fatal(err)
		}
		rc.Finish()
		return rc.Outcome.CacheCredit
	}
	if c := credit(0); c != 0 { // 2 messages, 2,000 tokens, at home
		t.Fatalf("first turn: %d", c)
	}
	refuse = served(t, s, turn("task", 0), nil).Decision.Home
	if c := credit(1); c != 2000 { // moved: the 2,000 of the earlier turn would have been cached
		t.Fatalf("moved turn: %d, want 2000", c)
	}
	if c := credit(2); c != 0 { // still on the second choice: its own cache now
		t.Fatalf("same channel again: %d", c)
	}
}
