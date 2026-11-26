package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"runtime"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
)

// These tests need a PostgreSQL: TRACER_PG_URL, for example the own container tracer-postgres
// (postgres://postgres@127.0.0.1:15432/tracer?sslmode=disable). Each test works in a schema of its own.

func open(t testing.TB) (*Store, string) {
	t.Helper()
	base := os.Getenv("TRACER_PG_URL")
	if base == "" {
		t.Skip("TRACER_PG_URL not set")
	}
	var b [6]byte
	_, _ = rand.Read(b[:])
	schema := "t_" + hex.EncodeToString(b[:])
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close(context.Background())
	})
	url := base + "&search_path=" + schema
	s, err := Open(ctx, url, "test")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, url
}

func exec(t testing.TB, s *Store, sql string, args ...any) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

func TestMigrateUpDownUp(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	ms, _ := migrations()
	newest := len(ms)
	for _, step := range []struct{ target, want int }{{-1, newest}, {-1, newest}, {0, 0}, {1, 1}, {-1, newest}} {
		v, err := s.MigrateTo(ctx, step.target)
		if err != nil || v != step.want {
			t.Fatalf("to %d: version %d, %v", step.target, v, err)
		}
	}
	var n int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name IN ('accounts','keys','prices','audit')`).Scan(&n); err != nil || n != 4 {
		t.Fatalf("tables %d, %v", n, err)
	}
	if _, err := s.MigrateTo(ctx, 9); err == nil {
		t.Fatal("a version that does not exist")
	}
}

// Several processes start at once (a rolling restart, more instances): each step is applied once.
func TestManyProcessesMigrateAtOnce(t *testing.T) {
	_, url := open(t)
	ctx := context.Background()
	ms, _ := migrations()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(ctx, url, "other")
			if err != nil {
				errs <- err
				return
			}
			defer s.Close()
			if v, err := s.Migrate(ctx); err != nil || v != len(ms) {
				errs <- fmt.Errorf("version %d, %v", v, err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

func hashOf(key string) []byte { h := sha256.Sum256([]byte(key)); return h[:] }

func TestSnapshotHasOnlyUsableKeysAndCurrentPrices(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	exec(t, s, `INSERT INTO accounts (name, owner) VALUES ('ok', true), ('frozen', false)`)
	exec(t, s, `UPDATE accounts SET frozen = true WHERE name = 'frozen'`)
	exec(t, s, `INSERT INTO keys (account_id, hash, prefix, models, channels, limits, expires_at) VALUES
		((SELECT id FROM accounts WHERE name='ok'), $1, 'sk-good', '{qwen}', '{plan}', '{"rpm":60}', now() + interval '1 day'),
		((SELECT id FROM accounts WHERE name='ok'), $2, 'sk-revk', '{}', '{}', '{}', NULL),
		((SELECT id FROM accounts WHERE name='ok'), $3, 'sk-expd', '{}', '{}', '{}', now() - interval '1 second'),
		((SELECT id FROM accounts WHERE name='frozen'), $4, 'sk-frzn', '{}', '{}', '{}', NULL)`,
		hashOf("good"), hashOf("revoked"), hashOf("expired"), hashOf("frozen"))
	exec(t, s, `UPDATE keys SET revoked_at = now() WHERE prefix = 'sk-revk'`)
	exec(t, s, `INSERT INTO prices (model, input, cached, output, max_output, valid_from) VALUES
		('qwen', 1, 1, 1, 100, now() - interval '2 days'), ('qwen', 2, 1, 8, 4096, now() - interval '1 day'),
		('qwen', 9, 9, 9, 9, now() + interval '1 day')`)
	snap, err := s.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Keys) != 1 || snap.Keys[0].Prefix != "sk-good" || !snap.Keys[0].Owner || snap.Keys[0].Models[0] != "qwen" ||
		snap.Keys[0].Channels[0] != "plan" || string(snap.Keys[0].Limits) != `{"rpm": 60}` || snap.Keys[0].Expires.IsZero() {
		t.Fatalf("keys %+v", snap.Keys)
	}
	if want := sha256.Sum256([]byte("good")); snap.Keys[0].Hash != want {
		t.Fatal("hash")
	}
	if len(snap.Prices) != 1 || snap.Prices[0].Input != 2 || snap.Prices[0].MaxOutput != 4096 {
		t.Fatalf("prices %+v", snap.Prices)
	}
}

// A bug in Go must not become money: the schema refuses it on its own.
func TestTheDatabaseRefusesNonsense(t *testing.T) {
	s, _ := open(t)
	ctx := context.Background()
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	exec(t, s, `INSERT INTO accounts (name) VALUES ('a')`)
	for _, bad := range []string{
		`UPDATE accounts SET held = -1`,
		`INSERT INTO accounts (name) VALUES ('a')`,
		`INSERT INTO keys (account_id, hash, prefix) VALUES ((SELECT id FROM accounts), '\x00', 'p')`,
		`INSERT INTO keys (account_id, hash, prefix) VALUES (999, sha256('x'), 'p')`,
		`INSERT INTO prices (model, input, cached, output, max_output) VALUES ('m', -1, 0, 0, 1)`,
		`INSERT INTO prices (model, input, cached, output, max_output) VALUES ('m', 0, 0, 0, 0)`,
	} {
		if _, err := s.pool.Exec(ctx, bad); err == nil {
			t.Errorf("accepted: %s", bad)
		}
	}
}

func TestOpenNeedsAnInstanceAndGivesEachStartItsOwnBoot(t *testing.T) {
	_, url := open(t)
	if _, err := Open(context.Background(), url, ""); err == nil {
		t.Fatal("no instance name accepted")
	}
	a, _ := Open(context.Background(), url, "gw")
	b, _ := Open(context.Background(), url, "gw")
	defer a.Close()
	defer b.Close()
	if a.ID.Boot == b.ID.Boot || a.ID.Boot <= 0 {
		t.Fatalf("boots %d %d", a.ID.Boot, b.ID.Boot)
	}
}

// BenchmarkSnapshot10K: what the reload every 5 s costs with 10,000 keys, and the memory it holds.
func BenchmarkSnapshot10K(b *testing.B) {
	s, _ := open(b)
	ctx := context.Background()
	if _, err := s.Migrate(ctx); err != nil {
		b.Fatal(err)
	}
	exec(b, s, `INSERT INTO accounts (name) VALUES ('a')`)
	exec(b, s, `INSERT INTO keys (account_id, hash, prefix, limits) SELECT (SELECT id FROM accounts), sha256(g::text::bytea), 'sk-'||g, '{"rpm":60,"tpm":100000}' FROM generate_series(1,10000) g`)
	exec(b, s, `INSERT INTO prices (model, input, cached, output, max_output) SELECT 'm'||g, 1, 1, 1, 4096 FROM generate_series(1,20) g`)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	snap, err := s.Snapshot(ctx)
	if err != nil || len(snap.Keys) != 10000 {
		b.Fatal(len(snap.Keys), err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	held := float64(after.HeapAlloc-before.HeapAlloc) / 10000
	runtime.KeepAlive(snap)
	for b.Loop() {
		if _, err := s.Snapshot(ctx); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(held, "heldB/key")
}
