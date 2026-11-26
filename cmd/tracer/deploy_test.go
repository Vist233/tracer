//go:build deploy

package main

// The local deployment test (D-61), run by scripts/deploy-test.sh against deploy/compose.yaml: two gateway
// containers sharing PostgreSQL and Redis in front of mockllm. Run in source order; each test leaves the
// composition running.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	deployGW1 = "127.0.0.1:28080"
	deployGW2 = "127.0.0.1:28180"
	deployPG  = "postgres://postgres@127.0.0.1:25432/tracer?sslmode=disable"
)

var deployKey string

// ctl runs tracerctl inside a gateway container's network namespace, where its admin listener is.
func ctl(t *testing.T, gw string, args ...string) string {
	t.Helper()
	cmd := append([]string{"run", "--rm", "--network", "container:tracer-deploy-" + gw + "-1",
		"-e", "TRACER_ADMIN_TOKEN=deploy-admin-token-0123456789-0123456789", "tracer-deploy-bin", "/tracerctl"}, args...)
	out, err := exec.Command("docker", cmd...).CombinedOutput()
	if err != nil {
		t.Fatalf("tracerctl %v: %v %s", args, err, out)
	}
	return string(out)
}

func deployDB(t *testing.T) *pgx.Conn {
	t.Helper()
	var db *pgx.Conn
	var err error
	for range 100 {
		if db, err = pgx.Connect(context.Background(), deployPG); err == nil {
			t.Cleanup(func() { db.Close(context.Background()) })
			return db
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal(err)
	return nil
}

// ask sends one request and reads the whole answer.
func ask(addr, key string) int {
	req, _ := http.NewRequest("POST", "http://"+addr+"/v1/chat/completions", bytes.NewReader([]byte(streamBody())))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func waitUp(t *testing.T, addr string) {
	t.Helper()
	for t1 := time.Now(); ; time.Sleep(200 * time.Millisecond) {
		if resp, err := http.Get("http://" + addr + "/v1/models"); err == nil {
			resp.Body.Close()
			return // 401 without a key: it is up
		}
		if time.Since(t1) > 30*time.Second {
			t.Fatalf("%s did not come up", addr)
		}
	}
}

// Money for exactly 100 requests through two containers: exactly 100 answered, balance 0.
func TestDeployMoneyForAHundred(t *testing.T) {
	waitUp(t, deployGW1)
	waitUp(t, deployGW2)
	ctl(t, "gw1", "account", "add", "payer")
	ctl(t, "gw1", "account", "credit", "1", "200", "-id", "deploy-1")
	ctl(t, "gw1", "price", "add", "qwen3.6", "0", "0", "1000000", "2")
	out := ctl(t, "gw1", "key", "add", "1", "payer")
	deployKey = regexp.MustCompile(`sk-[A-Za-z0-9_-]{43}`).FindString(out)
	if deployKey == "" {
		t.Fatalf("no key in %q", out)
	}
	for _, gw := range []string{deployGW1, deployGW2} {
		for t1 := time.Now(); ; time.Sleep(200 * time.Millisecond) {
			req, _ := http.NewRequest("GET", "http://"+gw+"/v1/models", nil)
			req.Header.Set("Authorization", "Bearer "+deployKey)
			resp, err := http.DefaultClient.Do(req)
			if err == nil && resp.StatusCode == 200 {
				resp.Body.Close()
				break
			}
			if time.Since(t1) > 15*time.Second { // keys are read every 5 s
				t.Fatal("key not loaded")
			}
		}
	}
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	for i := range 300 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gw := deployGW1
			if i%2 == 1 {
				gw = deployGW2
			}
			code := 0
			for t1 := time.Now(); time.Since(t1) < 8*time.Second; time.Sleep(100 * time.Millisecond) {
				if code = ask(gw, deployKey); code != 503 && code != 0 {
					break
				}
			}
			mu.Lock()
			codes[code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	time.Sleep(2 * time.Second)
	db := deployDB(t)
	var balance, held, entries, leases int64
	db.QueryRow(context.Background(), `SELECT balance, held, (SELECT coalesce(sum(amount),0)::bigint FROM entries WHERE account_id = 1),
  (SELECT coalesce(sum(amount),0)::bigint FROM leases WHERE account_id = 1) FROM accounts WHERE id = 1`).Scan(&balance, &held, &entries, &leases)
	t.Logf("statuses %v; balance %d held %d", codes, balance, held)
	if codes[200] != 100 || balance != 0 || balance != entries || held != leases {
		t.Fatalf("answered %d, balance %d (entries %d), held %d (leases %d)", codes[200], balance, entries, held, leases)
	}
	ctl(t, "gw1", "account", "credit", "1", "100000000", "-id", "deploy-2") // $100 for the next tests
}

// kill -9 of a gateway container: the other serves at once, the dead one's lease returns within ~70 s.
func TestDeployKillNine(t *testing.T) {
	for range 20 {
		if code := ask(deployGW1, deployKey); code != 200 {
			t.Fatalf("gw1: %d", code)
		}
	}
	if out, err := exec.Command("docker", "kill", "-s", "KILL", "tracer-deploy-gw1-1").CombinedOutput(); err != nil {
		t.Fatalf("kill: %v %s", err, out)
	}
	if code := ask(deployGW2, deployKey); code != 200 {
		t.Fatalf("gw2 after the kill: %d", code)
	}
	db := deployDB(t)
	t0 := time.Now()
	for {
		var lease int64
		db.QueryRow(context.Background(), `SELECT coalesce(sum(amount),0)::bigint FROM leases WHERE instance = 'gw1'`).Scan(&lease)
		if lease == 0 {
			t.Logf("gw1's lease given back %v after the kill", time.Since(t0).Round(time.Second))
			break
		}
		if time.Since(t0) > 100*time.Second {
			t.Fatalf("gw1 still holds %d", lease)
		}
		time.Sleep(time.Second)
	}
	if out, err := exec.Command("docker", "start", "tracer-deploy-gw1-1").CombinedOutput(); err != nil {
		t.Fatalf("start: %v %s", err, out)
	}
	waitUp(t, deployGW1)
}

// PostgreSQL restarted and Redis stopped under load: every answered request is charged exactly once, and
// nothing is refused because of Redis.
func TestDeployStoresUnderLoad(t *testing.T) {
	db := deployDB(t)
	var before int64
	db.QueryRow(context.Background(), `SELECT count(*) FROM entries WHERE kind = 'charge'`).Scan(&before)
	db.Close(context.Background())
	stop := make(chan struct{})
	var mu sync.Mutex
	codes := map[int]int{}
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			gw := deployGW1
			if i%2 == 1 {
				gw = deployGW2
			}
			for {
				select {
				case <-stop:
					return
				default:
				}
				c := ask(gw, deployKey)
				mu.Lock()
				codes[c]++
				mu.Unlock()
				time.Sleep(20 * time.Millisecond)
			}
		}()
	}
	step := func(args ...string) {
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("docker %v: %v %s", args, err, out)
		}
	}
	time.Sleep(2 * time.Second)
	step("stop", "tracer-deploy-redis-1")
	time.Sleep(5 * time.Second)
	step("start", "tracer-deploy-redis-1")
	step("restart", "tracer-deploy-pg-1") // a short outage: the leases cover it
	time.Sleep(12 * time.Second)
	close(stop)
	wg.Wait()
	time.Sleep(3 * time.Second)
	db = deployDB(t)
	var after, balance, entries int64
	db.QueryRow(context.Background(), `SELECT count(*) FROM entries WHERE kind = 'charge'`).Scan(&after)
	db.QueryRow(context.Background(), `SELECT balance, (SELECT coalesce(sum(amount),0)::bigint FROM entries WHERE account_id = 1) FROM accounts WHERE id = 1`).Scan(&balance, &entries)
	t.Logf("statuses %v; charges %d", codes, after-before)
	if int(after-before) != codes[200] {
		t.Errorf("%d answered, %d charged", codes[200], after-before)
	}
	if balance != entries {
		t.Errorf("balance %d, entries %d", balance, entries)
	}
	var bad []string
	for c, n := range codes {
		if c != 200 && c != 503 {
			bad = append(bad, fmt.Sprintf("%d×%d", n, c))
		}
	}
	if len(bad) > 0 {
		t.Errorf("unexpected answers: %s", strings.Join(bad, ", "))
	}
}
