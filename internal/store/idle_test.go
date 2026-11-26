package store

import (
	"context"
	"testing"
)

// BUG-37: money sat in an idle lease of one process while another refused requests for lack of money. With a
// small balance and several machines, available ÷ 4 and an idle timeout of 30 s only make it rarer.
func TestBUG37MoneyInAnIdleLeaseReachesTheProcessThatNeedsIt(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	idle, _ := Open(ctx, url, "gw-idle")
	defer idle.Close()
	busy, _ := Open(ctx, url, "gw-busy")
	defer busy.Close()
	if gr, _ := idle.Grant(ctx, acct, 900, 1); gr.Got != 900 { // it took a block, then its traffic stopped
		t.Fatal("grant")
	}
	if gr, _ := busy.Grant(ctx, acct, 200, 200); gr.Got != 0 || gr.Elsewhere != 900 {
		t.Fatalf("100 available, 200 wanted: got %d, elsewhere %d", gr.Got, gr.Elsewhere)
	}
	idleDuty(t, idle) // what the idle process does every second anyway
	if gr, _ := busy.Grant(ctx, acct, 200, 200); gr.Got != 200 {
		t.Fatalf("after one second the busy process still gets %d", gr.Got)
	}
	equations(t, s, acct)
}

// idleDuty is the idle process's once-a-second work.
func idleDuty(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	st.Beat(ctx)
	st.FlushCount(ctx, nil, nil)
	ws, err := st.Wanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if _, err := st.GiveBackPart(ctx, w.Account, w.Lease); err != nil { // nothing in flight: all of it is unused
			t.Fatal(err)
		}
	}
}

// Without anybody wanting money, a holder gives nothing back; a refusal with no money anywhere says so.
func TestBUG37NothingWantedNothingGivenBack(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	a, _ := Open(ctx, url, "gw-a")
	defer a.Close()
	a.Grant(ctx, acct, 1000, 1)
	if ws, _ := a.Wanted(ctx); len(ws) != 0 {
		t.Fatalf("wanted %v", ws)
	}
	if gr, _ := s.Grant(ctx, acct, 10, 10); gr.Got != 0 || gr.Elsewhere != 1000 {
		t.Fatal(gr.Got, gr.Elsewhere)
	}
	a.GiveBackPart(ctx, acct, 1000)
	exec(t, s, `UPDATE accounts SET balance = 0 WHERE id = $1`, acct)
	exec(t, s, `DELETE FROM entries`) // keep balance = entries for the check below
	if gr, _ := s.Grant(ctx, acct, 10, 10); gr.Got != 0 || gr.Elsewhere != 0 {
		t.Fatalf("no money anywhere: %d %d", gr.Got, gr.Elsewhere)
	}
	equations(t, s, acct)
}

// BUG-53: a refused grant marked the account as wanted although nobody else held any of it, so the only holder
// gave its own spare back every second and asked again (failed first).
func TestBUG53NobodyElseHoldsItNothingIsWanted(t *testing.T) {
	s, _, acct := funded(t, 1000)
	ctx := context.Background()
	if g, err := s.Grant(ctx, acct, 1000, 1); err != nil || g.Got != 1000 {
		t.Fatalf("%+v %v", g, err)
	}
	if g, _ := s.Grant(ctx, acct, 100, 1); g.Got != 0 || g.Elsewhere != 0 {
		t.Fatalf("nothing free: %+v", g)
	}
	if ws, _ := s.Wanted(ctx); len(ws) != 0 {
		t.Fatalf("the only holder is asked to give back: %v", ws)
	}
}
