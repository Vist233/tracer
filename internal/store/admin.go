package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// The writes of the admin API. Each one and its audit row are one transaction: a change nobody can trace does
// not happen (D-33). The key itself never reaches this package, only its hash and a short prefix.

// The errors of a write, in the caller's words: nothing outside this package knows the database's error codes.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("already exists")
	ErrRefused  = errors.New("refused by the database") // a constraint: unknown account, negative price, bad value
)

// meaning turns a database error into one of the errors above (wrapped, so the detail stays readable).
func meaning(err error) error {
	var pg *pgconn.PgError
	if !errors.As(err, &pg) {
		return err
	}
	switch {
	case pg.Code == "23505":
		return fmt.Errorf("%w: %s", ErrConflict, pg.Message)
	case pg.Code == "23503", pg.Code == "23514", strings.HasPrefix(pg.Code, "22"):
		return fmt.Errorf("%w: %s", ErrRefused, pg.Message)
	}
	return err
}

// Account as an owner sees it.
type Account struct {
	ID      int64     `json:"id"`
	Name    string    `json:"name"`
	Balance int64     `json:"balance_micro_usd"`
	Held    int64     `json:"held_micro_usd"`
	Frozen  bool      `json:"frozen"`
	Owner   bool      `json:"owner"`
	Created time.Time `json:"created_at"`
}

// KeyInfo is a key as listed: never the key, never its hash.
type KeyInfo struct {
	ID        int64           `json:"id"`
	AccountID int64           `json:"account_id"`
	Prefix    string          `json:"prefix"`
	Name      string          `json:"name"`
	Models    []string        `json:"models"`
	Channels  []string        `json:"channels"`
	Limits    json.RawMessage `json:"limits"`
	Expires   *time.Time      `json:"expires_at,omitempty"`
	Revoked   *time.Time      `json:"revoked_at,omitempty"`
	Created   time.Time       `json:"created_at"`
}

// NewKey is what an owner asks for.
type NewKey struct {
	AccountID int64           `json:"account_id"`
	Name      string          `json:"name"`
	Models    []string        `json:"models"`
	Channels  []string        `json:"channels"`
	Limits    json.RawMessage `json:"limits"`
	Expires   *time.Time      `json:"expires_at"`
}

// NewPrice is a price from now on.
type NewPrice struct {
	Model     string `json:"model"`
	Input     int64  `json:"input"`
	Cached    int64  `json:"cached"`
	Output    int64  `json:"output"`
	MaxOutput int    `json:"max_output"`
}

// AuditRow is one recorded change.
type AuditRow struct {
	ID     int64           `json:"id"`
	At     time.Time       `json:"at"`
	Actor  string          `json:"actor"`
	Action string          `json:"action"`
	Target string          `json:"target"`
	Detail json.RawMessage `json:"detail"`
}

// audited runs f and records the change in the same transaction.
func (s *Store) audited(ctx context.Context, actor, action string, f func(tx pgx.Tx) (target string, detail any, err error)) error {
	return meaning(pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		target, detail, err := f(tx)
		if err != nil {
			return err
		}
		d, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO audit (actor, action, target, detail) VALUES ($1, $2, $3, $4)`, actor, action, target, d)
		return err
	}))
}

// CreateAccount adds an account with no money.
func (s *Store) CreateAccount(ctx context.Context, actor, name string, owner bool) (id int64, err error) {
	err = s.audited(ctx, actor, "account.create", func(tx pgx.Tx) (string, any, error) {
		err := tx.QueryRow(ctx, `INSERT INTO accounts (name, owner) VALUES ($1, $2) RETURNING id`, name, owner).Scan(&id)
		return fmt.Sprintf("account/%d", id), map[string]any{"name": name, "owner": owner}, err
	})
	return id, err
}

// Accounts lists every account.
func (s *Store) Accounts(ctx context.Context) ([]Account, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, name, balance, held, frozen, owner, created_at FROM accounts ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (a Account, err error) {
		err = r.Scan(&a.ID, &a.Name, &a.Balance, &a.Held, &a.Frozen, &a.Owner, &a.Created)
		return a, err
	})
}

// CreateKey stores a key by its hash. The caller generated the key and shows it once.
func (s *Store) CreateKey(ctx context.Context, actor string, hash [32]byte, prefix string, k NewKey) (id int64, err error) {
	if k.Limits == nil {
		k.Limits = json.RawMessage(`{}`)
	}
	if k.Models == nil {
		k.Models = []string{}
	}
	if k.Channels == nil {
		k.Channels = []string{}
	}
	err = s.audited(ctx, actor, "key.create", func(tx pgx.Tx) (string, any, error) {
		err := tx.QueryRow(ctx, `INSERT INTO keys (account_id, hash, prefix, name, models, channels, limits, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`, k.AccountID, hash[:], prefix, k.Name, k.Models, k.Channels, []byte(k.Limits), k.Expires).Scan(&id)
		return fmt.Sprintf("key/%d", id), map[string]any{"account_id": k.AccountID, "prefix": prefix, "name": k.Name,
			"models": k.Models, "channels": k.Channels, "limits": k.Limits, "expires_at": k.Expires}, err
	})
	return id, err
}

// Keys lists the keys of one account (0: all).
func (s *Store) Keys(ctx context.Context, account int64) ([]KeyInfo, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, account_id, prefix, name, models, channels, limits, expires_at, revoked_at, created_at
FROM keys WHERE $1 = 0 OR account_id = $1 ORDER BY id`, account)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (k KeyInfo, err error) {
		var limits []byte
		err = r.Scan(&k.ID, &k.AccountID, &k.Prefix, &k.Name, &k.Models, &k.Channels, &limits, &k.Expires, &k.Revoked, &k.Created)
		k.Limits = limits
		return k, err
	})
}

