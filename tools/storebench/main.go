// Command storebench measures what the escrow decision (P4-10) rests on: one Redis Lua round trip and one
// PostgreSQL reserve and settle, alone and with many callers on one account. It writes only to its own
// tables (sb_*) and keys (sb:*), which it creates and drops.
//
//	storebench -pg postgres://... -redis 127.0.0.1:6379 -n 5000 -c 1,16,64
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// grant is the shape of the planned script: six budgets refilled and taken together.
const grant = `
local now = redis.call('TIME'); now = now[1] * 1000 + math.floor(now[2] / 1000)
local give = {}
for i = 1, #KEYS do
  local t = redis.call('HMGET', KEYS[i], 'tok', 'at')
  local tok, at = tonumber(t[1]) or 1e9, tonumber(t[2]) or now
  tok = math.min(1e9, tok + (now - at) * 1000)
  if tok < 1 then return {0} end
  give[i] = tok
end
for i = 1, #KEYS do
  redis.call('HSET', KEYS[i], 'tok', give[i] - 1, 'at', now)
  redis.call('PEXPIRE', KEYS[i], 120000)
end
return {1}`

func main() {
	pgURL := flag.String("pg", "", "PostgreSQL URL (empty: skip)")
	rAddr := flag.String("redis", "", "Redis address (empty: skip)")
	n := flag.Int("n", 5000, "operations per run")
	cs := flag.String("c", "1,16,64", "concurrent callers")
	flag.Parse()
	ctx := context.Background()
	var levels []int
	for _, s := range strings.Split(*cs, ",") {
		c, err := strconv.Atoi(s)
		if err != nil || c < 1 {
			fail(fmt.Errorf("bad -c %q", s))
		}
		levels = append(levels, c)
	}
	fmt.Printf("| store | operation | callers | p50 ms | p99 ms | per second |\n|---|---|---|---|---|---|\n")
	if *rAddr != "" {
		rdb := redis.NewClient(&redis.Options{Addr: *rAddr, PoolSize: 128})
		sha, err := rdb.ScriptLoad(ctx, grant).Result()
		fail(err)
		keys := []string{"sb:{k}:a", "sb:{k}:b", "sb:{k}:c", "sb:{k}:d", "sb:{k}:e", "sb:{k}:f"}
		for _, c := range levels {
			row("redis", "EVALSHA grant (6 budgets, one key)", c, run(*n, c, func(int) error {
				return rdb.EvalSha(ctx, sha, keys).Err()
			}))
		}
		for _, c := range levels {
			row("redis", "PING", c, run(*n, c, func(int) error { return rdb.Ping(ctx).Err() }))
		}
		rdb.Del(ctx, keys...)
	}
	if *pgURL != "" {
		pool, err := pgxpool.New(ctx, *pgURL+pick(strings.Contains(*pgURL, "?"), "&", "?")+"pool_max_conns=128")
		fail(err)
		_, err = pool.Exec(ctx, `
DROP TABLE IF EXISTS sb_holds, sb_accounts;
CREATE TABLE sb_accounts (id int PRIMARY KEY, balance bigint NOT NULL, held bigint NOT NULL DEFAULT 0 CHECK (held >= 0));
CREATE TABLE sb_holds (request_id bigint PRIMARY KEY, account_id int NOT NULL REFERENCES sb_accounts, amount bigint NOT NULL);
INSERT INTO sb_accounts SELECT g, 1000000000000 FROM generate_series(0, 1023) g;`)
		fail(err)
		var seq atomic.Int64
		reserve := func(acct int) error {
			id := seq.Add(1)
			tag, err := pool.Exec(ctx, `WITH a AS (UPDATE sb_accounts SET held = held + $2 WHERE id = $1 AND balance - held >= $2 RETURNING id)
INSERT INTO sb_holds SELECT $3, id, $2 FROM a`, acct, 100, id)
			if err == nil && tag.RowsAffected() != 1 {
				err = fmt.Errorf("no row")
			}
			return err
		}
		settleNext := atomic.Int64{}
		settle := func() error {
			id := settleNext.Add(1)
			_, err := pool.Exec(ctx, `WITH h AS (DELETE FROM sb_holds WHERE request_id = $1 RETURNING account_id, amount)
UPDATE sb_accounts SET held = held - h.amount, balance = balance - 90 FROM h WHERE sb_accounts.id = h.account_id`, id)
			return err
		}
		for _, c := range levels {
			row("postgres", "reserve, one hot account", c, run(*n, c, func(int) error { return reserve(0) }))
			row("postgres", "settle, one hot account", c, run(*n, c, func(int) error { return settle() }))
		}
		for _, c := range levels {
			row("postgres", "reserve, a different account per caller", c, run(*n, c, func(w int) error { return reserve(1 + w%1023) }))
		}
		batch := make([]int64, 1000)
		row("postgres", "flush: 1,000 entries in one statement", 1, run(200, 1, func(int) error {
			for i := range batch {
				batch[i] = seq.Add(1)
			}
			_, err := pool.Exec(ctx, `INSERT INTO sb_holds SELECT unnest($1::bigint[]), 0, 1`, batch)
			return err
		}))
		_, err = pool.Exec(ctx, `DROP TABLE sb_holds, sb_accounts`)
		fail(err)
	}
}

type result struct {
	lat     []time.Duration
	elapsed time.Duration
}

// run performs n operations with c callers, each timed alone.
func run(n, c int, op func(worker int) error) result {
	lat := make([]time.Duration, n)
	var next atomic.Int64
	var wg sync.WaitGroup
	t0 := time.Now()
	for w := range c {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= n {
					return
				}
				s := time.Now()
				fail(op(w))
				lat[i] = time.Since(s)
			}
		}()
	}
	wg.Wait()
	return result{lat, time.Since(t0)}
}

func row(store, op string, c int, r result) {
	slices.Sort(r.lat)
	q := func(p float64) float64 { return float64(r.lat[int(float64(len(r.lat)-1)*p)].Microseconds()) / 1000 }
	fmt.Printf("| %s | %s | %d | %.3f | %.3f | %.0f |\n", store, op, c, q(.5), q(.99), float64(len(r.lat))/r.elapsed.Seconds())
}

func pick(b bool, x, y string) string {
	if b {
		return x
	}
	return y
}

func fail(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "storebench:", err)
		os.Exit(1)
	}
}
