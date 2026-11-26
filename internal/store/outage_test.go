package store

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The database goes away in the middle of a money statement: the statement's own connection is killed while
// it waits for a lock. The statement must fail, nothing may have changed, and running it again applies it once.
// (Killing the connection, not the container, keeps the other test packages running.)
func TestAMoneyStatementCutHalfwayChangesNothing(t *testing.T) {
	s, url, acct := funded(t, 10_000)
	ctx := context.Background()
	other, _ := Open(ctx, url, "gw-other")
	defer other.Close()
	if gr, _ := s.Grant(ctx, acct, 3000, 1); gr.Got != 3000 {
		t.Fatal("grant")
	}
	other.Grant(ctx, acct, 1000, 1)
	exec(t, s, `UPDATE instances SET beat = now() - interval '2 minutes' WHERE instance = 'gw-other'`)
	ops := []struct {
		name string
		run  func() error
	}{
		{"grant", func() error { _, err := s.Grant(ctx, acct, 500, 1); return err }},
		{"flush", func() error {
			_, err := s.FlushCount(ctx, []Entry{{RequestID: "cut-1", AccountID: acct, Amount: -70}}, []Attempt{{RequestID: "cut-1", N: 1, Channel: "c", Cost: 50}})
			return err
		}},
		{"give back part", func() error { _, err := s.GiveBackPart(ctx, acct, 200); return err }},
		{"release dead", func() error { _, err := s.ReleaseDead(ctx, DeadAfter); return err }},
		{"credit", func() error { return s.Credit(ctx, "t", acct, 900, "cut", "cut-credit") }},
	}
	for _, op := range ops {
		before := equations(t, s, acct)
		blocker, err := pgx.Connect(ctx, url)
		if err != nil {
			t.Fatal(err)
		}
		tx, _ := blocker.Begin(ctx)
		if _, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, acct); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- op.run() }()
		// Find the statement waiting for the lock and kill its connection.
		var killed bool
		for deadline := time.Now().Add(5 * time.Second); !killed && time.Now().Before(deadline); {
			blocker.QueryRow(ctx, `SELECT coalesce(bool_or(pg_terminate_backend(pid)), false) FROM pg_stat_activity
WHERE wait_event_type = 'Lock' AND datname = current_database() AND pid <> pg_backend_pid()`).Scan(&killed)
			time.Sleep(5 * time.Millisecond)
		}
		if !killed {
			t.Fatalf("%s: never waited for the lock", op.name)
		}
		if err := <-done; err == nil {
			t.Fatalf("%s: succeeded although its connection was killed", op.name)
		}
		tx.Rollback(ctx)
		blocker.Close(ctx)
		if after := equations(t, s, acct); after != before {
			t.Fatalf("%s: a killed statement changed %+v into %+v", op.name, before, after)
		}
		if err := op.run(); err != nil { // the pool replaces the dead connection
			t.Fatalf("%s: again: %v", op.name, err)
		}
		equations(t, s, acct)
	}
	// Each applied once: 10,000 credit + 900 credit − 70 charge.
	if tot := equations(t, s, acct); tot.Balance != 10_830 {
		t.Fatalf("%+v", tot)
	}
}