// RevokeKey stops a key at the next reload. Revoking twice is the same as once.
func (s *Store) RevokeKey(ctx context.Context, actor string, id int64) error {
	return s.audited(ctx, actor, "key.revoke", func(tx pgx.Tx) (string, any, error) {
		tag, err := tx.Exec(ctx, `UPDATE keys SET revoked_at = coalesce(revoked_at, now()) WHERE id = $1`, id)
		if err == nil && tag.RowsAffected() == 0 {
			err = ErrNotFound
		}
		return fmt.Sprintf("key/%d", id), nil, err
	})
}

// MaxPrice is the highest price per million tokens (micro-dollars, $10,000): budget's cost multiplies a price by
// at most 10 million tokens, which stays far inside int64 only below it (BUG-84).
const MaxPrice = 10_000_000_000

// AddPrice sets a model's price from now on; earlier prices stay for the requests that started with them.
func (s *Store) AddPrice(ctx context.Context, actor string, p NewPrice) (id int64, err error) {
	if p.Input > MaxPrice || p.Cached > MaxPrice || p.Output > MaxPrice {
		return 0, fmt.Errorf("%w: a price above %d micro-dollars per million tokens", ErrRefused, int64(MaxPrice))
	}
	err = s.audited(ctx, actor, "price.add", func(tx pgx.Tx) (string, any, error) {
		err := tx.QueryRow(ctx, `INSERT INTO prices (model, input, cached, output, max_output) VALUES ($1, $2, $3, $4, $5) RETURNING id`,
			p.Model, p.Input, p.Cached, p.Output, p.MaxOutput).Scan(&id)
		return fmt.Sprintf("price/%d", id), p, err
	})
	return id, err
}

// Audit returns the newest changes first.
func (s *Store) Audit(ctx context.Context, limit int) ([]AuditRow, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, at, actor, action, target, detail FROM audit ORDER BY id DESC LIMIT $1`, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (a AuditRow, err error) {
		var d []byte
		err = r.Scan(&a.ID, &a.At, &a.Actor, &a.Action, &a.Target, &d)
		a.Detail = d
		return a, err
	})
}

// PriceRow is one price as recorded. Current marks the one a request starting now pays.
type PriceRow struct {
	ID int64 `json:"id"`
	NewPrice
	ValidFrom time.Time `json:"valid_from"`
	Current   bool      `json:"current"`
}

// Prices lists every price, each model's newest first.
func (s *Store) Prices(ctx context.Context) ([]PriceRow, error) {
	rows, err := s.pool.Query(ctx, `
SELECT id, model, input, cached, output, max_output, valid_from,
       valid_from = max(valid_from) FILTER (WHERE valid_from <= now()) OVER (PARTITION BY model)
  FROM prices ORDER BY model, valid_from DESC`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (p PriceRow, err error) {
		var current *bool
		err = r.Scan(&p.ID, &p.Model, &p.Input, &p.Cached, &p.Output, &p.MaxOutput, &p.ValidFrom, &current)
		p.Current = current != nil && *current
		return p, err
	})
}

// LedgerRow is one entry of an account: a charge (a request, by the gateway's request id), a credit or a debit
// (by "credit-" or "debit-" and the owner's id). Amount is what the balance gained, negative for charges and
// debits.
type LedgerRow struct {
	ID     int64           `json:"id"`
	Ref    string          `json:"ref"`
	Kind   string          `json:"kind"`
	Amount int64           `json:"amount_micro_usd"`
	Detail json.RawMessage `json:"detail"`
	At     time.Time       `json:"at"`
}

// Entries returns up to limit entries of one account, newest first, older than the entry before (0: from the
// newest). An account that does not exist is ErrNotFound; one with no entries an empty list.
func (s *Store) Entries(ctx context.Context, account, before int64, limit int) ([]LedgerRow, error) {
	rows, err := s.pool.Query(ctx, `
SELECT id, request_id, kind, amount, detail, at FROM entries
 WHERE account_id = $1 AND ($2 = 0 OR id < $2) ORDER BY id DESC LIMIT $3`, account, before, limit)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (e LedgerRow, err error) {
		var d []byte
		err = r.Scan(&e.ID, &e.Ref, &e.Kind, &e.Amount, &d, &e.At)
		e.Detail = d
		return e, err
	})
	if err != nil || len(out) > 0 {
		return out, err
	}
	return []LedgerRow{}, s.exists(ctx, account)
}

// exists is nil for an account that exists, ErrNotFound for one that does not.
func (s *Store) exists(ctx context.Context, account int64) error {
	var ok bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM accounts WHERE id = $1)`, account).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	return nil
}

