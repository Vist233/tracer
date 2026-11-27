//go:build stress

package main

// TestStressDMoney: money and limits under load, with real processes (scripts/stress.sh money|money-race). Two
// gateways share one PostgreSQL schema and Redis; paying clients on three keys (one account that runs out, one
// with limits) send a chaos of whole streams, streams left early, non-streams and cancels to both; one gateway is
// restarted in the middle (a rolling restart under load). Every answer is checked, then the database:
//
//	the equations   balance = Σ entries, held = Σ leases, for every account, and nothing held after both stop
//	never below 0   no account's balance goes negative (no process was declared dead)
//	once            every answered request is charged at most once, and every whole stream at least once
//
// It also prints where the time went (the gateway's per-stage timers) and what the budget did, so a bottleneck
// shows by name.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/journal"
)

type moneyGW struct {
	cmd              *exec.Cmd
	pub, adm, ops    string
	log              string
	instance, config string
	env              []string
}

func (g *moneyGW) start(t *testing.T, bin string) {
	t.Helper()
	f, err := os.OpenFile(g.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	g.cmd = exec.Command(bin, "-config", g.config)
	g.cmd.Env = append(append(os.Environ(), g.env...), "GORACE=halt_on_error=1")
	g.cmd.Stdout, g.cmd.Stderr = f, f
	if err := g.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	for i := 0; ; i++ {
		if resp, err := http.Get("http://" + g.ops + "/healthz"); err == nil {
			resp.Body.Close()
			return
		}
		if i > 200 {
			t.Fatalf("%s did not start; see %s", g.instance, g.log)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// stop ends the gateway gracefully and returns its exit error (nil: exit 0).
func (g *moneyGW) stop() error {
	g.cmd.Process.Signal(syscall.SIGTERM)
	return g.cmd.Wait()
}

func envDuration(name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(name)); err == nil {
		return d
	}
	return def
}

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil {
		return n
	}
	return def
}

func TestStressDMoney(t *testing.T) {
	bin := os.Getenv("TRACER_STRESS_BIN")
	if bin == "" || stDirect == "" {
		t.Skip("run by scripts/stress.sh money")
	}
	redisURL := os.Getenv("TRACER_REDIS_URL")
	if redisURL == "" {
		t.Skip("TRACER_REDIS_URL not set")
	}
	url, db := pgSchema(t)
	clients := envInt("TRACER_STRESS_CLIENTS", 200)
	dur := envDuration("TRACER_STRESS_DURATION", 60*time.Second)
	dir := t.TempDir()

	gws := make([]*moneyGW, 2)
	for i := range gws {
		g := &moneyGW{instance: fmt.Sprintf("gw%d", i+1), log: filepath.Join(os.Getenv("TRACER_STRESS_LOGS"), fmt.Sprintf("gw%d.log", i+1))}
		g.pub, g.adm, g.ops = freePort(t), freePort(t), freePort(t)
		cfg := config.Default()
		cfg.Listen = config.Listen{Public: g.pub, Admin: g.adm, Ops: g.ops}
		cfg.Channels = []config.Channel{{ID: "mock", BaseURL: "http://" + stDirect, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"qwen3.6": "qwen3.6"}}}
		cfg.Routing = map[string][]string{"qwen3.6": {"mock"}}
		cfg.Store = config.Store{PostgresEnv: "TRACER_PG_URL", RedisEnv: "TRACER_REDIS_URL", Instance: g.instance, AdminEnv: "TRACER_ADMIN"}
		cfg.Timeouts.KeyReload = config.D(time.Second)
		cfg.Limits.MaxOpenRequests = 20_000
		cfg.RequestLog.Dir = filepath.Join(dir, g.instance)
		cfg.Journal.Dir = filepath.Join(dir, "journal") // both gateways, and gw2's two boots, share it
		js, _ := json.Marshal(cfg)
		g.config = filepath.Join(dir, g.instance+".json")
		if err := os.WriteFile(g.config, js, 0o600); err != nil {
			t.Fatal(err)
		}
		g.env = []string{"TRACER_PG_URL=" + url, "TRACER_REDIS_URL=" + redisURL, "TRACER_ADMIN=" + adminToken, "TRACER_JOURNAL_KEY=" + stressJournalKey}
		g.start(t, bin)
		gws[i] = g
	}
	t.Cleanup(func() {
		for _, g := range gws {
			if g.cmd.ProcessState == nil {
				g.cmd.Process.Kill()
				g.cmd.Wait()
			}
		}
	})

	// Accounts: 1 runs out (money for about 600 requests at most), 2 has plenty; key 3 on account 2 has limits.
	adm := adminAPI(t, gws[0].adm)
	want := func(code int) func(int, map[string]any) map[string]any {
		return func(got int, v map[string]any) map[string]any {
			t.Helper()
			if got != code {
				t.Fatalf("admin: %d %v", got, v)
			}
			return v
		}
	}
	want(201)(adm("POST", "/admin/accounts", `{"name":"small"}`))
	want(201)(adm("POST", "/admin/accounts", `{"name":"big"}`))
	want(200)(adm("POST", "/admin/accounts/1/credit", `{"amount_micro_usd":6000}`))
	want(200)(adm("POST", "/admin/accounts/2/credit", `{"amount_micro_usd":1000000000}`))
	want(201)(adm("POST", "/admin/prices", `{"model":"qwen3.6","input":1000,"cached":100,"output":1000000,"max_output":20}`))
	keys := []string{
		want(201)(adm("POST", "/admin/keys", `{"account_id":1,"name":"small"}`))["key"].(string),
		want(201)(adm("POST", "/admin/keys", `{"account_id":2,"name":"big"}`))["key"].(string),
		want(201)(adm("POST", "/admin/keys", `{"account_id":2,"name":"limited","limits":{"rpm":1200,"tpm":60000,"concurrency":8}}`))["key"].(string),
	}
	var waits int64 // requests sent while the keys load: the journal records them too
	for _, g := range gws {
		for _, k := range keys {
			for t0 := time.Now(); ; time.Sleep(5 * time.Millisecond) {
				waits++
				if call(g.pub, k, []byte(streamBody())) == 200 {
					break
				}
				if time.Since(t0) > 10*time.Second {
					t.Fatalf("key not served by %s after 10 s", g.instance)
				}
			}
		}
	}
	initial := map[int64]int64{}
	rows, _ := db.Query(context.Background(), `SELECT id, balance FROM accounts`)
	for rows.Next() {
		var id, b int64
		rows.Scan(&id, &b)
		initial[id] = b
	}
	rows.Close()

	// The load.
	type tally struct {
		mu       sync.Mutex
		statuses map[string]int // key/kind/status
		whole    int64          // whole streams (usage and [DONE] seen) per priced key
		lat      []time.Duration
	}
	var tl = tally{statuses: map[string]int{}}
	var bad atomic.Int64
	var sent atomic.Int64
	var restarting atomic.Bool // gw2 is out of rotation, as a load balancer drains it first
	c := stClient()
	stopAt := time.Now().Add(dur)
	var wg sync.WaitGroup
	for i := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rnd := rand.New(rand.NewPCG(uint64(i), 7))
			for time.Now().Before(stopAt) {
				k := rnd.IntN(len(keys))
				g := gws[rnd.IntN(len(gws))]
				if restarting.Load() {
					g = gws[0]
				}
				out := 1 + rnd.IntN(20)
				kind, status, whole, d := moneyCall(c, g.pub, keys[k], out, rnd)
				sent.Add(1)
				ok := status == 200 || status == 503 || status == 0 && kind == "cancel" ||
					status == 402 && k == 0 || status == 429 && k == 2
				if !ok {
					bad.Add(1)
				}
				tl.mu.Lock()
				tl.statuses[fmt.Sprintf("k%d/%s/%d", k, kind, status)]++
				if whole {
					tl.whole++
					tl.lat = append(tl.lat, d)
				}
				tl.mu.Unlock()
			}
		}()
	}
	// A rolling restart of gw2 in the middle: it drains, gives its leases back and comes back with a new boot.
	time.Sleep(dur / 2)
	restarting.Store(true)
	time.Sleep(100 * time.Millisecond) // requests already sent to gw2 are still open: it drains them
	if err := gws[1].stop(); err != nil {
		t.Errorf("gw2 did not stop cleanly under load: %v", err)
	}
	gws[1].start(t, bin)
	restarting.Store(false)
	wg.Wait()

	// Where the time went, before stopping.
	for _, g := range gws {
		t.Logf("%s: %s", g.instance, moneyMetrics(t, g.ops))
	}
	time.Sleep(2 * time.Second) // the last flush
	var journalDropped float64
	for _, g := range gws {
		journalDropped += metricValue(t, g.ops, "tracer_journal_dropped_total")
	}
	for _, g := range gws {
		if err := g.stop(); err != nil {
			t.Errorf("%s exit: %v", g.instance, err)
		}
	}
	for _, g := range gws {
		b, _ := os.ReadFile(g.log)
		if n := strings.Count(string(b), "DATA RACE"); n > 0 {
			t.Errorf("%s: %d data races (see %s)", g.instance, n, g.log)
		}
		if strings.Contains(string(b), "panic") {
			t.Errorf("%s: a panic (see %s)", g.instance, g.log)
		}
	}

	// The database.
	var charges, attempts int64
	db.QueryRow(context.Background(), `SELECT count(*) FROM entries WHERE kind = 'charge'`).Scan(&charges)
	db.QueryRow(context.Background(), `SELECT count(DISTINCT request_id) FROM attempts`).Scan(&attempts)
	rows, err := db.Query(context.Background(), `SELECT a.id, a.balance, a.held,
  (SELECT coalesce(sum(amount),0)::bigint FROM entries WHERE account_id = a.id),
  (SELECT coalesce(sum(amount),0)::bigint FROM leases WHERE account_id = a.id) FROM accounts a ORDER BY a.id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id, balance, held, entries, leases int64
		rows.Scan(&id, &balance, &held, &entries, &leases)
		t.Logf("account %d: balance %d of %d, held %d", id, balance, initial[id], held)
		if balance != entries || held != leases {
			t.Errorf("account %d: equations broken: balance %d entries %d held %d leases %d", id, balance, entries, held, leases)
		}
		if balance < 0 {
			t.Errorf("account %d: balance %d below zero", id, balance)
		}
		if held != 0 {
			t.Errorf("account %d: %d still held after both gateways stopped", id, held)
		}
	}
	rows.Close()
	var answered int64
	tl.mu.Lock()
	var lines []string
	for k, n := range tl.statuses {
		lines = append(lines, fmt.Sprintf("%s:%d", k, n))
		if strings.HasSuffix(k, "/200") {
			answered += int64(n)
		}
	}
	sort.Strings(lines)
	sort.Slice(tl.lat, func(i, j int) bool { return tl.lat[i] < tl.lat[j] })
	q := func(p float64) time.Duration {
		if len(tl.lat) == 0 {
			return 0
		}
		return tl.lat[int(p*float64(len(tl.lat)-1))]
	}
	t.Logf("%d requests in %v (%.0f/s) from %d clients; whole streams %d, p50 %v p99 %v; charges %d; outcomes %s",
		sent.Load(), dur, float64(sent.Load())/dur.Seconds(), clients, tl.whole, q(.5), q(.99), charges, strings.Join(lines, " "))
	if charges < tl.whole {
		t.Errorf("%d whole streams but only %d charges", tl.whole, charges)
	}
	if charges > answered+int64(tl.statuses["k0/cancel/0"]+tl.statuses["k1/cancel/0"]+tl.statuses["k2/cancel/0"]) {
		t.Errorf("%d charges for %d answered (+ cancels): a request charged twice?", charges, answered)
	}
	tl.mu.Unlock()
	if bad.Load() > 0 {
		t.Errorf("%d unexpected answers", bad.Load())
	}

	// The journal under load, two processes and a restart in one directory: every answer part has its request
	// part, no id twice; between the answered and the sent; no prompt on disk.
	key, _ := hex.DecodeString(stressJournalKey)
	segs, _ := filepath.Glob(filepath.Join(dir, "journal", "*.seg"))
	reqs, answers := map[string]int{}, map[string]int{}
	lineOf := map[string]json.RawMessage{}
	for _, name := range segs {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), secretPrompt) {
			t.Errorf("%s: a prompt in plaintext", filepath.Base(name))
		}
		if _, err := journal.Read(bytes.NewReader(b), key, func(rec []byte) error {
			var v struct {
				Type, ID string
				Line     json.RawMessage
			}
			json.Unmarshal(rec, &v)
			if v.Type == "request" {
				reqs[v.ID]++
			} else {
				answers[v.ID]++
				lineOf[v.ID] = v.Line
			}
			return nil
		}); err != nil {
			t.Errorf("%s: %v", filepath.Base(name), err)
		}
	}
	// A wrong key is refused before the body is read (nothing to record but the answer): the 401s of
	// waitStatus while the keys load. Every other answer part has exactly one request part.
	twice, noBody, paired := 0, 0, 0
	for id, n := range answers {
		var l struct {
			Status    int    `json:"status"`
			ErrorCode string `json:"error_code"`
		}
		json.Unmarshal(lineOf[id], &l)
		switch {
		case n == 1 && reqs[id] == 0 && l.Status == 401:
			noBody++
		case n != 1 || reqs[id] != 1:
			twice++
			t.Logf("journal: id %s with %d answer and %d request parts, status %d %s", id, n, reqs[id], l.Status, l.ErrorCode)
		default:
			paired++
		}
	}
	for id := range reqs {
		if answers[id] == 0 {
			twice++
		}
	}
	t.Logf("journal: %d segments, %d pairs, %d refused keys without a body, %d unpaired or twice, %d dropped", len(segs), paired, noBody, twice, int(journalDropped))
	if journalDropped == 0 && (twice > 0 || int64(paired) < answered || int64(paired+noBody) > sent.Load()+waits) {
		t.Errorf("journal: %d pairs and %d without a body (%d unpaired or twice) for %d answered of %d sent (+%d while keys loaded)", paired, noBody, twice, answered, sent.Load(), waits)
	}
}

const stressJournalKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func metricValue(t *testing.T, ops, name string) float64 {
	v, _ := strconv.ParseFloat(metric(t, ops, name), 64)
	return v
}

// moneyCall sends one request of a random kind and says whether it was a whole stream (usage and [DONE] seen).
func moneyCall(c *http.Client, addr, key string, out int, rnd *rand.Rand) (kind string, status int, whole bool, d time.Duration) {
	body := func(stream bool) string { return stBody(stream, 1+rnd.IntN(400), out, true) }
	do := func(ctx context.Context, b string) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+addr+"/v1/chat/completions", strings.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		return c.Do(req)
	}
	start := time.Now()
	switch x := rnd.IntN(100); {
	case x < 55:
		resp, err := do(context.Background(), body(true))
		if err != nil {
			return "stream", 0, false, 0
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		s := string(b)
		return "stream", resp.StatusCode, resp.StatusCode == 200 && strings.Contains(s, `"usage":{`) && strings.Contains(s, "data: [DONE]"), time.Since(start)
	case x < 70: // leaves after the first event
		resp, err := do(context.Background(), body(true))
		if err != nil {
			return "early", 0, false, 0
		}
		buf := make([]byte, 64)
		resp.Body.Read(buf)
		resp.Body.Close()
		return "early", resp.StatusCode, false, 0
	case x < 90:
		resp, err := do(context.Background(), body(false))
		if err != nil {
			return "nonstream", 0, false, 0
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return "nonstream", resp.StatusCode, false, 0
	default:
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rnd.IntN(30))*time.Millisecond)
		defer cancel()
		resp, err := do(ctx, body(rnd.IntN(2) == 0))
		if err != nil {
			return "cancel", 0, false, 0
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		return "cancel", resp.StatusCode, false, 0
	}
}

// moneyMetrics is what the gateway says about itself: the mean time per stage and the budget's counters.
func moneyMetrics(t *testing.T, ops string) string {
	resp, err := http.Get("http://" + ops + "/metrics")
	if err != nil {
		return err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	sums, counts := map[string]float64{}, map[string]float64{}
	var budget []string
	for _, line := range strings.Split(string(b), "\n") {
		name, val, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		v, _ := strconv.ParseFloat(val, 64)
		switch {
		case strings.HasPrefix(name, "tracer_stage_seconds_sum{"):
			sums[strings.TrimPrefix(name, "tracer_stage_seconds_sum")] = v
		case strings.HasPrefix(name, "tracer_stage_seconds_count{"):
			counts[strings.TrimPrefix(name, "tracer_stage_seconds_count")] = v
		case strings.HasPrefix(name, "tracer_budget_") && v != 0:
			budget = append(budget, strings.TrimPrefix(name, "tracer_budget_")+"="+val)
		case name == "tracer_overhead_seconds_sum" || name == "tracer_overhead_seconds_count":
			budget = append(budget, name+"="+val)
		}
	}
	var stages []string
	for k, s := range sums {
		if n := counts[k]; n > 0 {
			stages = append(stages, fmt.Sprintf("%s %.1fµs", k, s/n*1e6))
		}
	}
	sort.Strings(stages)
	sort.Strings(budget)
	return "stage means: " + strings.Join(stages, ", ") + "; " + strings.Join(budget, " ")
}
