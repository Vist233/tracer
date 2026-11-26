package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Vist233/tracer/internal/config"
)

// Stores stopped and started under load (phases/step-4-accounts.md §14.4). They stop the own containers
// tracer-postgres and tracer-redis, so they run only when asked: TRACER_SLOW=1 and TRACER_DOCKER=1 (make release).

func docker(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
		t.Fatalf("docker %v: %v %s", args, err, out)
	}
}

func outageAllowed(t *testing.T) {
	if os.Getenv("TRACER_SLOW") == "" || os.Getenv("TRACER_DOCKER") == "" {
		t.Skip("stops the own containers: TRACER_SLOW=1 TRACER_DOCKER=1")
	}
}

// load sends requests from n clients until stop is closed and counts the statuses.
func load(addr, key string, n int, stop <-chan struct{}) (counts func() map[int]int64, wait func()) {
	var mu sync.Mutex
	m := map[int]int64{}
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				code := callWhole(addr, key, []byte(streamBody()))
				mu.Lock()
				m[code]++
				mu.Unlock()
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}
	return func() map[int]int64 {
		mu.Lock()
		defer mu.Unlock()
		c := map[int]int64{}
		for k, v := range m {
			c[k] = v
		}
		return c
	}, wg.Wait
}

// PostgreSQL stopped under load: requests are served from the lease while the last beat is fresh, refused with
// 503 after 30 s without one (R-b, R-d), served again after the restart; every answered request is charged
// exactly once and the equations hold.
func TestPostgresStoppedUnderLoadWithTheDatabase(t *testing.T) {
	outageAllowed(t)
	url, db := pgSchema(t)
	up := fakeUpstream(t, 0, 2)
	g := start(t, up.URL, withStoreNamed(url, "gw-pg"))
	key := paidAccount(t, g.admin, 1_000_000)
	for t1 := time.Now(); callWhole(g.public, key, []byte(streamBody())) != 200; time.Sleep(20 * time.Millisecond) {
		if time.Since(t1) > 3*time.Second {
			t.Fatal("key never worked")
		}
	}
	stop := make(chan struct{})
	counts, wait := load(g.public, key, 4, stop)
	time.Sleep(2 * time.Second)
	docker(t, "stop", "tracer-postgres")
	t.Cleanup(func() { exec.Command("docker", "start", "tracer-postgres").Run() })
	time.Sleep(15 * time.Second)
	during := counts()
	time.Sleep(22 * time.Second) // past 30 s without a beat
	refusedAfter := counts()[503] - during[503]
	docker(t, "start", "tracer-postgres")
	time.Sleep(15 * time.Second) // reconnect, beat, flush
	close(stop)
	wait()
	final := counts()
	time.Sleep(2 * time.Second)                           // the last flush
	if err := db.Ping(context.Background()); err != nil { // the test's own connection died with the server
		db2, _ := pgSchemaConn(t, url)
		db = db2
	}
	var charged int64
	db.QueryRow(context.Background(), `SELECT count(*) FROM entries WHERE kind = 'charge'`).Scan(&charged)
	balance, _, _, _ := totals(t, db)
	t.Logf("statuses %v; 503 in the second half of the outage %d; charged %d; balance %d", final, refusedAfter, charged, balance)
	if during[200] == 0 {
		t.Error("nothing was served from the lease in the first seconds of the outage")
	}
	if refusedAfter == 0 {
		t.Error("paid requests were still served 30 s after the last beat")
	}
	if charged != final[200]+1 { // +1: the request of waitStatus
		t.Errorf("%d answered, %d charged: each answered request must be charged exactly once", final[200]+1, charged)
	}
	if balance != 1_000_000-2*charged {
		t.Errorf("balance %d, want %d", balance, 1_000_000-2*charged)
	}
}

// Redis stopped under load: limits count here, nothing is refused because of it, a metric counts the
// fallbacks, and Redis is used again after the restart.
func TestRedisStoppedUnderLoadWithTheDatabase(t *testing.T) {
	outageAllowed(t)
	redisURL := os.Getenv("TRACER_REDIS_URL")
	if redisURL == "" {
		t.Skip("TRACER_REDIS_URL not set")
	}
	url, _ := pgSchema(t)
	up := fakeUpstream(t, 0, 2)
	g := start(t, up.URL, func(c *config.Config) {
		withStoreNamed(url, "gw-redis")(c)
		c.Store.RedisEnv, c.Store.RedisURL = "R", redisURL
	})
	adm := adminAPI(t, g.admin)
	adm("POST", "/admin/accounts", `{"name":"free"}`)
	_, v := adm("POST", "/admin/keys", `{"account_id":1,"limits":{"rpm":100000,"concurrency":50}}`)
	key, _ := v["key"].(string)
	waitStatus(t, g.public, key, 200, 3*time.Second)
	stop := make(chan struct{})
	counts, wait := load(g.public, key, 4, stop)
	time.Sleep(time.Second)
	docker(t, "stop", "tracer-redis")
	t.Cleanup(func() { exec.Command("docker", "start", "tracer-redis").Run() })
	time.Sleep(5 * time.Second)
	docker(t, "start", "tracer-redis")
	time.Sleep(5 * time.Second)
	close(stop)
	wait()
	c := counts()
	fallbacks, _ := strconv.Atoi(metric(t, g.ops, "tracer_budget_shared_fallback_total"))
	t.Logf("statuses %v, fallbacks %d", c, fallbacks)
	for code, n := range c {
		if code != 200 && n > 0 {
			t.Errorf("%d requests answered %d while Redis was down: limits must fall back, not refuse", n, code)
		}
	}
	if fallbacks == 0 {
		t.Error("no fallback counted")
	}
	// BUG-66: wait past SharedDown (1 s) so the next request must ask Redis, then confirm fallbacks do not rise.
	time.Sleep(1500 * time.Millisecond)
	fbBefore, _ := strconv.Atoi(metric(t, g.ops, "tracer_budget_shared_fallback_total"))
	var after atomic.Int64
	for range 20 {
		if callWhole(g.public, key, []byte(streamBody())) == 200 {
			after.Add(1)
		}
	}
	if after.Load() != 20 {
		t.Errorf("after the restart %d of 20 answered", after.Load())
	}
	fbAfter, _ := strconv.Atoi(metric(t, g.ops, "tracer_budget_shared_fallback_total"))
	if fbAfter != fbBefore {
		t.Errorf("fallbacks rose after Redis restarted (%d -> %d): Redis is not being used again", fbBefore, fbAfter)
	}
}

// pgSchemaConn opens a new connection to the test's schema (after a server restart).
func pgSchemaConn(t *testing.T, url string) (*pgx.Conn, error) {
	t.Helper()
	var db *pgx.Conn
	var err error
	for range 50 {
		if db, err = pgx.Connect(context.Background(), url); err == nil {
			t.Cleanup(func() { db.Close(context.Background()) })
			return db, nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal(err)
	return nil, err
}

// callWhole is call that reads the whole answer, so the gateway sees the upstream's exact usage (a client that
// leaves early is settled from an estimate, D-43).
func callWhole(addr, key string, body []byte) int {
	req, _ := http.NewRequest("POST", "http://"+addr+"/v1/chat/completions", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}
