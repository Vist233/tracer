//go:build stress

package main

// Stress tests against real processes started by scripts/stress.sh (make stress): many concurrent
// streams, overload beyond the open-request cap, and a chaos mix with upstream faults. Every
// response is checked, not only timed. The gateway runs plain or under the race detector.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var (
	stPublic = os.Getenv("TRACER_E2E_PUBLIC")
	stOps    = os.Getenv("TRACER_E2E_OPS")
	stAdmin  = os.Getenv("TRACER_E2E_MOCK_ADMIN")
	stDirect = os.Getenv("TRACER_E2E_DIRECT")
)

// stTokens at the mock's 200 ms step keeps a stream open for about 20 s. Five tokens per second per
// stream: this test is about holding streams; the event-rate limit is E2's question.
const stTokens = 100

func stClient() *http.Client {
	d := &net.Dialer{Timeout: 10 * time.Second}
	return &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 8192, DialContext: d.DialContext}, Timeout: 5 * time.Minute}
}

func stGauge(t *testing.T, name string) float64 {
	t.Helper()
	v, _ := strconv.ParseFloat(metric(t, stOps, name), 64)
	return v
}

func stRSS(t *testing.T) float64 {
	out, err := exec.Command("ps", "-o", "rss=", "-p", os.Getenv("TRACER_E2E_GATEWAY_PID")).Output()
	if err != nil {
		t.Fatalf("the gateway process is gone: %v", err)
	}
	kb, _ := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	return kb
}

func stBody(stream bool, pad, out int, usage bool) string {
	opt := ""
	if usage {
		opt = `,"stream_options":{"include_usage":true}`
	}
	return fmt.Sprintf(`{"model":"qwen3.6","messages":[{"role":"user","content":%q}],"stream":%v%s,"max_tokens":%d}`,
		strings.Repeat("word ", pad), stream, opt, out)
}

type stResult struct {
	status  int
	ttft    time.Duration
	content int
	done    bool
	usage   bool
	err     error
}

// stDo sends one streaming request and counts what arrived (text matching is enough: the mock's
// event format is fixed, and not using the gateway's parser keeps the check independent).
func stDo(c *http.Client, addr, body string) (r stResult) {
	start := time.Now()
	resp, err := c.Post("http://"+addr+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		r.err = err
		return
	}
	defer resp.Body.Close()
	r.status = resp.StatusCode
	var buf []byte
	tmp := make([]byte, 8192)
	for {
		n, err := resp.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		for {
			i := bytes.Index(buf, []byte("\n\n"))
			if i < 0 {
				break
			}
			ev := buf[:i]
			switch {
			case bytes.Equal(ev, []byte("data: [DONE]")):
				r.done = true
			case bytes.Contains(ev, []byte(`"usage":{`)):
				r.usage = true
			case bytes.Contains(ev, []byte(`"delta":{"content":"`)):
				if r.content == 0 {
					r.ttft = time.Since(start)
				}
				r.content++
			}
			buf = buf[i+2:]
		}
		if err != nil {
			if err != io.EOF {
				r.err = err
			}
			return
		}
	}
}

func pct(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	slices.Sort(d)
	return d[min(len(d)-1, int(float64(len(d))*p))].Round(10 * time.Microsecond)
}

