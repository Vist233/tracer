package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Vist233/tracer/internal/budget"
)

// The money types are budget's (D-58: store implements budget's Bank port).
type (
	Entry   = budget.Entry
	Attempt = budget.Attempt
	Want    = budget.Want
	Granted = budget.Granted
)

var _ budget.Bank = (*Store)(nil)

// leasesOf reads a JSON object of account id → lease into a map.
func leasesOf(js []byte) (map[int64]int64, error) {
	var m map[string]int64
	if err := json.Unmarshal(js, &m); err != nil {
		return nil, err
	}
	out := make(map[int64]int64, len(m))
	for k, v := range m {
		id, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, nil
}

// Money in PostgreSQL, by blocks (escrow). Three equations hold after every statement and after any crash:
//
//	balance = sum of entries             held = sum of leases             balance - held may be < 0 only by overspend
//
// Every statement is one round trip and can be repeated without harm.

// locked runs f in a transaction that first locks the named accounts in id order. Every statement that changes
// money or leases goes through it, so two of them always take locks in the same order and never deadlock.
func (s *Store) locked(ctx context.Context, accounts []int64, f func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id = ANY($1) ORDER BY id FOR UPDATE`, accounts); err != nil {
			return err
		}
		return f(tx)
	})
}

// DeadAfter is how long a process may stay silent before any other process gives its leases back. Beat runs every
// BeatEvery; a process whose last beat succeeded longer than DeadAfter/2 ago must stop charging from its leases
// (budget does), so a process that is only cut off never spends money that was already given back.
const (
	BeatEvery = 10 * time.Second
	DeadAfter = time.Minute
)

// Beat says this process is alive and returns every lease it holds, the truth its memory takes (R-c). alive is
// false when the process holds nothing in the database: it never took a lease, or it was declared dead and its
// leases were given back. Then its local blocks are not backed by money any more and are dropped (budget does);
// a beat never brings a dead process back.
func (s *Store) Beat(ctx context.Context) (map[int64]int64, bool, error) {
	var alive bool
	var js []byte
	err := s.locked(ctx, nil, func(tx pgx.Tx) error { // no account to lock; the static rule keeps one way in
		return tx.QueryRow(ctx, `
WITH b AS (UPDATE instances SET beat = now() WHERE instance = $1 AND boot = $2 RETURNING 1)
SELECT EXISTS (SELECT 1 FROM b),
       coalesce((SELECT jsonb_object_agg(account_id, amount) FROM leases WHERE instance = $1 AND boot = $2), '{}')`,
			s.ID.Instance, s.ID.Boot).Scan(&alive, &js)
	})
	if err != nil {
		return nil, false, fmt.Errorf("store: beat: %w", err)
	}
	leases, err := leasesOf(js)
	if err != nil {
		return nil, false, fmt.Errorf("store: beat: %w", err)
	}
	return leases, alive, nil
}

// ReleaseDead gives back the leases of every other process silent for longer than after, and forgets those
// processes. Charges they had not flushed are lost; we pay them (P4-5). It returns how much money came back.
func (s *Store) ReleaseDead(ctx context.Context, after time.Duration) (int64, error) {
	d, err := s.chooseDead(ctx, after)
	if err != nil {
		return 0, err
	}
	return s.release(ctx, d, after)
}

// dead is the processes chosen once for release and the accounts of their leases: the accounts to lock and the
// processes to delete come from this one choice, so no process is released without its accounts locked (R2).
type dead struct {
	instances []string
	boots     []int64
	accounts  []int64
}

func (s *Store) chooseDead(ctx context.Context, after time.Duration) (dead, error) {
	var d dead
	err := s.pool.QueryRow(ctx, `
WITH i AS (SELECT instance, boot FROM instances
            WHERE beat < now() - make_interval(secs => $3) AND NOT (instance = $1 AND boot = $2))
SELECT coalesce(array_agg(instance), '{}'), coalesce(array_agg(boot), '{}'),
       coalesce((SELECT array_agg(DISTINCT l.account_id) FROM leases l JOIN i ON i.instance = l.instance AND i.boot = l.boot), '{}')
FROM i`, s.ID.Instance, s.ID.Boot, after.Seconds()).Scan(&d.instances, &d.boots, &d.accounts)
	if err != nil {
		return dead{}, fmt.Errorf("store: release dead: %w", err)
	}
	return d, nil
}

// release deletes the chosen processes that are still silent (one that beat since is alive and kept) and gives
// their leases back, under the locks of the accounts chosen with them.
func (s *Store) release(ctx context.Context, d dead, after time.Duration) (int64, error) {
	if len(d.instances) == 0 {
		return 0, nil
	}
	var back int64
	err := s.locked(ctx, d.accounts, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
WITH dead AS (
  DELETE FROM instances USING unnest($1::text[], $2::bigint[]) AS c(instance, boot)
   WHERE instances.instance = c.instance AND instances.boot = c.boot AND beat < now() - make_interval(secs => $3)
  RETURNING instances.instance, instances.boot),
l AS (DELETE FROM leases USING dead WHERE leases.instance = dead.instance AND leases.boot = dead.boot
      RETURNING leases.account_id, leases.amount),
s AS (SELECT account_id, sum(amount)::bigint AS amount FROM l GROUP BY account_id),
u AS (UPDATE accounts SET held = held - s.amount FROM s WHERE accounts.id = s.account_id RETURNING s.amount)
SELECT coalesce(sum(amount), 0)::bigint FROM u`, d.instances, d.boots, after.Seconds()).Scan(&back)
	})
	if err != nil {
		return 0, fmt.Errorf("store: release dead: %w", err)
	}
	return back, nil
}

