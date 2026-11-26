// Package store is every conversation with outside state: PostgreSQL always, Redis when configured (step v2b).
// It offers a few named operations and hides the driver, SQL, migrations and retries. Nothing in it is on the
// request path: the gateway reads snapshots and writes in the background (D-58, step-4-accounts.md §11).
package store

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Identity is one running process. Several may serve at once (a rolling restart, or more than one instance);
// what a process holds in PostgreSQL (leases, step v2a) belongs to its identity, so a restart releases only what
// its own earlier run left behind.
type Identity struct {
	Instance string // from the configuration; stable across restarts
	Boot     int64  // random per start
}

// Store is safe for concurrent use.
type Store struct {
	pool *pgxpool.Pool
	ID   Identity
}

// Open connects and checks the connection. instance names this process (for example "gw-1").
func Open(ctx context.Context, url, instance string) (*Store, error) {
	if instance == "" {
		return nil, errors.New("store: an instance name is required")
	}
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: %w", err)
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	return &Store{pool: pool, ID: Identity{Instance: instance, Boot: int64(binary.BigEndian.Uint64(b[:]) >> 1)}}, nil
}

// Close closes the connections.
func (s *Store) Close() { s.pool.Close() }

//go:embed migrations/*.sql
var migrationFiles embed.FS

type migration struct {
	version  int
	up, down string
}

func migrations() ([]migration, error) {
	entries, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	byVersion := map[int]*migration{}
	for _, e := range entries {
		name := e.Name() // 001_init.up.sql
		num, rest, ok := strings.Cut(name, "_")
		v, err := strconv.Atoi(num)
		if !ok || err != nil {
			return nil, fmt.Errorf("store: bad migration name %q", name)
		}
		b, err := migrationFiles.ReadFile("migrations/" + name)
		if err != nil {
			return nil, err
		}
		m := byVersion[v]
		if m == nil {
			m = &migration{version: v}
			byVersion[v] = m
		}
		switch {
		case strings.HasSuffix(rest, ".up.sql"):
			m.up = string(b)
		case strings.HasSuffix(rest, ".down.sql"):
			m.down = string(b)
		default:
			return nil, fmt.Errorf("store: bad migration name %q", name)
		}
	}
	out := make([]migration, 0, len(byVersion))
	for _, m := range byVersion {
		if m.up == "" || m.down == "" {
			return nil, fmt.Errorf("store: migration %d needs an up and a down file", m.version)
		}
		out = append(out, *m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i, m := range out {
		if m.version != i+1 {
			return nil, fmt.Errorf("store: migrations must be numbered 1, 2, 3...; found %d at place %d", m.version, i+1)
		}
	}
	return out, nil
}

// migrateLock is the advisory lock that lets one of several starting processes migrate while the others wait.
const migrateLock = 0x6c6c6d6777 // "llmgw"

// Migrate brings the schema to the newest version and returns it.
func (s *Store) Migrate(ctx context.Context) (int, error) { return s.MigrateTo(ctx, -1) }

// MigrateTo brings the schema to target (-1: the newest; 0: empty) and returns the version reached. Each step
// runs in its own transaction under an advisory lock, so two processes starting at once never apply a step twice.
func (s *Store) MigrateTo(ctx context.Context, target int) (int, error) {
	ms, err := migrations()
	if err != nil {
		return 0, err
	}
	if target == -1 {
		target = len(ms)
	}
	if target < 0 || target > len(ms) {
		return 0, fmt.Errorf("store: no migration %d (newest is %d)", target, len(ms))
	}
	for {
		done, v, err := s.migrateOne(ctx, ms, target)
		if err != nil || done {
			return v, err
		}
	}
}

// migrateOne applies or reverts one step towards target.
func (s *Store) migrateOne(ctx context.Context, ms []migration, target int) (done bool, version int, err error) {
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrateLock); err != nil {
			return err
		}
		// Created under the lock: CREATE TABLE IF NOT EXISTS by two sessions at once can still collide.
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version integer NOT NULL)`); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM schema_version`).Scan(&version); err != nil {
			return err
		}
		switch {
		case version == target:
			done = true
			return nil
		case version < target:
			if _, err := tx.Exec(ctx, ms[version].up); err != nil {
				return fmt.Errorf("migration %d up: %w", version+1, err)
			}
			version++
		default:
			if _, err := tx.Exec(ctx, ms[version-1].down); err != nil {
				return fmt.Errorf("migration %d down: %w", version, err)
			}
			version--
		}
		if _, err := tx.Exec(ctx, `DELETE FROM schema_version`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO schema_version VALUES ($1)`, version)
		return err
	})
	if err != nil {
		return false, version, fmt.Errorf("store: %w", err)
	}
	return done, version, nil
}

// Key is what the gateway needs to know about one usable key. The key itself is never stored, only its hash.
type Key struct {
	ID        int64
	Hash      [32]byte
	Prefix    string
	AccountID int64
	Owner     bool      // the owner's account: no cache salt
	Models    []string  // empty: every model
	Channels  []string  // granted plan channels
	Limits    []byte    // JSON, read by budget (step v2a)
	Expires   time.Time // zero: never
}

// Price is the current price of one model.
type Price struct {
	ID                    int64
	Model                 string
	Input, Cached, Output int64 // micro-dollars per million tokens
	MaxOutput             int
}

// Snapshot is everything the request path reads, taken in one transaction so keys and prices agree.
type Snapshot struct {
	Taken  time.Time
	Keys   []Key
	Prices []Price
}

// Snapshot reads the usable keys (not revoked, not expired, account not frozen) and the current prices.
func (s *Store) Snapshot(ctx context.Context) (*Snapshot, error) {
	snap := &Snapshot{}
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&snap.Taken); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
SELECT k.id, k.hash, k.prefix, k.account_id, a.owner, k.models, k.channels, k.limits, k.expires_at
  FROM keys k JOIN accounts a ON a.id = k.account_id
 WHERE k.revoked_at IS NULL AND (k.expires_at IS NULL OR k.expires_at > now()) AND NOT a.frozen`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var k Key
			var hash []byte
			var exp *time.Time
			if err := rows.Scan(&k.ID, &hash, &k.Prefix, &k.AccountID, &k.Owner, &k.Models, &k.Channels, &k.Limits, &exp); err != nil {
				rows.Close()
				return err
			}
			copy(k.Hash[:], hash)
			if exp != nil {
				k.Expires = *exp
			}
			snap.Keys = append(snap.Keys, k)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows, err = tx.Query(ctx, `
SELECT DISTINCT ON (model) id, model, input, cached, output, max_output
  FROM prices WHERE valid_from <= now() ORDER BY model, valid_from DESC`)
		if err != nil {
			return err
		}
		for rows.Next() {
			var p Price
			if err := rows.Scan(&p.ID, &p.Model, &p.Input, &p.Cached, &p.Output, &p.MaxOutput); err != nil {
				rows.Close()
				return err
			}
			snap.Prices = append(snap.Prices, p)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("store: snapshot: %w", err)
	}
	return snap, nil
}