// stSettled waits until the gateway holds nothing of the finished requests.
func stSettled(t *testing.T, goroutines float64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		http.DefaultClient.CloseIdleConnections()
		open, streams, body, gor := stGauge(t, "tracer_open_requests"), stGauge(t, "tracer_open_streams"), stGauge(t, "tracer_body_bytes"), stGauge(t, "tracer_goroutines")
		// idle upstream connections keep 2 goroutines each, so goroutines are only reported
		if open == 0 && streams == 0 && body == 0 {
			t.Logf("settled: open 0, streams 0, body bytes 0, goroutines %.0f (start %.0f; idle upstream connections stay pooled)", gor, goroutines)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("not settled: open %v streams %v body %v goroutines %v", open, streams, body, gor)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestStressAHold: for each level, hold N streams, probe TTFT through the gateway and directly
// while they run, and check that every stream is complete.
func TestStressAHold(t *testing.T) {
	const tokens = stTokens
	heap0, rss0, gor0 := stGauge(t, "tracer_heap_objects_bytes"), stRSS(t), stGauge(t, "tracer_goroutines")
	for _, lv := range strings.Split(os.Getenv("TRACER_STRESS_LEVELS"), ",") {
		n, _ := strconv.Atoi(lv)
		c := stClient()
		results := make([]stResult, n)
		var wg sync.WaitGroup
		for i := range n {
			// ramp over 8 s; the client listen backlog is 128 on macOS
			time.Sleep(8 * time.Second / time.Duration(n))
			wg.Go(func() { results[i] = stDo(c, stPublic, stBody(true, 100+i%400, tokens, i%2 == 0)) })
		}
		time.Sleep(2 * time.Second)
		open := stGauge(t, "tracer_open_streams")
		heap, rss, gor := stGauge(t, "tracer_heap_objects_bytes"), stRSS(t), stGauge(t, "tracer_goroutines")
		var gw, direct []time.Duration
		for range 100 { // interleaved, so both paths see the same machine load
			gw = append(gw, stDo(c, stPublic, stBody(true, 50, 1, false)).ttft)
			direct = append(direct, stDo(c, stDirect, stBody(true, 50, 1, false)).ttft)
		}
		wg.Wait()
		bad := 0
		for i, r := range results {
			if r.err != nil || r.status != 200 || r.content != tokens || !r.done || r.usage != (i%2 == 0) {
				if bad++; bad <= 5 {
					t.Errorf("level %d stream %d: %+v", n, i, r)
				}
			}
		}
		t.Logf("level %d: open %.0f, bad %d, heap +%.1f KB/stream, RSS +%.1f KB/stream, goroutines +%.2f/stream; probe TTFT gateway p50 %v p99 %v, direct p50 %v p99 %v",
			n, open, bad, (heap-heap0)/float64(n)/1024, (rss-rss0)/float64(n), (gor-gor0)/float64(n),
			pct(gw, .5), pct(gw, .99), pct(direct, .5), pct(direct, .99))
		if open < float64(n)*0.99 {
			t.Errorf("level %d: only %.0f streams open", n, open)
		}
		c.CloseIdleConnections()
		stSettled(t, gor0)
	}
}

// TestStressBOverload offers 1.5× the open-request cap at once: what is admitted must complete,
// the rest must be refused quickly with a clean error, and nothing may stay behind.
func TestStressBOverload(t *testing.T) {
	limit, _ := strconv.Atoi(os.Getenv("TRACER_STRESS_CAP"))
	gor0 := stGauge(t, "tracer_goroutines")
	n := limit * 3 / 2
	c := stClient()
	results := make([]stResult, n)
	took := make([]time.Duration, n)
	var wg sync.WaitGroup
	for i := range n {
		time.Sleep(8 * time.Second / time.Duration(n))
		wg.Go(func() {
			s := time.Now()
			results[i] = stDo(c, stPublic, stBody(true, 100, stTokens, false))
			took[i] = time.Since(s)
		})
	}
	wg.Wait()
	ok, refused, bad := 0, 0, 0
	var refuse []time.Duration
	for i, r := range results {
		switch {
		case r.err == nil && r.status == 200 && r.content == stTokens && r.done:
			ok++
		case r.status == 503 || r.status == 429:
			refused++
			refuse = append(refuse, took[i])
		default:
			if bad++; bad <= 5 {
				t.Errorf("request %d: %+v", i, r)
			}
		}
	}
	t.Logf("overload: offered %d, cap %d, completed %d, refused %d (time to refuse p50 %v p99 %v), bad %d", n, limit, ok, refused, pct(refuse, .5), pct(refuse, .99), bad)
	if ok < limit || refused == 0 {
		t.Errorf("admitted %d of cap %d, refused %d", ok, limit, refused)
	}
	c.CloseIdleConnections()
	stSettled(t, gor0)
}

// TestStressCChaos mixes normal, cancelled, stalled, malformed, oversized and non-stream requests
// with upstream errors, cut streams and stalls. Afterwards the gateway must be empty and healthy.
func TestStressCChaos(t *testing.T) {
	dur, err := time.ParseDuration(os.Getenv("TRACER_STRESS_CHAOS"))
	if err != nil {
		t.Fatal(err)
	}
	gor0 := stGauge(t, "tracer_goroutines")
	faults := func(body string) {
		resp, err := http.Post("http://"+stAdmin+"/mock/faults", "application/json", strings.NewReader(body))
		if err != nil || resp.StatusCode/100 != 2 {
			t.Fatalf("set faults: %v %v", err, resp)
		}
		resp.Body.Close()
	}
	faults(`{"error_rate":0.05,"error_status":503,"cut_rate":0.05,"cut_after_tokens":5,"stall_rate":0.03,"stall_after_tokens":3,"stall_ms":25000}`)
	var total, internal, netErr atomic.Int64
	var mu sync.Mutex
	status := map[string]int{}
	c := stClient()
	end := time.Now().Add(dur)
	var wg sync.WaitGroup
	for w := range 400 {
		wg.Go(func() {
			rnd := rand.New(rand.NewPCG(7, uint64(w)))
			time.Sleep(time.Duration(rnd.IntN(2000)) * time.Millisecond)
			for time.Now().Before(end) {
				total.Add(1)
				kind, code := stChaos(c, rnd)
				if code == 500 {
					internal.Add(1)
				}
				if code == 0 {
					netErr.Add(1)
				}
				mu.Lock()
				status[fmt.Sprintf("%s/%d", kind, code)]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	faults(`{}`)
	js, _ := json.Marshal(status)
	t.Logf("chaos %v: %d requests, outcomes (kind/status; 0 = client-side end) %s", dur, total.Load(), js)
	if internal.Load() > 0 {
		t.Errorf("%d internal errors (500)", internal.Load())
	}
	for k, want := range map[string]string{"malformed": "malformed/400", "stream": "stream/200", "nonstream": "nonstream/200"} {
		if status[want] == 0 {
			t.Errorf("no %s outcome of %s: the mix does not test what it claims", want, k)
		}
	}
	if status["malformed/0"] > 0 || status["malformed/200"] > 0 {
		t.Error("a malformed request was not refused cleanly")
	}
	c.CloseIdleConnections()
	stSettled(t, gor0)
	if r := stDo(stClient(), stPublic, stBody(true, 10, 5, true)); r.status != 200 || r.content != 5 || !r.done || !r.usage {
		t.Errorf("the gateway is not healthy after chaos: %+v", r)
	}
}

// stChaos runs one random request and returns its kind and status.
func stChaos(c *http.Client, rnd *rand.Rand) (string, int) {
	url := "http://" + stPublic + "/v1/chat/completions"
	post := func(ctx context.Context, body string) (*http.Response, error) {
		req, _ := http.NewRequestWithContext(ctx, "POST", url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		return c.Do(req)
	}
	out := 1 + rnd.IntN(10)
	switch x := rnd.IntN(100); {
	case x < 40:
		return "stream", stDo(c, stPublic, stBody(true, 1+rnd.IntN(2000), out, rnd.IntN(2) == 0)).status
	case x < 60:
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rnd.IntN(1500))*time.Millisecond)
		defer cancel()
		resp, err := post(ctx, stBody(rnd.IntN(2) == 0, 1+rnd.IntN(500), 200, true))
		if err != nil {
			return "cancel", 0
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return "cancel", resp.StatusCode
	case x < 80:
		resp, err := post(context.Background(), stBody(false, 1+rnd.IntN(2000), out, false))
		if err != nil {
			return "nonstream", 0
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return "nonstream", resp.StatusCode
	case x < 88: // abrupt close in the middle of the request body
		conn, err := net.DialTimeout("tcp", stPublic, 5*time.Second)
		if err != nil {
			return "halfbody", 0
		}
		fmt.Fprintf(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\nContent-Length: 5000\r\n\r\n{\"model\":")
		time.Sleep(time.Duration(rnd.IntN(200)) * time.Millisecond)
		conn.Close()
		return "halfbody", 0
	case x < 95:
		bodies := []string{`{`, ``, `[]`, `{"model":"qwen3.6","model":"b","messages":[]}`, `{"model":1}`, strings.Repeat("[", 5000)}
		resp, err := post(context.Background(), bodies[rnd.IntN(len(bodies))])
		if err != nil {
			return "malformed", 0
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return "malformed", resp.StatusCode
	default: // a large body (about 1.5 MB)
		resp, err := post(context.Background(), stBody(false, 300_000, 2, false))
		if err != nil {
			return "large", 0
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return "large", resp.StatusCode
	}
}