// Grant moves a block of an account's available money (balance − held) into this process's lease, but only if
// at least min is available. A block is a quarter of the available money, at least want, never more than is
// available (D-64): one process never takes everything, so another can serve the account at once, and with little
// money left the blocks shrink to what is there. It returns what was granted, and, when nothing was, how much other processes hold
// of the account: money that may come free within a second (BUG-37), so "wait" is the right answer, not "no
// money". A grant that fails marks the account as wanted; holders give back their unused part (Wanted). It also
// beats: a lease never exists without a recent beat of its holder. fresh says the grant registered this process
// anew (its first grant, or it had been declared dead and its leases given back, R1): every local block taken
// before is then not backed by money and must be dropped (budget does), keeping only this grant.
func (s *Store) Grant(ctx context.Context, account, want, min int64) (Granted, error) {
	var g Granted
	if min <= 0 || want < min {
		return g, fmt.Errorf("store: grant: want (%d) must be >= min (%d) > 0", want, min)
	}
	err := s.locked(ctx, []int64{account}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
WITH s AS (
  SELECT id, LEAST(balance - held, GREATEST($2::bigint, (balance - held) / 4)) AS g FROM accounts
   WHERE id = $1 AND NOT frozen AND balance - held >= $3::bigint),
a AS (UPDATE accounts SET held = held + s.g FROM s WHERE accounts.id = s.id RETURNING s.g),
i AS (INSERT INTO leases (account_id, instance, boot, amount) SELECT $1, $4, $5, g FROM a
      ON CONFLICT (account_id, instance, boot) DO UPDATE SET amount = leases.amount + EXCLUDED.amount, updated_at = now()
      RETURNING 1),
b AS (INSERT INTO instances (instance, boot) VALUES ($4, $5) ON CONFLICT (instance, boot) DO UPDATE SET beat = now()
      RETURNING xmax = 0 AS fresh),
w AS (UPDATE accounts SET wanted_at = now() WHERE id = $1 AND NOT frozen AND NOT EXISTS (SELECT 1 FROM s)
      AND EXISTS (SELECT 1 FROM leases WHERE account_id = $1 AND amount > 0 AND NOT (instance = $4 AND boot = $5)) RETURNING 1)
SELECT coalesce((SELECT g FROM a), 0)::bigint,
       CASE WHEN EXISTS (SELECT 1 FROM s) OR NOT EXISTS (SELECT 1 FROM accounts WHERE id = $1 AND NOT frozen) THEN 0
            ELSE (SELECT coalesce(sum(amount), 0) FROM leases WHERE account_id = $1 AND NOT (instance = $4 AND boot = $5)) END::bigint,
       (SELECT fresh FROM b),
       coalesce((SELECT amount FROM leases WHERE account_id = $1 AND instance = $4 AND boot = $5), 0)::bigint + coalesce((SELECT g FROM a), 0)::bigint,
       (SELECT count(*) FROM i) + (SELECT count(*) FROM w)`,
			account, want, min, s.ID.Instance, s.ID.Boot).Scan(&g.Got, &g.Elsewhere, &g.Fresh, &g.Lease, new(int64))
	})
	if err != nil {
		return Granted{}, fmt.Errorf("store: grant: %w", err)
	}
	return g, nil
}

// Wanted lists the accounts this process holds a lease of that some process could not get money from since this
// lease last changed. The holder gives back what it does not need now (GiveBackPart); it can take a block again
// later, smaller, since a block is a share of what is available.
func (s *Store) Wanted(ctx context.Context) ([]Want, error) {
	rows, err := s.pool.Query(ctx, `SELECT l.account_id, l.amount FROM leases l JOIN accounts a ON a.id = l.account_id
WHERE l.instance = $1 AND l.boot = $2 AND l.amount > 0 AND a.wanted_at > l.updated_at`, s.ID.Instance, s.ID.Boot)
	if err != nil {
		return nil, fmt.Errorf("store: wanted: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (w Want, err error) {
		err = r.Scan(&w.Account, &w.Lease)
		return w, err
	})
}

// GiveBackPart returns up to amount of this process's lease of an account to the account.
// It returns the lease left (R-c).
func (s *Store) GiveBackPart(ctx context.Context, account, amount int64) (int64, error) {
	if amount <= 0 {
		return 0, fmt.Errorf("store: give back part: amount must be positive, got %d", amount)
	}
	var left int64
	err := s.locked(ctx, []int64{account}, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
WITH o AS (SELECT amount FROM leases WHERE account_id = $1 AND instance = $2 AND boot = $3),
d AS (SELECT LEAST($4::bigint, o.amount) AS back FROM o),
l AS (UPDATE leases SET amount = leases.amount - d.back, updated_at = now() FROM d
       WHERE account_id = $1 AND instance = $2 AND boot = $3 RETURNING 1),
u AS (UPDATE accounts SET held = held - d.back FROM d WHERE accounts.id = $1 RETURNING 1)
SELECT coalesce((SELECT o.amount - d.back FROM o, d), 0)::bigint + 0 * ((SELECT count(*) FROM l) + (SELECT count(*) FROM u))`,
			account, s.ID.Instance, s.ID.Boot, amount).Scan(&left)
	})
	if err != nil {
		return 0, fmt.Errorf("store: give back part: %w", err)
	}
	return left, nil
}

