package store

import (
	"context"
	"testing"
)

// BUG-36: a machine that never starts again kept its lease frozen forever: only a later boot of the same
// instance name released it.
func TestBUG36ADeadMachinesLeaseComesBack(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	gone, _ := Open(ctx, url, "gw-gone")
	if gr, _ := gone.Grant(ctx, acct, 300, 1); gr.Got != 300 {
		t.Fatal("grant")
	}
	gone.Close() // the machine is gone for good: no flush, no give back, never starts again
	other, _ := Open(ctx, url, "gw-other")
	defer other.Close()
	if back, _ := other.ReleaseDead(ctx, DeadAfter); back != 0 {
		t.Fatalf("released a machine that beat %d ago", back)
	}
	exec(t, s, `UPDATE instances SET beat = now() - interval '61 seconds' WHERE instance = 'gw-gone'`) // a minute of silence
	if back, err := other.ReleaseDead(ctx, DeadAfter); err != nil || back != 300 {
		t.Fatalf("back %d, %v", back, err)
	}
	if tot := equations(t, s, acct); tot.Held != 0 {
		t.Fatalf("the dead machine still holds %d", tot.Held)
	}
}

// A process that is alive keeps its lease; one never releases itself; a process cut off from the database long
// enough to be declared dead, which then flushes, keeps the equations (its charges hit the balance only).
func TestBUG36LiveProcessesKeepTheirLeases(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	live, _ := Open(ctx, url, "gw-live")
	defer live.Close()
	cut, _ := Open(ctx, url, "gw-cut")
	defer cut.Close()
	live.Grant(ctx, acct, 250, 1) // a quarter of 1000 (D-64)
	cut.Grant(ctx, acct, 300, 1)
	exec(t, s, `UPDATE instances SET beat = now() - interval '2 minutes'`) // both silent for two minutes...
	live.Beat(ctx)                                                         // ...but the live one beats again
	if back, _ := live.ReleaseDead(ctx, DeadAfter); back != 300 {
		t.Fatalf("back %d", back)
	}
	if back, _ := cut.ReleaseDead(ctx, DeadAfter); back != 0 { // it never releases itself, nor the live one
		t.Fatalf("back %d", back)
	}
	if tot := equations(t, s, acct); tot.Held != 250 {
		t.Fatalf("%+v", tot)
	}
	// The cut-off process comes back and flushes a charge it made from its lost lease.
	if n, err := cut.FlushCount(ctx, []Entry{{RequestID: "late", AccountID: acct, Amount: -50}}, nil); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if tot := equations(t, s, acct); tot.Balance != 950 || tot.Held != 250 {
		t.Fatalf("after a late flush: %+v", tot)
	}
}

// R1: a grant re-created the instances row of a process declared dead, so its next beat said "alive" and it
// went on spending local blocks whose money had been given back. A grant now says when it registered the
// process afresh; the caller then drops every local block it had.
func TestR1AGrantAfterDeathSaysFresh(t *testing.T) {
	s, url, acct := funded(t, 1000)
	ctx := context.Background()
	cut, _ := Open(ctx, url, "gw-cut")
	defer cut.Close()
	other, _ := Open(ctx, url, "gw-other")
	defer other.Close()
	if gr, err := cut.Grant(ctx, acct, 300, 1); err != nil || gr.Got != 300 || !gr.Fresh {
		t.Fatalf("first grant: %d fresh=%v %v", gr.Got, gr.Fresh, err)
	}
	if gr, err := cut.Grant(ctx, acct, 175, 1); err != nil || gr.Got != 175 || gr.Fresh { // a quarter of 700
		t.Fatalf("second grant of a live process: %d fresh=%v %v", gr.Got, gr.Fresh, err)
	}
	exec(t, s, `UPDATE instances SET beat = now() - interval '61 seconds' WHERE instance = 'gw-cut'`)
	if back, err := other.ReleaseDead(ctx, DeadAfter); err != nil || back != 475 {
		t.Fatalf("back %d, %v", back, err)
	}
	// The cut-off process reconnects and asks for more before its next beat.
	gr, err := cut.Grant(ctx, acct, 250, 1) // a quarter of 1000
	g, fresh := gr.Got, gr.Fresh
	if err != nil || g != 250 {
		t.Fatalf("grant after death: %d %v", g, err)
	}
	if !fresh {
		t.Fatal("a grant revived a dead process without saying so: its 475 of local blocks are not backed any more")
	}
	if tot := equations(t, s, acct); tot.Held != 250 {
		t.Fatalf("%+v", tot)
	}
}

// R2: the accounts to lock and the processes to delete were chosen by two statements at two times. A process
// that fell silent in between was released without its accounts locked, out of the lock order (deadlock
// possible). Now only the processes chosen with the locks are released; a later one waits for the next pass.
func TestR2OnlyTheProcessesChosenWithTheLocksAreReleased(t *testing.T) {
	s, url, acctA := funded(t, 1000)
	ctx := context.Background()
	acctB, _ := s.CreateAccount(ctx, "test", "b", false)
	if err := s.Credit(ctx, "test", acctB, 1000, "start", ""); err != nil {
		t.Fatal(err)
	}
	early, _ := Open(ctx, url, "gw-early")
	defer early.Close()
	late, _ := Open(ctx, url, "gw-late")
	defer late.Close()
	early.Grant(ctx, acctA, 300, 1)
	late.Grant(ctx, acctB, 250, 1) // a quarter of 1000
	exec(t, s, `UPDATE instances SET beat = now() - interval '61 seconds' WHERE instance = 'gw-early'`)
	d, err := s.chooseDead(ctx, DeadAfter)
	if err != nil || len(d.instances) != 1 || len(d.accounts) != 1 || d.accounts[0] != acctA {
		t.Fatalf("chosen %+v, %v", d, err)
	}
	exec(t, s, `UPDATE instances SET beat = now() - interval '61 seconds' WHERE instance = 'gw-late'`) // falls silent now
	if back, err := s.release(ctx, d, DeadAfter); err != nil || back != 300 {
		t.Fatalf("released %d (only gw-early's 300 was chosen, under account %d's lock), %v", back, acctA, err)
	}
	if tot := equations(t, s, acctB); tot.Held != 250 {
		t.Fatalf("account B released without its lock: %+v", tot)
	}
	if back, _ := s.ReleaseDead(ctx, DeadAfter); back != 250 { // the next pass takes it, with its lock
		t.Fatalf("next pass %d", back)
	}
}
