package store

import (
	"context"
	"errors"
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
	if err := s.Credit(ctx, "test", id, amount, "start", ""); err != nil {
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
				gr, err := st.Grant(ctx, acct, 100, 10)
				g := gr.Got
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
	if gr, _ := s.Grant(ctx, acct, 100, 1); gr.Got != 0 {
		t.Fatalf("granted %d from nothing", gr.Got)
	}
}

func TestFlushTwiceIsOnceAndOverspendIsBookedExactly(t *testing.T) {
	s, _, acct := funded(t, 1000)
	ctx := context.Background()
	if gr, _ := s.Grant(ctx, acct, 500, 1); gr.Got != 500 {
		t.Fatalf("granted %d", gr.Got)
	}
	batch := []Entry{{RequestID: "r1", AccountID: acct, Amount: -100}, {RequestID: "r2", AccountID: acct, Amount: -100}, {RequestID: "r3", AccountID: acct, Amount: -100}}
	atts := []Attempt{{RequestID: "r1", N: 1, Channel: "cc", Input: 10, Output: 5, Cost: 90}, {RequestID: "r1", N: 2, Channel: "ds", Input: 10, Output: 5, Cost: 40}}
	if n, err := s.FlushCount(ctx, batch, atts); err != nil || n != 3 {
		t.Fatalf("%d %v", n, err)
	}
	if tot := equations(t, s, acct); tot.Balance != 700 || tot.Held != 200 {
		t.Fatalf("%+v", tot)
	}
	if n, err := s.FlushCount(ctx, batch, atts); err != nil || n != 0 { // a retry after a lost answer
		t.Fatalf("again: %d %v", n, err)
	}
	if tot := equations(t, s, acct); tot.Balance != 700 || tot.Held != 200 {
		t.Fatalf("flushed twice: %+v", tot)
	}
	// The provider produced more than was reserved: the balance pays all of it, the lease and held only what it covered.
	if n, _ := s.FlushCount(ctx, []Entry{{RequestID: "r4", AccountID: acct, Amount: -350}}, nil); n != 1 {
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

// A process killed with a lease: after a minute of silence any process gives it back; another instance's lease
// is untouched. A new process with the same instance name (a rolling restart, replicas sharing a configuration)
// never frees the lease of one that is still alive (review finding 1).
func TestAKilledProcessIsReleasedAndANamesakeIsNot(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	other, _ := Open(ctx, url, "gw-other")
	defer other.Close()
	dead, _ := Open(ctx, url, "gw-1")
	dead.Grant(ctx, acct, 300, 1)
	other.Grant(ctx, acct, 200, 1)
	dead.Close()                      // kill -9: no flush, no give back
	next, _ := Open(ctx, url, "gw-1") // the same name starts again while the old one may still drain
	defer next.Close()
	if back, _ := next.ReleaseDead(ctx, DeadAfter); back != 0 {
		t.Fatalf("a namesake that beat a moment ago lost %d", back)
	}
	exec(t, s, `UPDATE instances SET beat = now() - interval '61 seconds' WHERE instance = 'gw-1'`)
	if back, err := next.ReleaseDead(ctx, DeadAfter); err != nil || back != 300 {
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

// A process declared dead learns it at its next beat: the beat does not bring it back (review finding 2).
func TestABeatDoesNotReviveADeadProcess(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	p, _ := Open(ctx, url, "gw-p")
	defer p.Close()
	if _, alive, _ := p.Beat(ctx); alive {
		t.Fatal("alive before it holds anything")
	}
	p.Grant(ctx, acct, 100, 1)
	if _, alive, _ := p.Beat(ctx); !alive {
		t.Fatal("not alive with a lease")
	}
	exec(t, s, `UPDATE instances SET beat = now() - interval '2 minutes'`)
	s.ReleaseDead(ctx, DeadAfter)
	if _, alive, _ := p.Beat(ctx); alive {
		t.Fatal("a beat revived a process whose lease was given back")
	}
	equations(t, s, acct)
}

// A credit retried after a lost answer counts once; a charge that would add money is refused by the schema.
func TestACreditRetriedCountsOnceAndAChargeNeverAddsMoney(t *testing.T) {
	s, _, acct := funded(t, 1000)
	ctx := context.Background()
	for range 3 {
		if err := s.Credit(ctx, "t", acct, 500, "top up", "order-17"); err != nil {
			t.Fatal(err)
		}
	}
	if tot := equations(t, s, acct); tot.Balance != 1500 {
		t.Fatalf("%+v", tot)
	}
	if _, err := s.FlushCount(ctx, []Entry{{RequestID: "x", AccountID: acct, Amount: 5}}, nil); err == nil {
		t.Fatal("a positive charge was accepted")
	}
	equations(t, s, acct)
}

// Top-ups, flushes, partial give-backs and releases of one account from four processes at once: no deadlock, and
// the equations hold at the end (review finding 5; the first version deadlocked here).
func TestMixedMoneyStatementsNeverDeadlock(t *testing.T) {
	s, url, acct := funded(t, 1_000_000)
	ctx := context.Background()
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for p := range 4 {
		st, _ := Open(ctx, url, fmt.Sprintf("gw-%d", p))
		defer st.Close()
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				var err error
				switch i % 4 {
				case 0:
					_, err = st.Grant(ctx, acct, 1000, 1)
				case 1:
					_, err = st.FlushCount(ctx, []Entry{{RequestID: fmt.Sprintf("p%d-%d", p, i), AccountID: acct, Amount: -10}}, nil)
				case 2:
					_, err = st.GiveBackPart(ctx, acct, 100)
				case 3:
					_, err = st.ReleaseDead(ctx, DeadAfter)
				}
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	equations(t, s, acct)
}

func TestFrozenAndMissingAccountsGetNothing(t *testing.T) {
	s, _, acct := funded(t, 1000)
	ctx := context.Background()
	exec(t, s, `UPDATE accounts SET frozen = true WHERE id = $1`, acct)
	if gr, err := s.Grant(ctx, acct, 100, 1); gr.Got != 0 || err != nil {
		t.Fatalf("frozen: %d %v", gr.Got, err)
	}
	if gr, err := s.Grant(ctx, 999, 100, 1); gr.Got != 0 || err != nil {
		t.Fatalf("missing: %d %v", gr.Got, err)
	}
	if err := s.Credit(ctx, "t", 999, 5, "", ""); err == nil {
		t.Fatal("credit to a missing account")
	}
}

// R4: reusing a credit id for another account or a different amount answered success and changed nothing.
// An id belongs to one (account, amount): repeating it is harmless, reusing it for something else is ErrConflict.
func TestR4ReusedCreditIDForAnotherAccountOrAmountConflicts(t *testing.T) {
	s, _, acct1 := funded(t, 1000)
	ctx := context.Background()
	acct2, err := s.CreateAccount(ctx, "t", "b", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Credit(ctx, "t", acct1, 500, "first", "ord-42"); err != nil {
		t.Fatal(err)
	}
	if err := s.Credit(ctx, "t", acct1, 500, "retry", "ord-42"); err != nil {
		t.Fatalf("same account and amount should be idempotent: %v", err)
	}
	if err := s.Credit(ctx, "t", acct1, 999, "wrong amount", "ord-42"); !errors.Is(err, ErrConflict) {
		t.Fatalf("same id, different amount: got %v, want ErrConflict", err)
	}
	if err := s.Credit(ctx, "t", acct2, 500, "wrong account", "ord-42"); !errors.Is(err, ErrConflict) {
		t.Fatalf("same id, different account: got %v, want ErrConflict", err)
	}
	if tot := equations(t, s, acct1); tot.Balance != 1500 {
		t.Fatalf("acct1: %+v", tot)
	}
	if tot := equations(t, s, acct2); tot.Balance != 0 {
		t.Fatalf("acct2: %+v", tot)
	}
}

// R8: GiveBackPart with a negative amount raised the lease and held without checking money; Grant with
// want < min granted less than min (or negative). Both must be rejected before touching the database.
func TestR8RejectsBadGrantAndGiveBackAmounts(t *testing.T) {
	s, _, acct := funded(t, 1000)
	ctx := context.Background()
	if gr, err := s.Grant(ctx, acct, 300, 1); err != nil || gr.Got != 300 {
		t.Fatalf("seed grant: %d %v", gr.Got, err)
	}
	for _, amt := range []int64{0, -1, -5000} {
		if _, err := s.GiveBackPart(ctx, acct, amt); err == nil {
			t.Fatalf("GiveBackPart(%d) accepted", amt)
		}
	}
	for _, tc := range []struct{ want, min int64 }{{50, 100}, {0, 0}, {-10, -20}, {100, 0}, {100, -1}} {
		if gr, err := s.Grant(ctx, acct, tc.want, tc.min); err == nil {
			t.Fatalf("Grant(want=%d, min=%d) accepted (got %d)", tc.want, tc.min, gr.Got)
		}
	}
	if tot := equations(t, s, acct); tot.Held != 300 {
		t.Fatalf("equations after rejected calls: %+v", tot)
	}
}

// R9: Grant on a frozen account reported money held by other instances as "elsewhere", telling the caller to
// wait instead of refusing. A frozen account has nothing available anywhere.
func TestR9FrozenAccountReportsNoMoneyElsewhere(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	other, _ := Open(ctx, url, "gw-other")
	defer other.Close()
	if gr, err := other.Grant(ctx, acct, 500, 1); err != nil || gr.Got != 500 {
		t.Fatalf("other grant: %d %v", gr.Got, err)
	}
	exec(t, s, `UPDATE accounts SET frozen = true WHERE id = $1`, acct)
	gr, err := s.Grant(ctx, acct, 100, 1)
	g, elsewhere := gr.Got, gr.Elsewhere
	if err != nil || g != 0 || elsewhere != 0 {
		t.Fatalf("frozen grant: got=%d elsewhere=%d err=%v, want 0, 0, nil", g, elsewhere, err)
	}
}

// BenchmarkGrant: one top-up of a lease, one account (in the background, not on the request path).
func BenchmarkGrant(b *testing.B) {
	s, _, acct := funded(b, 1<<60)
	ctx := context.Background()
	for b.Loop() {
		if gr, err := s.Grant(ctx, acct, 1000, 1); err != nil || gr.Got != 1000 {
			b.Fatal(gr.Got, err)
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
		if got, err := s.FlushCount(ctx, es, as); err != nil || got != 1000 {
			b.Fatal(got, err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/1000, "µs/entry")
}

// R-c: every money statement returns the lease it leaves, and it is the database's.
func TestStatementsReturnTheLease(t *testing.T) {
	s, _, acct := funded(t, 1000)
	ctx := context.Background()
	check := func(what string, reported int64) {
		t.Helper()
		leases, alive, err := s.Beat(ctx)
		if err != nil || !alive {
			t.Fatalf("%s: beat %v alive=%v", what, err, alive)
		}
		if leases[acct] != reported {
			t.Fatalf("%s reported lease %d, the database holds %d", what, reported, leases[acct])
		}
		equations(t, s, acct)
	}
	g, err := s.Grant(ctx, acct, 400, 1)
	if err != nil || g.Got != 400 || !g.Fresh {
		t.Fatalf("%+v %v", g, err)
	}
	check("grant", g.Lease)
	if g, _ = s.Grant(ctx, acct, 100, 1); g.Lease != 550 || g.Fresh { // a quarter of the free 600
		t.Fatalf("second grant %+v", g)
	}
	l, err := s.Flush(ctx, []Entry{{RequestID: "a", AccountID: acct, Amount: -150}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("flush", l[acct])
	if l[acct] != 400 {
		t.Fatalf("lease after a charge of 150: %d", l[acct])
	}
	if l, _ = s.Flush(ctx, []Entry{{RequestID: "a", AccountID: acct, Amount: -150}}, nil); l[acct] != 400 {
		t.Fatalf("a repeated flush reports %d", l[acct])
	}
	left, err := s.GiveBackPart(ctx, acct, 50)
	if err != nil {
		t.Fatal(err)
	}
	check("give back part", left)
	if left != 350 {
		t.Fatalf("left %d", left)
	}
	if err := s.GiveBack(ctx, acct); err != nil {
		t.Fatal(err)
	}
	check("give back", 0)
}

// D-64: a block is a quarter of the free money, at least what was asked (budget asks at least $0.1), never more
// than is free (failed first).
func TestABlockIsAQuarterOfTheFreeMoney(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ balance, want, got int64 }{
		{1_000_000_000, 100_000, 250_000_000}, // $1000 free: a quarter
		{200_000, 100_000, 100_000},           // $0.2 free: a quarter is less than asked
		{50_000, 100_000, 50_000},             // $0.05 free: all of it
	} {
		s, _, acct := funded(t, c.balance)
		g, err := s.Grant(ctx, acct, c.want, 1)
		if err != nil || g.Got != c.got {
			t.Errorf("balance %d, asked %d: got %d (%v), want %d", c.balance, c.want, g.Got, err, c.got)
		}
		equations(t, s, acct)
	}
}