// Flush writes charges and attempts in one statement: each charge lowers the balance by its amount, and the lease
// and held by the part the lease covered (all of it, unless the provider produced more than was reserved), once. A charge already written (a retry after a timeout) is skipped by its request id and counts
// nothing, so flushing the same batch twice is the same as once. It returns this process's lease of every
// account of the batch after it (R-c); a test reads how many charges were new with FlushCount.
func (s *Store) Flush(ctx context.Context, es []Entry, as []Attempt) (map[int64]int64, error) {
	_, leases, err := s.flush(ctx, es, as)
	return leases, err
}

// FlushCount is Flush that also says how many charges were new (tests).
func (s *Store) FlushCount(ctx context.Context, es []Entry, as []Attempt) (int, error) {
	n, _, err := s.flush(ctx, es, as)
	return n, err
}

func (s *Store) flush(ctx context.Context, es []Entry, as []Attempt) (int, map[int64]int64, error) {
	if len(es) == 0 && len(as) == 0 {
		return 0, map[int64]int64{}, nil
	}
	ids, accts, amounts, details := make([]string, len(es)), make([]int64, len(es)), make([]int64, len(es)), make([]string, len(es))
	for i, e := range es {
		ids[i], accts[i], amounts[i] = e.RequestID, e.AccountID, e.Amount
		details[i] = "{}"
		if len(e.Detail) > 0 {
			details[i] = string(e.Detail)
		}
	}
	aIDs, aN, aCh := make([]string, len(as)), make([]int32, len(as)), make([]string, len(as))
	aIn, aCa, aOut, aCost := make([]int64, len(as)), make([]int64, len(as)), make([]int64, len(as)), make([]int64, len(as))
	for i, a := range as {
		aIDs[i], aN[i], aCh[i], aIn[i], aCa[i], aOut[i], aCost[i] = a.RequestID, int32(a.N), a.Channel, a.Input, a.Cached, a.Output, a.Cost
	}
	seen := map[int64]bool{}
	var locks []int64
	for _, a := range accts {
		if !seen[a] {
			seen[a] = true
			locks = append(locks, a)
		}
	}
	var n int
	var js []byte
	err := s.locked(ctx, locks, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
WITH e AS (
  INSERT INTO entries (request_id, account_id, kind, amount, detail)
  SELECT r, a, 'charge', m, d::jsonb FROM unnest($1::text[], $2::bigint[], $3::bigint[], $4::text[]) AS t(r, a, m, d)
  ON CONFLICT (request_id, kind) DO NOTHING
  RETURNING account_id, -amount AS spent),
s AS (SELECT account_id, sum(spent)::bigint AS spent FROM e GROUP BY account_id),
o AS (SELECT account_id, amount FROM leases WHERE instance = $5 AND boot = $6
       AND account_id IN (SELECT account_id FROM s)),
d AS (SELECT s.account_id, s.spent, LEAST(s.spent, coalesce(o.amount, 0)) AS covered
        FROM s LEFT JOIN o ON o.account_id = s.account_id),
l AS (UPDATE leases SET amount = leases.amount - d.covered, updated_at = now() FROM d
       WHERE leases.account_id = d.account_id AND instance = $5 AND boot = $6 RETURNING 1),
u AS (UPDATE accounts SET balance = balance - d.spent, held = held - d.covered FROM d
       WHERE accounts.id = d.account_id RETURNING 1),
x AS (INSERT INTO attempts (request_id, n, channel, input, cached, output, cost)
      SELECT * FROM unnest($7::text[], $8::int[], $9::text[], $10::bigint[], $11::bigint[], $12::bigint[], $13::bigint[])
      ON CONFLICT (request_id, n) DO NOTHING RETURNING 1),
r AS (SELECT a.id, coalesce(o2.amount, 0) - coalesce(d.covered, 0) AS lease
        FROM unnest($14::bigint[]) AS a(id)
        LEFT JOIN leases o2 ON o2.account_id = a.id AND o2.instance = $5 AND o2.boot = $6
        LEFT JOIN d ON d.account_id = a.id)
SELECT (SELECT count(*) FROM e)::int + 0 * ((SELECT count(*) FROM l) + (SELECT count(*) FROM u) + (SELECT count(*) FROM x)),
       coalesce((SELECT jsonb_object_agg(id, lease) FROM r), '{}')`,
			ids, accts, amounts, details, s.ID.Instance, s.ID.Boot, aIDs, aN, aCh, aIn, aCa, aOut, aCost, locks).Scan(&n, &js)
	})
	if err != nil {
		return 0, nil, fmt.Errorf("store: flush: %w", err)
	}
	leases, err := leasesOf(js)
	if err != nil {
		return 0, nil, fmt.Errorf("store: flush: %w", err)
	}
	return n, leases, nil
}

// GiveBack returns what is left of this process's lease of an account to the account (after its last flush).
func (s *Store) GiveBack(ctx context.Context, account int64) error {
	err := s.locked(ctx, []int64{account}, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
WITH l AS (DELETE FROM leases WHERE account_id = $1 AND instance = $2 AND boot = $3 RETURNING amount)
UPDATE accounts SET held = held - l.amount FROM l WHERE accounts.id = $1`, account, s.ID.Instance, s.ID.Boot)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: give back: %w", err)
	}
	return nil
}

