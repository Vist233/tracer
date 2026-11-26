package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Vist233/tracer/internal/config"
)

// Money end to end (D-62): real gateways in front of a fake upstream, sharing one PostgreSQL schema.

func withStoreNamed(url, instance string) func(*config.Config) {
	return func(c *config.Config) {
		withStore(url)(c)
		c.Store.Instance = instance
	}
}

func adminAPI(t *testing.T, addr string) func(method, path, body string) (int, map[string]any) {
	return func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v map[string]any
		json.NewDecoder(resp.Body).Decode(&v)
		return resp.StatusCode, v
	}
}

// paidAccount makes an account with balance µ$, a price of 1 µ$ per output token with an output cap of 2 (the
// fake upstream writes 2 tokens, so a request's worst case equals its cost) and a key. It returns the key.
func paidAccount(t *testing.T, addr string, balance int64) string {
	t.Helper()
	adm := adminAPI(t, addr)
	if code, v := adm("POST", "/admin/accounts", `{"name":"payer"}`); code != 201 {
		t.Fatalf("account: %d %v", code, v)
	}
	if code, v := adm("POST", "/admin/accounts/1/credit", fmt.Sprintf(`{"amount_micro_usd":%d}`, balance)); code != 200 {
		t.Fatalf("credit: %d %v", code, v)
	}
	if code, v := adm("POST", "/admin/prices", `{"model":"qwen3.6","input":0,"cached":0,"output":1000000,"max_output":2}`); code != 201 {
		t.Fatalf("price: %d %v", code, v)
	}
	code, v := adm("POST", "/admin/keys", `{"account_id":1,"name":"payer"}`)
	key, _ := v["key"].(string)
	if code != 201 || key == "" {
		t.Fatalf("key: %d %v", code, v)
	}
	return key
}

// totals reads balance, held and the sums that must equal them.
func totals(t *testing.T, db *pgx.Conn) (balance, held, entries, leases int64) {
	t.Helper()
	err := db.QueryRow(context.Background(), `SELECT a.balance, a.held,
  (SELECT coalesce(sum(amount),0)::bigint FROM entries WHERE account_id = a.id),
  (SELECT coalesce(sum(amount),0)::bigint FROM leases WHERE account_id = a.id)
FROM accounts a WHERE a.id = 1`).Scan(&balance, &held, &entries, &leases)
	if err != nil {
		t.Fatal(err)
	}
	if balance != entries || held != leases {
		t.Fatalf("equations broken: balance %d entries %d held %d leases %d", balance, entries, held, leases)
	}
	return
}

