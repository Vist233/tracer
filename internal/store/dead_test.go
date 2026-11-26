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
	if g, _, _ := gone.Grant(ctx, acct, 300, 1); g != 300 {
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
	live.Grant(ctx, acct, 200, 1)
	cut.Grant(ctx, acct, 300, 1)
	exec(t, s, `UPDATE instances SET beat = now() - interval '2 minutes'`) // both silent for two minutes...
	live.Beat(ctx)                                                         // ...but the live one beats again
	if back, _ := live.ReleaseDead(ctx, DeadAfter); back != 300 {
		t.Fatalf("back %d", back)
	}
	if back, _ := cut.ReleaseDead(ctx, DeadAfter); back != 0 { // it never releases itself, nor the live one
		t.Fatalf("back %d", back)
	}
	if tot := equations(t, s, acct); tot.Held != 200 {
		t.Fatalf("%+v", tot)
	}
	// The cut-off process comes back and flushes a charge it made from its lost lease.
	if n, err := cut.Flush(ctx, []Entry{{RequestID: "late", AccountID: acct, Amount: -50}}, nil); err != nil || n != 1 {
		t.Fatalf("%d %v", n, err)
	}
	if tot := equations(t, s, acct); tot.Balance != 950 || tot.Held != 200 {
		t.Fatalf("after a late flush: %+v", tot)
	}
}