// Credit adds money to an account, with its entry and audit row, in one transaction. id makes a retry harmless:
// a credit with the same id, account and amount changes nothing; reusing an id for another account or amount
// returns ErrConflict (R4). "" gives each call a new id.
func (s *Store) Credit(ctx context.Context, actor string, account, amount int64, note, id string) error {
	if amount <= 0 {
		return fmt.Errorf("store: a credit must be positive")
	}
	return s.adjust(ctx, actor, "credit", account, amount, note, id)
}

// Debit takes money away from an account (D-59), with its entry and audit row, in one transaction; id works as
// in Credit, in a namespace of its own. A debit takes at most the free money, balance − held: held is the sum of
// the leases, money already handed to processes for requests they admitted, and balance − held may go below zero
// only by overspend, never by an owner's write. So after a debit balance ≥ held still holds; a larger debit is
// ErrRefused and changes nothing. Money in idle leases comes back within a minute (or sooner when an account is
// wanted); debit again then.
func (s *Store) Debit(ctx context.Context, actor string, account, amount int64, note, id string) error {
	if amount <= 0 {
		return fmt.Errorf("store: a debit must be positive")
	}
	return s.adjust(ctx, actor, "debit", account, -amount, note, id)
}

// adjust writes one owner's entry of kind credit or debit (amount signed: what the balance gains) under the
// account's lock. A repeated id is looked at before the free money, so a retry of a debit that went through
// answers the same even when the account has nothing free left.
func (s *Store) adjust(ctx context.Context, actor, kind string, account, amount int64, note, id string) error {
	if id == "" {
		var b [12]byte
		_, _ = rand.Read(b[:])
		id = hex.EncodeToString(b[:])
	}
	return s.audited(ctx, actor, "account."+kind, func(tx pgx.Tx) (string, any, error) {
		target := fmt.Sprintf("account/%d", account)
		detail := map[string]any{"amount_micro_usd": max(amount, -amount), "note": note, "id": id, "new": false}
		var balance, held int64
		err := tx.QueryRow(ctx, `SELECT balance, held FROM accounts WHERE id = $1 FOR UPDATE`, account).Scan(&balance, &held)
		if errors.Is(err, pgx.ErrNoRows) {
			return target, detail, ErrNotFound
		}
		if err != nil {
			return target, detail, err
		}
		var prevAccount, prevAmount int64
		err = tx.QueryRow(ctx, `SELECT account_id, amount FROM entries WHERE request_id = $1 AND kind = $2`,
			kind+"-"+id, kind).Scan(&prevAccount, &prevAmount)
		switch {
		case err == nil && (prevAccount != account || prevAmount != amount):
			return target, detail, fmt.Errorf("%w: %s id %q already used for account %d amount %d", ErrConflict, kind, id, prevAccount, max(prevAmount, -prevAmount))
		case err == nil:
			return target, detail, nil // a retry: done before
		case !errors.Is(err, pgx.ErrNoRows):
			return target, detail, err
		}
		if amount < 0 && balance-held < -amount {
			return target, detail, fmt.Errorf("%w: only %d micro-dollars are free (balance %d, held by open leases %d)", ErrRefused, max(balance-held, 0), balance, held)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO entries (request_id, account_id, kind, amount, detail) VALUES ($1, $2, $3, $4, $5)`,
			kind+"-"+id, account, kind, amount, map[string]string{"note": note}); err != nil {
			return target, detail, err
		}
		detail["new"] = true
		_, err = tx.Exec(ctx, `UPDATE accounts SET balance = balance + $2 WHERE id = $1`, account, amount)
		return target, detail, err
	})
}

// Totals are the three sides of the equations, for tests and the report.
type Totals struct{ Balance, Held, Entries, Leases int64 }

// TotalsOf reads them for one account in one snapshot.
func (s *Store) TotalsOf(ctx context.Context, account int64) (Totals, error) {
	var t Totals
	err := s.pool.QueryRow(ctx, `SELECT a.balance, a.held,
  (SELECT coalesce(sum(amount), 0)::bigint FROM entries WHERE account_id = a.id),
  (SELECT coalesce(sum(amount), 0)::bigint FROM leases WHERE account_id = a.id)
FROM accounts a WHERE a.id = $1`, account).Scan(&t.Balance, &t.Held, &t.Entries, &t.Leases)
	return t, err
}
