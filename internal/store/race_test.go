package store

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"testing"
)

// TestRaceTwoProcessesOneAccountWithTheDatabase: two processes (two identities on the real PostgreSQL), eight
// goroutines each, run every money statement on one account at once: grants, flushes (a charge is sometimes sent
// again, as after a lost reply, by the same process or the other), partial and whole give-backs, beats and the
// release of the dead. Afterwards the three equations hold: balance = sum of entries, held = sum of leases, and
// no request is charged twice; the balance is the credit minus exactly the distinct charges, and what each
// process's beat reports is its lease in the table.
func TestRaceTwoProcessesOneAccountWithTheDatabase(t *testing.T) {
	const credit, workers, ops = 1_000_000, 8, 60
	s, url, acct := funded(t, credit)
	ctx := context.Background()
	procs := make([]*Store, 2)
	for i := range procs {
		st, err := Open(ctx, url, fmt.Sprintf("gw-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		procs[i] = st
	}

	var mu sync.Mutex
	charges := map[string]int64{} // request id → its amount (negative), the first and only one that counts
	sent := []string{}
	var wg sync.WaitGroup
	errs := make(chan error, 2*workers)
	for p, st := range procs {
		for w := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r := rand.New(rand.NewPCG(uint64(p*workers+w)+1, 99))
				for i := range ops {
					var err error
					switch op := r.IntN(10); {
					case op < 3:
						_, err = st.Grant(ctx, acct, 100+r.Int64N(5000), 1)
					case op < 6:
						id, amount := fmt.Sprintf("p%d-w%d-%d", p, w, i), -(1 + r.Int64N(300))
						mu.Lock()
						if len(sent) > 0 && r.IntN(3) == 0 { // a retry of an earlier charge, with its own amount
							id = sent[r.IntN(len(sent))]
							amount = charges[id]
						} else {
							charges[id] = amount
							sent = append(sent, id)
						}
						mu.Unlock()
						_, err = st.Flush(ctx, []Entry{{RequestID: id, AccountID: acct, Amount: amount}},
							[]Attempt{{RequestID: id, N: 1, Channel: "c", Input: 1, Output: 1, Cost: -amount}})
					case op < 8:
						_, err = st.GiveBackPart(ctx, acct, 1+r.Int64N(3000))
					case op == 8:
						if r.IntN(2) == 0 {
							err = st.GiveBack(ctx, acct)
						} else {
							_, _, err = st.Beat(ctx)
						}
					default:
						_, err = st.ReleaseDead(ctx, DeadAfter) // both beat recently: nothing is released
					}
					if err != nil {
						errs <- err
						return
					}
				}
			}()
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	tot := equations(t, s, acct)
	var want int64
	for _, a := range charges {
		want += a
	}
	if tot.Balance != credit+want {
		t.Fatalf("balance %d, want %d + (%d) = %d", tot.Balance, credit, want, credit+want)
	}
	var entries, distinct, attempts int
	if err := s.pool.QueryRow(ctx, `SELECT count(*), count(DISTINCT request_id) FROM entries WHERE kind = 'charge'`).Scan(&entries, &distinct); err != nil {
		t.Fatal(err)
	}
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM attempts`).Scan(&attempts); err != nil {
		t.Fatal(err)
	}
	if entries != len(charges) || distinct != entries || attempts != entries {
		t.Fatalf("%d charges (%d distinct), %d attempts, for %d requests", entries, distinct, attempts, len(charges))
	}
	for _, st := range procs {
		leases, _, err := st.Beat(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var inTable int64
		if err := s.pool.QueryRow(ctx, `SELECT coalesce(sum(amount), 0)::bigint FROM leases WHERE instance = $1 AND boot = $2`, st.ID.Instance, st.ID.Boot).Scan(&inTable); err != nil {
			t.Fatal(err)
		}
		if leases[acct] != inTable {
			t.Fatalf("%s: beat says %d, the table %d", st.ID.Instance, leases[acct], inTable)
		}
	}
	t.Logf("%d charges, balance %d, held %d", entries, tot.Balance, tot.Held)
}
