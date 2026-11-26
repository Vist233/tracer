package store

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// equations: balance = sum of entries, held = sum of leases.
func equations(t testing.TB, s *Store, account int64) Totals {
	t.Helper()
	tot, err := s.TotalsOf(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	if tot.Balance != tot.Entries || tot.Held != tot.Leases {
		t.Fatalf("equations broken: %+v", tot)
	}
	return tot
}

func funded(t testing.TB, amount int64) (*Store, string, int64) {
	t.Helper()
	s, url := open(t)
	ctx := context.Background()
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	id, err := s.CreateAccount(ctx, "test", "a", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Credit(ctx, "test", id, amount, "start"); err != nil {
		t.Fatal(err)
	}
	return s, url, id
}

// Five instances ask for blocks at once, many times: never more than the balance is held, not for an instant.
func TestGrantsNeverExceedTheBalance(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	var got atomic.Int64
	var wg sync.WaitGroup
	for i := range 5 {
		st, err := Open(ctx, url, fmt.Sprintf("gw-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				g, err := st.Grant(ctx, acct, 100, 10)
				if err != nil {
					t.Error(err)
				}
				got.Add(g)
			}()
		}
	}
	wg.Wait()
	tot := equations(t, s, acct)
	if got.Load() != 1000 || tot.Held != 1000 {
		t.Fatalf("granted %d, %+v", got.Load(), tot)
	}
	if g, _ := s.Grant(ctx, acct, 100, 1); g != 0 {
		t.Fatalf("granted %d from nothing", g)
	}
}

func TestFlushTwiceIsOnceAndOverspendIsBookedExactly(t *testing.T) {
	s, _, acct := funded(t, 1000)
	ctx := context.Background()
	if g, _ := s.Grant(ctx, acct, 500, 1); g != 500 {
		t.Fatalf("granted %d", g)
	}
	batch := []Entry{{RequestID: "r1", AccountID: acct, Amount: -100}, {RequestID: "r2", AccountID: acct, Amount: -100}, {RequestID: "r3", AccountID: acct, Amount: -100}}
	atts := []Attempt{{RequestID: "r1", N: 1, Channel: "cc", Input: 10, Output: 5, Cost: 90}, {RequestID: "r1", N: 2, Channel: "ds", Input: 10, Output: 5, Cost: 40}}
	if n, err := s.Flush(ctx, batch, atts); err != nil || n != 3 {
		t.Fatalf("%d %v", n, err)
	}
	if tot := equations(t, s, acct); tot.Balance != 700 || tot.Held != 200 {
		t.Fatalf("%+v", tot)
	}
	if n, err := s.Flush(ctx, batch, atts); err != nil || n != 0 { // a retry after a lost answer
		t.Fatalf("again: %d %v", n, err)
	}
	if tot := equations(t, s, acct); tot.Balance != 700 || tot.Held != 200 {
		t.Fatalf("flushed twice: %+v", tot)
	}
	// The provider produced more than was reserved: the balance pays all of it, the lease and held only what it covered.
	if n, _ := s.Flush(ctx, []Entry{{RequestID: "r4", AccountID: acct, Amount: -350}}, nil); n != 1 {
		t.Fatal("r4")
	}
	if tot := equations(t, s, acct); tot.Balance != 350 || tot.Held != 0 {
		t.Fatalf("overspend: %+v", tot)
	}
	var cost int64
	s.pool.QueryRow(ctx, `SELECT sum(cost) FROM attempts`).Scan(&cost)
	if cost != 130 {
		t.Fatalf("our ledger: %d", cost)
	}
}

// A process killed with a lease: its next start gives the lease back; another instance's lease is untouched.
func TestAnEarlierBootIsReleased(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	other, _ := Open(ctx, url, "gw-other")
	defer other.Close()
	dead, _ := Open(ctx, url, "gw-1")
	dead.Grant(ctx, acct, 300, 1)
	other.Grant(ctx, acct, 200, 1)
	dead.Close() // kill -9: no flush, no give back
	next, _ := Open(ctx, url, "gw-1")
	defer next.Close()
	back, err := next.ReleaseEarlierBoots(ctx)
	if err != nil || back != 300 {
		t.Fatalf("back %d, %v", back, err)
	}
	if tot := equations(t, s, acct); tot.Held != 200 || tot.Balance != 1000 {
		t.Fatalf("%+v", tot)
	}
	if err := other.GiveBack(ctx, acct); err != nil {
		t.Fatal(err)
	}
	if tot := equations(t, s, acct); tot.Held != 0 {
		t.Fatalf("after give back: %+v", tot)
	}
}

func TestFrozenAndMissingAccountsGetNothing(t *testing.T) {
	s, _, acct := funded(t, 1000)
	ctx := context.Background()
	exec(t, s, `UPDATE accounts SET frozen = true WHERE id = $1`, acct)
	if g, err := s.Grant(ctx, acct, 100, 1); g != 0 || err != nil {
		t.Fatalf("frozen: %d %v", g, err)
	}
	if g, err := s.Grant(ctx, 999, 100, 1); g != 0 || err != nil {
		t.Fatalf("missing: %d %v", g, err)
	}
	if err := s.Credit(ctx, "t", 999, 5, ""); err == nil {
		t.Fatal("credit to a missing account")
	}
}

// BenchmarkGrant: one top-up of a lease, one account (in the background, not on the request path).
func BenchmarkGrant(b *testing.B) {
	s, _, acct := funded(b, 1<<60)
	ctx := context.Background()
	for b.Loop() {
		if g, err := s.Grant(ctx, acct, 1000, 1); err != nil || g != 1000 {
			b.Fatal(g, err)
		}
	}
}

// BenchmarkFlush1000: one second's charges of a busy gateway in one statement, with an attempt each.
func BenchmarkFlush1000(b *testing.B) {
	s, _, acct := funded(b, 1<<60)
	ctx := context.Background()
	s.Grant(ctx, acct, 1<<50, 1)
	n := 0
	for b.Loop() {
		es, as := make([]Entry, 1000), make([]Attempt, 1000)
		for i := range es {
			n++
			id := fmt.Sprintf("r%d", n)
			es[i] = Entry{RequestID: id, AccountID: acct, Amount: -3}
			as[i] = Attempt{RequestID: id, N: 1, Channel: "cc", Input: 100, Output: 10, Cost: 2}
		}
		if got, err := s.Flush(ctx, es, as); err != nil || got != 1000 {
			b.Fatal(got, err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/1000, "µs/entry")
}