// UsageRow is what one model was charged for. Only charged requests are recorded (a model without a price
// writes no entry), so a free model does not appear.
type UsageRow struct {
	Model    string `json:"model"`
	Requests int64  `json:"requests"`
	Input    int64  `json:"input_tokens"`
	Cached   int64  `json:"cached_tokens"`
	Output   int64  `json:"output_tokens"`
	Charged  int64  `json:"charged_micro_usd"`
}

// Usage totals the charges per model of one account (0: every account) since a time (zero: ever), from the
// entries the budget writes (detail: model and tokens).
func (s *Store) Usage(ctx context.Context, account int64, since time.Time) ([]UsageRow, error) {
	if account != 0 {
		if err := s.exists(ctx, account); err != nil {
			return nil, err
		}
	}
	rows, err := s.pool.Query(ctx, `
SELECT coalesce(detail->>'model', ''), count(*), coalesce(sum((detail->>'input')::bigint), 0)::bigint,
       coalesce(sum((detail->>'cached')::bigint), 0)::bigint, coalesce(sum((detail->>'output')::bigint), 0)::bigint,
       (-sum(amount))::bigint
  FROM entries WHERE kind = 'charge' AND ($1 = 0 OR account_id = $1) AND at >= $2
 GROUP BY 1 ORDER BY 1`, account, since)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (u UsageRow, err error) {
		err = r.Scan(&u.Model, &u.Requests, &u.Input, &u.Cached, &u.Output, &u.Charged)
		return u, err
	})
}

// NewUser is everything one registration sets: an account, its first money and its first key. Every limit is
// optional: a key without limits is held back only by its account's money.
type NewUser struct {
	Name   string `json:"name"`
	Owner  bool   `json:"owner"`
	Credit int64  `json:"credit_micro_usd"` // the opening balance; 0: none
	Key    NewKey `json:"key"`              // AccountID is ignored: the new account's
}

// User is what a registration made.
type User struct {
	AccountID int64 `json:"account_id"`
	KeyID     int64 `json:"key_id"`
	Balance   int64 `json:"balance_micro_usd"`
}

// RegisterUser creates the account, credits its opening balance and stores its key in one transaction with one
// audit row: a registration happens entirely or not at all (a failed key leaves no empty account behind).
func (s *Store) RegisterUser(ctx context.Context, actor string, hash [32]byte, prefix string, u NewUser) (out User, err error) {
	if u.Name == "" {
		return out, fmt.Errorf("%w: name is required", ErrRefused)
	}
	if u.Credit < 0 {
		return out, fmt.Errorf("%w: credit_micro_usd must not be negative", ErrRefused)
	}
	k := u.Key
	if k.Limits == nil {
		k.Limits = json.RawMessage(`{}`)
	}
	if k.Models == nil {
		k.Models = []string{}
	}
	if k.Channels == nil {
		k.Channels = []string{}
	}
	err = s.audited(ctx, actor, "user.register", func(tx pgx.Tx) (string, any, error) {
		if err := tx.QueryRow(ctx, `INSERT INTO accounts (name, owner) VALUES ($1, $2) RETURNING id`, u.Name, u.Owner).Scan(&out.AccountID); err != nil {
			return "", nil, err
		}
		target := fmt.Sprintf("account/%d", out.AccountID)
		if u.Credit > 0 {
			if _, err := tx.Exec(ctx, `INSERT INTO entries (request_id, account_id, kind, amount, detail) VALUES ($1, $2, 'credit', $3, $4)`,
				fmt.Sprintf("credit-register-%d", out.AccountID), out.AccountID, u.Credit, map[string]string{"note": "opening balance"}); err != nil {
				return target, nil, err
			}
			if _, err := tx.Exec(ctx, `UPDATE accounts SET balance = balance + $2 WHERE id = $1`, out.AccountID, u.Credit); err != nil {
				return target, nil, err
			}
			out.Balance = u.Credit
		}
		err := tx.QueryRow(ctx, `INSERT INTO keys (account_id, hash, prefix, name, models, channels, limits, expires_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8) RETURNING id`, out.AccountID, hash[:], prefix, k.Name, k.Models, k.Channels, []byte(k.Limits), k.Expires).Scan(&out.KeyID)
		return target, map[string]any{"name": u.Name, "owner": u.Owner, "credit_micro_usd": u.Credit, "key_id": out.KeyID,
			"prefix": prefix, "key_name": k.Name, "models": k.Models, "channels": k.Channels, "limits": k.Limits, "expires_at": k.Expires}, err
	})
	if err != nil {
		return User{}, err
	}
	return out, nil
}
