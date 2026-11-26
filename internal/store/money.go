package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Money in PostgreSQL, by blocks (escrow). Three equations hold after every statement and after any crash:
//
//	balance = sum of entries             held = sum of leases             balance - held may be < 0 only by overspend
//
// Every statement is one round trip and can be repeated without harm.

// DeadAfter is how long a process may stay silent before any other process gives its leases back. Beat runs every
// BeatEvery; a process whose last beat succeeded longer than DeadAfter/2 ago must stop charging from its leases
// (budget does), so a process that is only cut off never spends money that was already given back.
const (
	BeatEvery = 10 * time.Second
	DeadAfter = time.Minute
)

// Beat says this process is alive.
func (s *Store) Beat(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `INSERT INTO instances (instance, boot) VALUES ($1, $2)
ON CONFLICT (instance, boot) DO UPDATE SET beat = now()`, s.ID.Instance, s.ID.Boot)
	if err != nil {
		return fmt.Errorf("store: beat: %w", err)
	}
	return nil
}

// ReleaseDead gives back the leases of every other process silent for longer than after, and forgets those
// processes. Charges they had not flushed are lost; we pay them (P4-5). It returns how much money came back.
func (s *Store) ReleaseDead(ctx context.Context, after time.Duration) (int64, error) {
	var back int64
	err := s.pool.QueryRow(ctx, `
WITH dead AS (
  DELETE FROM instances WHERE beat < now() - make_interval(secs => $3) AND NOT (instance = $1 AND boot = $2)
  RETURNING instance, boot),
l AS (DELETE FROM leases USING dead WHERE leases.instance = dead.instance AND leases.boot = dead.boot
      RETURNING leases.account_id, leases.amount),
s AS (SELECT account_id, sum(amount)::bigint AS amount FROM l GROUP BY account_id),
u AS (UPDATE accounts SET held = held - s.amount FROM s WHERE accounts.id = s.account_id RETURNING s.amount)
SELECT coalesce(sum(amount), 0)::bigint FROM u`, s.ID.Instance, s.ID.Boot, after.Seconds()).Scan(&back)
	if err != nil {
		return 0, fmt.Errorf("store: release dead: %w", err)
	}
	return back, nil
}

// Grant moves up to want of an account's available money (balance − held) into this process's lease, but only
// if at least min is available. It returns what was granted (0: not enough; the account may also be frozen).
// It also beats: a lease never exists without a recent beat of its holder.
func (s *Store) Grant(ctx context.Context, account, want, min int64) (int64, error) {
	var got int64
	err := s.pool.QueryRow(ctx, `
WITH s AS (
  SELECT id, LEAST($2::bigint, balance - held) AS g FROM accounts
   WHERE id = $1 AND NOT frozen AND balance - held >= $3::bigint
   FOR UPDATE),
a AS (UPDATE accounts SET held = held + s.g FROM s WHERE accounts.id = s.id RETURNING s.g),
i AS (INSERT INTO leases (account_id, instance, boot, amount) SELECT $1, $4, $5, g FROM a
      ON CONFLICT (account_id, instance, boot) DO UPDATE SET amount = leases.amount + EXCLUDED.amount, updated_at = now()
      RETURNING 1),
b AS (INSERT INTO instances (instance, boot) VALUES ($4, $5) ON CONFLICT (instance, boot) DO UPDATE SET beat = now() RETURNING 1)
SELECT g FROM a, (SELECT count(*) FROM i) AS done, (SELECT count(*) FROM b) AS beat`, account, want, min, s.ID.Instance, s.ID.Boot).Scan(&got)
	if err == pgx.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: grant: %w", err)
	}
	return got, nil
}

// Entry is one charge (amount < 0) against a lease of this process.
type Entry struct {
	RequestID string
	AccountID int64
	Amount    int64
	Detail    json.RawMessage
}

// Attempt is one try at a channel: what it cost us.
type Attempt struct {
	RequestID             string
	N                     int
	Channel               string
	Input, Cached, Output int64
	Cost                  int64
}

