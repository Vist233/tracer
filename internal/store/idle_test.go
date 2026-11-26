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
	if g, _, _, _ := idle.Grant(ctx, acct, 900, 1); g != 900 { // it took a block, then its traffic stopped
		t.Fatal("grant")
	}
	if g, elsewhere, _, _ := busy.Grant(ctx, acct, 200, 200); g != 0 || elsewhere != 900 {
		t.Fatalf("100 available, 200 wanted: got %d, elsewhere %d", g, elsewhere)
	}
	idleDuty(t, idle) // what the idle process does every second anyway
	if g, _, _, _ := busy.Grant(ctx, acct, 200, 200); g != 200 {
		t.Fatalf("after one second the busy process still gets %d", g)
	}
	equations(t, s, acct)
}

// idleDuty is the idle process's once-a-second work.
func idleDuty(t *testing.T, st *Store) {
	t.Helper()
	ctx := context.Background()
	st.Beat(ctx)
	st.Flush(ctx, nil, nil)
	ws, err := st.Wanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		if err := st.GiveBackPart(ctx, w.Account, w.Lease); err != nil { // nothing in flight: all of it is unused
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
	if g, elsewhere, _, _ := s.Grant(ctx, acct, 10, 10); g != 0 || elsewhere != 1000 {
		t.Fatal(g, elsewhere)
	}
	a.GiveBackPart(ctx, acct, 1000)
	exec(t, s, `UPDATE accounts SET balance = 0 WHERE id = $1`, acct)
	exec(t, s, `DELETE FROM entries`) // keep balance = entries for the check below
	if g, elsewhere, _, _ := s.Grant(ctx, acct, 10, 10); g != 0 || elsewhere != 0 {
		t.Fatalf("no money anywhere: %d %d", g, elsewhere)
	}
	equations(t, s, acct)
}