// paid sends one request, retrying while the answer is "retry" (503: money held by the other gateway, given
// back within a second), and returns the final status. Reads the whole answer so the gateway sees the
// upstream's exact usage instead of settling early on client disconnect (D-43).
func paid(addr, key string) int {
	deadline := time.Now().Add(5 * time.Second)
	for {
		code := callWhole(addr, key, []byte(streamBody()))
		// 0: the test machine ran out of local sockets for a moment (earlier tests open thousands)
		if (code != http.StatusServiceUnavailable && code != 0) || time.Now().After(deadline) {
			return code
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Money for exactly 100 requests, two gateways, 300 requests sent at once to both: exactly 100 answered, the
// rest refused with 402, the balance ends at 0 and the three equations hold.
func TestMoneySharedByTwoGatewaysWithTheDatabase(t *testing.T) {
	url, db := pgSchema(t)
	up := fakeUpstream(t, 0, 2)
	a := start(t, up.URL, withStoreNamed(url, "gw-a"))
	key := paidAccount(t, a.admin, 200)
	b := start(t, up.URL, withStoreNamed(url, "gw-b")) // loads the key at start
	time.Sleep(1200 * time.Millisecond)                // a's next key reload
	var ok, refused, other atomic.Int64
	var wg sync.WaitGroup
	for i := range 300 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			g := a
			if i%2 == 1 {
				g = b
			}
			switch code := paid(g.public, key); code {
			case 200:
				ok.Add(1)
			case 402:
				refused.Add(1)
			default:
				other.Add(1)
				t.Logf("status %d", code)
			}
		}()
	}
	wg.Wait()
	time.Sleep(1500 * time.Millisecond) // the last flush
	balance, held, _, _ := totals(t, db)
	if ok.Load() != 100 || balance != 0 {
		t.Fatalf("answered %d, refused %d, other %d, balance %d (held %d): money for exactly 100", ok.Load(), refused.Load(), other.Load(), balance, held)
	}
	a.stop()
	b.stop()
	if _, held, _, _ := totals(t, db); held != 0 {
		t.Fatalf("held %d after both stopped: leases were not given back", held)
	}
}

// kill -9: a gateway dies holding a lease without flushing; within a minute (plus a beat) another gateway gives
// its lease back, and the three equations hold throughout. Real processes; about 80 s, so only in release.
func TestKillNineWithTheDatabase(t *testing.T) {
	if os.Getenv("TRACER_SLOW") == "" {
		t.Skip("slow (about 80 s): TRACER_SLOW=1, in make release")
	}
	url, db := pgSchema(t)
	up := fakeUpstream(t, 0, 2)
	bin := filepath.Join(t.TempDir(), "gateway")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	run := func(instance string) (*exec.Cmd, string, string) {
		cfg := config.Default()
		cfg.Listen = config.Listen{Public: "127.0.0.1:0", Admin: "127.0.0.1:0", Ops: "127.0.0.1:0"}
		cfg.Channels = []config.Channel{{ID: "fake", BaseURL: up.URL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"qwen3.6": "qwen3.6"}}}
		cfg.Routing = map[string][]string{"qwen3.6": {"fake"}}
		cfg.Store = config.Store{PostgresEnv: "TRACER_PG_URL", Instance: instance, AdminEnv: "TRACER_ADMIN"}
		cfg.Timeouts.KeyReload = config.D(time.Second)
		cfg.RequestLog.Dir = t.TempDir()
		js, _ := json.Marshal(cfg)
		path := filepath.Join(t.TempDir(), "cfg.json")
		os.WriteFile(path, js, 0o600)
		// Fixed ports for this test: the binary has no way to report them.
		pub, adm := freePort(t), freePort(t)
		js = []byte(strings.Replace(strings.Replace(string(js), `"public":"127.0.0.1:0"`, `"public":"`+pub+`"`, 1), `"admin":"127.0.0.1:0"`, `"admin":"`+adm+`"`, 1))
		os.WriteFile(path, js, 0o600)
		cmd := exec.Command(bin, "-config", path)
		cmd.Env = append(os.Environ(), "TRACER_PG_URL="+url, "TRACER_ADMIN="+adminToken)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
		for i := 0; i < 100; i++ {
			if resp, err := http.Get("http://" + pub + "/v1/models"); err == nil {
				resp.Body.Close()
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		return cmd, pub, adm
	}
	cmdA, pubA, admA := run("gw-a")
	key := paidAccount(t, admA, 10_000_000)                                            // $10: a's block is a quarter, $2.5 (D-64)
	for t1 := time.Now(); paid(pubA, key) != 200; time.Sleep(200 * time.Millisecond) { // the next key reload
		if time.Since(t1) > 7*time.Second {
			t.Fatal("the key never worked on a")
		}
	}
	for range 10 {
		if code := paid(pubA, key); code != 200 {
			t.Fatalf("status %d", code)
		}
	}
	_, held, _, _ := totals(t, db)
	if held == 0 {
		t.Fatal("a holds nothing")
	}
	cmdA.Process.Signal(syscall.SIGKILL) // no flush, no give-back
	cmdA.Wait()
	_, pubB, _ := run("gw-b")
	// a took a quarter of the money as its block (D-64), so b serves at once from the rest; a's block stays
	// nobody's until a is declared dead (1 min of silence, R-b), then it is given back.
	if code := paid(pubB, key); code != 200 {
		t.Fatalf("b: status %d with three quarters of the money free", code)
	}
	t0 := time.Now()
	for {
		var aLeases int64
		db.QueryRow(context.Background(), `SELECT coalesce(sum(amount),0)::bigint FROM leases WHERE instance = 'gw-a'`).Scan(&aLeases)
		totals(t, db) // the equations hold at every moment
		if aLeases == 0 {
			t.Logf("a's lease given back %v after the kill", time.Since(t0).Round(time.Second))
			break
		}
		if time.Since(t0) > 100*time.Second {
			t.Fatalf("a's lease %d still held after 100 s", aLeases)
		}
		time.Sleep(time.Second)
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := netListen()
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

func netListen() (interface {
	Addr() net.Addr
	Close() error
}, error) {
	return net.Listen("tcp", "127.0.0.1:0")
}

// What the budget costs a request, end to end on this machine (E1's question with budget on and off): a gateway
// without a store and one with keys, limits and money, the same instant upstream, requests sent one at a time,
// alternating, so drift hits both alike.
func TestBudgetLatencyWithTheDatabase(t *testing.T) {
	url, _ := pgSchema(t)
	up := fakeUpstream(t, 0, 2)
	off := start(t, up.URL, nil)
	on := start(t, up.URL, withStore(url))
	adm := adminAPI(t, on.admin)
	adm("POST", "/admin/accounts", `{"name":"bench"}`)
	adm("POST", "/admin/accounts/1/credit", `{"amount_micro_usd":1000000000}`)
	adm("POST", "/admin/prices", `{"model":"qwen3.6","input":1000000,"cached":100000,"output":2000000,"max_output":100}`)
	_, v := adm("POST", "/admin/keys", `{"account_id":1,"limits":{"rpm":100000000,"tpm":100000000000}}`)
	key := v["key"].(string)
	for t1 := time.Now(); paid(on.public, key) != 200; time.Sleep(100 * time.Millisecond) {
		if time.Since(t1) > 5*time.Second {
			t.Fatal("key never worked")
		}
	}
	const n = 2000
	var dOff, dOn []time.Duration
	body := []byte(streamBody())
	for i := range 2 * n {
		addr, k, d := off.public, "", &dOff
		if i%2 == 1 {
			addr, k, d = on.public, key, &dOn
		}
		t1 := time.Now()
		if code := callWhole(addr, k, body); code != 200 {
			t.Fatalf("status %d", code)
		}
		*d = append(*d, time.Since(t1))
	}
	q := func(ds []time.Duration, p float64) time.Duration {
		s := append([]time.Duration(nil), ds...)
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		return s[int(p*float64(len(s)-1))]
	}
	t.Logf("budget off: p50 %v p90 %v; budget on (keys, limits, money): p50 %v p90 %v; difference p50 %v",
		q(dOff, .5), q(dOff, .9), q(dOn, .5), q(dOn, .9), q(dOn, .5)-q(dOff, .5))
	if diff := q(dOn, .5) - q(dOff, .5); diff > 200*time.Microsecond {
		t.Errorf("the budget adds %v at the median (target 0.05 ms, alarm at 0.2 ms)", diff)
	}
}

// BUG-63: a request still open when the drain deadline passes settles after the budget's last flush, so its
// charge was never written. The budget now stops only after every request has ended (bounded wait).
func TestBUG63ARequestCutByTheDrainIsChargedWithTheDatabase(t *testing.T) {
	url, db := pgSchema(t)
	gate := make(chan struct{}) // never opened: the stream stays open past the drain deadline
	up := gatedUpstream(t, 0, 2, gate)
	g := start(t, up.URL, withStore(url))
	adm := adminAPI(t, g.admin)
	adm("POST", "/admin/accounts", `{"name":"slow"}`)
	adm("POST", "/admin/accounts/1/credit", `{"amount_micro_usd":1000000}`)
	adm("POST", "/admin/prices", `{"model":"qwen3.6","input":1000000,"cached":0,"output":1000000,"max_output":10}`)
	_, v := adm("POST", "/admin/keys", `{"account_id":1}`)
	key := v["key"].(string)
	for t1 := time.Now(); call(g.public, key, []byte(streamBody())) != 200; time.Sleep(100 * time.Millisecond) { // the gate holds: 200 + headers; do not read body
		if time.Since(t1) > 7*time.Second {
			t.Fatal("key never worked")
		}
	}
	db.Exec(context.Background(), `DELETE FROM entries WHERE kind = 'charge'`) // only the cut request counts below
	db.Exec(context.Background(), `UPDATE accounts SET balance = 1000000`)
	go func() {
		req, _ := http.NewRequest("POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(streamBody()))
		req.Header.Set("Authorization", "Bearer "+key)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	time.Sleep(300 * time.Millisecond)
	g.stop() // drain 2 s, then the open stream is cancelled
	var n int
	db.QueryRow(context.Background(), `SELECT count(*) FROM entries WHERE kind = 'charge'`).Scan(&n)
	if n == 0 {
		t.Fatal("the request cut by the drain was never charged")
	}
}

// BUG-67: when start-up failed after the budget's loop began, the loop was never stopped.
func TestBUG67AFailedStartStopsTheBudgetWithTheDatabase(t *testing.T) {
	url, _ := pgSchema(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	cfg := config.Default()
	cfg.Listen = config.Listen{Public: busy.Addr().String(), Admin: "127.0.0.1:0", Ops: "127.0.0.1:0"}
	cfg.Channels = []config.Channel{{ID: "fake", BaseURL: "http://127.0.0.1:1", Profile: json.RawMessage(`"openai"`), Models: map[string]string{"qwen3.6": "qwen3.6"}}}
	cfg.Routing = map[string][]string{"qwen3.6": {"fake"}}
	cfg.RequestLog.Dir = t.TempDir()
	withStore(url)(&cfg)
	cfg.Derive()
	if err := run(context.Background(), cfg, slog.New(slog.DiscardHandler), nil, nil); err == nil {
		t.Fatal("started on a busy port")
	}
	time.Sleep(100 * time.Millisecond)
	buf := make([]byte, 1<<20)
	if s := string(buf[:runtime.Stack(buf, true)]); strings.Contains(s, "budget.(*Budget).Run") {
		t.Fatal("the budget's loop still runs after a failed start")
	}
}