// Flush writes charges and attempts in one statement: each charge lowers the balance by its amount, and the lease
// and held by the part the lease covered (all of it, unless the provider produced more than was reserved), once. A charge already written (a retry after a timeout) is skipped by its request id and counts
// nothing, so flushing the same batch twice is the same as once. It returns how many charges were new.
func (s *Store) Flush(ctx context.Context, es []Entry, as []Attempt) (int, error) {
	if len(es) == 0 && len(as) == 0 {
		return 0, nil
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
	var n int
	err := s.pool.QueryRow(ctx, `
WITH e AS (
  INSERT INTO entries (request_id, account_id, kind, amount, detail)
  SELECT r, a, 'charge', m, d::jsonb FROM unnest($1::text[], $2::bigint[], $3::bigint[], $4::text[]) AS t(r, a, m, d)
  ON CONFLICT (request_id, kind) DO NOTHING
  RETURNING account_id, -amount AS spent),
s AS (SELECT account_id, sum(spent)::bigint AS spent FROM e GROUP BY account_id),
o AS (SELECT account_id, amount FROM leases WHERE instance = $5 AND boot = $6
       AND account_id IN (SELECT account_id FROM s) FOR UPDATE),
d AS (SELECT s.account_id, s.spent, LEAST(s.spent, coalesce(o.amount, 0)) AS covered
        FROM s LEFT JOIN o ON o.account_id = s.account_id),
l AS (UPDATE leases SET amount = leases.amount - d.covered, updated_at = now() FROM d
       WHERE leases.account_id = d.account_id AND instance = $5 AND boot = $6 RETURNING 1),
u AS (UPDATE accounts SET balance = balance - d.spent, held = held - d.covered FROM d
       WHERE accounts.id = d.account_id RETURNING 1),
x AS (INSERT INTO attempts (request_id, n, channel, input, cached, output, cost)
      SELECT * FROM unnest($7::text[], $8::int[], $9::text[], $10::bigint[], $11::bigint[], $12::bigint[], $13::bigint[])
      ON CONFLICT (request_id, n) DO NOTHING RETURNING 1)
SELECT (SELECT count(*) FROM e)::int + 0 * ((SELECT count(*) FROM l) + (SELECT count(*) FROM u) + (SELECT count(*) FROM x))`,
		ids, accts, amounts, details, s.ID.Instance, s.ID.Boot, aIDs, aN, aCh, aIn, aCa, aOut, aCost).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: flush: %w", err)
	}
	return n, nil
}

// GiveBack returns what is left of this process's lease of an account to the account (after its last flush).
func (s *Store) GiveBack(ctx context.Context, account int64) error {
	_, err := s.pool.Exec(ctx, `
WITH l AS (DELETE FROM leases WHERE account_id = $1 AND instance = $2 AND boot = $3 RETURNING amount)
UPDATE accounts SET held = held - l.amount FROM l WHERE accounts.id = $1`, account, s.ID.Instance, s.ID.Boot)
	if err != nil {
		return fmt.Errorf("store: give back: %w", err)
	}
	return nil
}

// ReleaseEarlierBoots gives back the leases an earlier run of this instance left behind (a crash or a kill):
// they belong to an identity that no longer runs. Charges it had not flushed are lost; we pay them (P4-5).
// It returns how much money came back.
func (s *Store) ReleaseEarlierBoots(ctx context.Context) (int64, error) {
	var back int64
	err := s.pool.QueryRow(ctx, `
WITH i AS (DELETE FROM instances WHERE instance = $1 AND boot <> $2),
l AS (DELETE FROM leases WHERE instance = $1 AND boot <> $2 RETURNING account_id, amount),
s AS (SELECT account_id, sum(amount)::bigint AS amount FROM l GROUP BY account_id),
u AS (UPDATE accounts SET held = held - s.amount FROM s WHERE accounts.id = s.account_id RETURNING s.amount)
SELECT coalesce(sum(amount), 0)::bigint FROM u`, s.ID.Instance, s.ID.Boot).Scan(&back)
	if err != nil {
		return 0, fmt.Errorf("store: release: %w", err)
	}
	return back, nil
}

// Credit adds money to an account, with its entry and audit row, in one transaction.
func (s *Store) Credit(ctx context.Context, actor string, account, amount int64, note string) error {
	if amount <= 0 {
		return fmt.Errorf("store: a credit must be positive")
	}
	return s.audited(ctx, actor, "account.credit", func(tx pgx.Tx) (string, any, error) {
		var id int64
		if err := tx.QueryRow(ctx, `UPDATE accounts SET balance = balance + $2 WHERE id = $1 RETURNING id`, account, amount).Scan(&id); err != nil {
			if err == pgx.ErrNoRows {
				err = ErrNotFound
			}
			return "", nil, err
		}
		var b [12]byte
		_, _ = rand.Read(b[:])
		_, err := tx.Exec(ctx, `INSERT INTO entries (request_id, account_id, kind, amount, detail) VALUES ($1, $2, 'credit', $3, $4)`,
			"credit-"+hex.EncodeToString(b[:]), account, amount, map[string]string{"note": note})
		return fmt.Sprintf("account/%d", account), map[string]any{"amount_micro_usd": amount, "note": note}, err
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
