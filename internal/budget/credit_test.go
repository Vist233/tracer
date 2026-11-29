package budget

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// A cache miss the gateway caused is billed as cached (D-70): the charge uses cached + credit, never more than
// the prompt, and the ledger keeps both counts while the attempt keeps what the provider reported.
func TestACacheCreditIsBilledAsCached(t *testing.T) {
	for _, c := range []struct {
		name           string
		in, cached     int64
		credit         int64
		want           int64 // micro-dollars at $1 / $0.1 / $2 per M, 0 output
		billedInDetail bool
	}{
		{"no credit", 100_000, 10_000, 0, 90_000 + 1_000, false},
		{"credit", 100_000, 10_000, 50_000, 40_000 + 6_000, true},
		{"credit beyond the prompt", 100_000, 10_000, 500_000, 10_000, true},
		{"negative credit is none", 100_000, 10_000, -5, 91_000, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			k := newBank(map[int64]int64{1: 10_000_000})
			b := newTest(t, k, nil, clock.NewFake(t0))
			b.wallet(1).need = 1
			b.grants(ctx, false)
			tk, e := b.Take(ctx, Request{ID: "r", Who: who(1, 1, reqctx.Limits{}), Model: "paid", InTokens: c.in, MaxTokens: 1})
			if e != nil {
				t.Fatal(e)
			}
			tk.Settle(protocol.Usage{PromptTokens: c.in, CachedTokens: c.cached}, "upstream", []reqctx.Attempt{{Channel: "a"}}, c.credit)
			b.qmu.Lock()
			entry, attempt := b.entries[0], b.attempts[0]
			b.qmu.Unlock()
			if -entry.Amount != c.want {
				t.Fatalf("charged %d, want %d", -entry.Amount, c.want)
			}
			var d map[string]any
			_ = json.Unmarshal(entry.Detail, &d)
			if _, ok := d["billed_cached"]; ok != c.billedInDetail || d["cached"] != float64(c.cached) {
				t.Fatalf("detail %s", entry.Detail)
			}
			if attempt.Cached != c.cached {
				t.Fatalf("the attempt keeps the provider's count: %d", attempt.Cached)
			}
		})
	}
}
