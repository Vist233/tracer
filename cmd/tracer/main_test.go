package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/protocol"
)

type gw struct {
	public, ops string
	admin       string
	reload      chan func() (config.Config, error)
	logDir      string
	stop        func()
}

// start runs the real composition root against upstreamURL until the test ends.
func start(t *testing.T, upstreamURL string, tweak func(*config.Config)) *gw {
	t.Helper()
	cfg := config.Default()
	cfg.Listen = config.Listen{Public: "127.0.0.1:0", Admin: "127.0.0.1:0", Ops: "127.0.0.1:0"}
	cfg.Channels = []config.Channel{{ID: "fake", BaseURL: upstreamURL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"qwen3.6": "qwen3.6"}}}
	cfg.Routing = map[string][]string{"qwen3.6": {"fake"}}
	cfg.Timeouts.Drain = config.D(2 * time.Second)
	// Disable the process-wide CPU scheduler overload guard in tests by default: under -race on shared CI
	// runners, parallel test packages can push /sched/latencies past 20 ms and return spurious 503s (BUG-88).
	// Tests of the guard itself opt in via tweak.
	cfg.Limits.MaxSchedDelay = 0
	g := &gw{logDir: t.TempDir(), reload: make(chan func() (config.Config, error))}
	cfg.RequestLog.Dir = g.logDir
	if tweak != nil {
		tweak(&cfg)
	}
	cfg.Derive()
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, cfg, slog.New(slog.DiscardHandler), func(p, a, o string) { g.public, g.admin, g.ops = p, a, o; close(ready) }, g.reload)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	var once sync.Once
	g.stop = func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("shutdown: %v", err)
			}
		})
	}
	t.Cleanup(g.stop)
	return g
}

func fakeUpstream(t *testing.T, gap time.Duration, contentEvents int) *httptest.Server {
	t.Helper()
	return gatedUpstream(t, gap, contentEvents, nil)
}

// gatedUpstream holds every stream after its first event until gate is closed (nil: never holds).
func gatedUpstream(t *testing.T, gap time.Duration, contentEvents int, gate <-chan struct{}) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"stream":true`) {
			io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		send := func(s string) bool {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", s); err != nil {
				return false
			}
			f.Flush()
			return true
		}
		send(`{"choices":[{"delta":{"role":"assistant","content":""}}]}`)
		if gate != nil {
			select {
			case <-r.Context().Done():
				return
			case <-gate:
			}
		}
		for i := 0; i < contentEvents; i++ {
			if gap > 0 {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(gap):
				}
			}
			if !send(`{"choices":[{"delta":{"content":"tok"}}],"usage":null}`) {
				return
			}
		}
		send(`{"choices":[{"delta":{},"finish_reason":"stop"}]}`)
		send(fmt.Sprintf(`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":%d,"total_tokens":%d}}`, contentEvents, 12+contentEvents))
		send("[DONE]")
	}))
	t.Cleanup(srv.Close)
	return srv
}

const secretPrompt = "the secret prompt words"

func streamBody() string {
	return `{"model":"qwen3.6","messages":[{"role":"user","content":"` + secretPrompt + `"}],"stream":true}`
}

func metric(t *testing.T, ops, name string) string {
	t.Helper()
	resp, err := http.Get("http://" + ops + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, name+" ") {
			return strings.TrimPrefix(line, name+" ")
		}
	}
	return ""
}

func TestEndToEnd(t *testing.T) {
	up := fakeUpstream(t, 0, 3)
	g := start(t, up.URL, nil)

	req, _ := http.NewRequest("POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(streamBody()))
	req.Header.Set("x-request-id", "agent-42")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var events []string
	sr := protocol.NewSSEReader(resp.Body, nil)
	for {
		ev, err := sr.Next()
		if err != nil {
			break
		}
		events = append(events, string(ev.Data))
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || len(events) != 6 || events[5] != "[DONE]" || resp.Header.Get("x-client-request-id") != "agent-42" {
		t.Fatalf("status %d events %d %q", resp.StatusCode, len(events), events)
	}
	for _, e := range events {
		if strings.Contains(e, `"usage":{`) {
			t.Fatal("forced usage reached a client that did not ask for it")
		}
	}

	// Models endpoint.
	mresp, _ := http.Get("http://" + g.public + "/v1/models")
	mb, _ := io.ReadAll(mresp.Body)
	mresp.Body.Close()
	if !strings.Contains(string(mb), `"id":"qwen3.6"`) {
		t.Fatalf("models: %s", mb)
	}

	// Metrics (the recorder runs right after the response; give it a moment).
	deadline := time.Now().Add(2 * time.Second)
	for metric(t, g.ops, `tracer_requests_total{class="2xx",code="ok"}`) != "1" {
		if time.Now().After(deadline) {
			t.Fatal("request not counted")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if metric(t, g.ops, "tracer_ttft_seconds_count") != "1" || metric(t, g.ops, `tracer_tokens_total{kind="completion",source="upstream"}`) != "3" {
		t.Fatal("ttft or tokens not recorded")
	}

	// Request log: flushed when the gateway stops.
	g.stop()
	files, _ := filepath.Glob(filepath.Join(g.logDir, "requests-*"))
	if len(files) != 1 {
		t.Fatalf("log files %v", files)
	}
	raw := readMaybeGz(t, files[0])
	if strings.Contains(raw, "secret") {
		t.Fatal("request log contains message text")
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &line); err != nil {
		t.Fatalf("log line: %v\n%s", err, raw)
	}
	for _, k := range []string{"id", "client_ip", "model", "status", "prompt_tokens", "usage_source", "ms"} {
		if _, ok := line[k]; !ok {
			t.Errorf("log line misses %s: %s", k, raw)
		}
	}
	if line["client_id"] != "agent-42" || line["client_ip"] != "127.0.0.1" || line["usage_source"] != "upstream" {
		t.Fatalf("log line %v", line)
	}
}

func readMaybeGz(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(name, ".gz") {
		t.Fatalf("today's file must stay plain after shutdown: %s", name)
	}
	return string(b)
}

// TestTwoThousandStreamsNoLeaks: 2,000 concurrent streams, half of them abandoned by their client
// mid-stream; afterwards goroutines, open requests and the body budget return to their baseline.
func TestTwoThousandStreamsNoLeaks(t *testing.T) {
	if testing.Short() {
		t.Skip("load test")
	}
	if runtime.GOMAXPROCS(0) < 2 {
		// One CPU under the race detector accepts fewer than 2,000 connects/s, so macOS's
		// 128-entry accept queue overflows and the OS resets connections: a capacity limit of the
		// test machine, not a gateway defect. The other concurrency tests still run on one CPU.
		t.Skip("capacity test: needs at least 2 CPUs")
	}
	// Every stream is held after its first event until all 2,000 are open, so they overlap however slow the
	// machine is (BUG-33: on a busy machine the first ones ended before the last ones began).
	const n = 2000
	gate := make(chan struct{})
	var open atomic.Int64
	up := gatedUpstream(t, 80*time.Millisecond, 25, gate) // ~2 s streams once released
	go func() {
		limit := time.After(60 * time.Second) // a client that never connects must not hang the test
		for open.Load() < n {
			select {
			case <-limit:
				close(gate)
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
		time.Sleep(100 * time.Millisecond) // let the gauge be sampled with all of them open
		close(gate)
	}()
	g := start(t, up.URL, func(c *config.Config) { c.Pool.MaxIdleConns = 4096 })
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 4096, MaxConnsPerHost: 0}}
	defer client.CloseIdleConnections()

	runtime.GC()
	base := runtime.NumGoroutine()
	var ok, abandoned atomic.Int64
	var errMu sync.Mutex
	errs := map[string]int{}
	var wg sync.WaitGroup
	// Peak concurrency, sampled from the gateway's own gauge.
	var peak atomic.Int64
	sampling := make(chan struct{})
	go func() {
		for {
			select {
			case <-sampling:
				return
			case <-time.After(20 * time.Millisecond):
			}
			var v int64
			fmt.Sscan(metric(t, g.ops, "tracer_open_streams"), &v)
			if v > peak.Load() {
				peak.Store(v)
			}
		}
	}()
	for i := 0; i < n; i++ {
		// Ramp in over about 1 s: a burst of 2,000 connects in the same instant overflows the OS
		// accept queue (macOS kern.ipc.somaxconn = 128), which is not what real traffic does.
		time.Sleep(500 * time.Microsecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(streamBody()))
			resp, err := client.Do(req)
			if err != nil {
				errMu.Lock()
				errs[err.Error()]++
				errMu.Unlock()
				return
			}
			defer resp.Body.Close()
			open.Add(1)
			if resp.StatusCode != 200 {
				errMu.Lock()
				errs[fmt.Sprintf("status %d", resp.StatusCode)]++
				errMu.Unlock()
				return
			}
			sr := protocol.NewSSEReader(resp.Body, nil)
			for k := 0; ; k++ {
				if i%2 == 1 && k == 15+i%10 { // leave between event 15 and 24
					abandoned.Add(1)
					return // cancel() via defer: the client disconnects mid-stream
				}
				ev, err := sr.Next()
				if err != nil {
					return
				}
				if ev.Done {
					ok.Add(1)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(sampling)
	// Pooled keep-alive connections (client → gateway, gateway → upstream) are kept on purpose for
	// reuse and own goroutines; close them so that anything left afterwards would be a real leak.
	client.CloseIdleConnections()
	up.CloseClientConnections()
	t.Logf("before closing pools: %d goroutines", runtime.NumGoroutine())

	deadline := time.Now().Add(10 * time.Second)
	for {
		open := metric(t, g.ops, "tracer_open_requests")
		body := metric(t, g.ops, "tracer_body_bytes")
		streams := metric(t, g.ops, "tracer_open_streams")
		if open == "0" && body == "0" && streams == "0" && runtime.NumGoroutine() <= base+20 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("leak: open %s body %s streams %s goroutines %d (base %d)", open, body, streams, runtime.NumGoroutine(), base)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if ok.Load() != n/2 || abandoned.Load() != n/2 {
		t.Fatalf("completed %d, abandoned %d, errors %v", ok.Load(), abandoned.Load(), errs)
	}
	if peak.Load() < n*9/10 {
		t.Fatalf("peak concurrency %d: the test did not hold the streams open together", peak.Load())
	}
	t.Logf("2,000 streams (peak %d open at once): %d completed, %d abandoned; goroutines back to %d (base %d)", peak.Load(), ok.Load(), abandoned.Load(), runtime.NumGoroutine(), base)
}

// TestAddedLatency measures the gateway's added time to first byte against an instant upstream,
// same machine, same request, sequentially (a first look; the proper E1 uses the load generator).
func TestAddedLatency(t *testing.T) {
	if testing.Short() {
		t.Skip("measurement")
	}
	up := fakeUpstream(t, 0, 1)
	g := start(t, up.URL, nil)
	client := &http.Client{}
	measure := func(url string) []time.Duration {
		var out []time.Duration
		for i := 0; i < 3000; i++ {
			t0 := time.Now()
			resp, err := client.Post(url, "application/json", strings.NewReader(streamBody()))
			if err != nil {
				t.Fatal(err)
			}
			sr := protocol.NewSSEReader(resp.Body, nil)
			if _, err := sr.Next(); err != nil {
				t.Fatal(err)
			}
			if i >= 500 { // warm-up excluded
				out = append(out, time.Since(t0))
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
		return out
	}
	direct := measure(up.URL + "/v1/chat/completions")
	via := measure("http://" + g.public + "/v1/chat/completions")
	p := func(d []time.Duration, q float64) time.Duration { return d[int(q*float64(len(d)-1))] }
	t.Logf("time to first event, direct: p50 %v p99 %v", p(direct, 0.5), p(direct, 0.99))
	t.Logf("time to first event, gateway: p50 %v p99 %v", p(via, 0.5), p(via, 0.99))
	t.Logf("added: p50 %v p99 %v (budget P1-3: 0.5 ms / 2 ms)", p(via, 0.5)-p(direct, 0.5), p(via, 0.99)-p(direct, 0.99))
}

// TestShutdownUnderLoad: 300 long streams are open when the gateway is stopped with a drain
// deadline far shorter than the streams. Shutdown must cut them (cancelling every upstream), return
// without panicking (requests finishing after the request log closed: BUG-9), and leave nothing
// running.
func TestShutdownUnderLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("load test")
	}
	var active atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Add(-1)
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", `{"choices":[{"delta":{"content":"tok"}}]}`); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}))
	defer up.Close()
	g := start(t, up.URL, func(c *config.Config) {
		c.Timeouts.Drain = config.D(300 * time.Millisecond)
		c.Pool.MaxIdleConns = 1024
	})
	runtime.GC()
	base := runtime.NumGoroutine()

	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 512}}
	var wg sync.WaitGroup
	var cut atomic.Int64
	for i := 0; i < 300; i++ {
		time.Sleep(500 * time.Microsecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(streamBody()))
			if err != nil {
				return
			}
			io.Copy(io.Discard, resp.Body) // ends when the gateway cuts the stream
			resp.Body.Close()
			cut.Add(1)
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for metric(t, g.ops, "tracer_open_streams") != "300" {
		if time.Now().After(deadline) {
			t.Fatalf("only %s streams open", metric(t, g.ops, "tracer_open_streams"))
		}
		time.Sleep(20 * time.Millisecond)
	}

	t0 := time.Now()
	g.stop() // run() returns only after Shutdown; a panic would fail the whole test binary
	took := time.Since(t0)
	wg.Wait()
	client.CloseIdleConnections()
	up.CloseClientConnections()

	deadline = time.Now().Add(5 * time.Second)
	for (active.Load() != 0 || runtime.NumGoroutine() > base+20) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if active.Load() != 0 {
		t.Fatalf("%d upstream streams still running after shutdown", active.Load())
	}
	if runtime.NumGoroutine() > base+20 {
		t.Fatalf("goroutines %d (base %d) after shutdown", runtime.NumGoroutine(), base)
	}
	if cut.Load() != 300 || took > 3*time.Second {
		t.Fatalf("cut %d of 300, shutdown took %v", cut.Load(), took)
	}
	t.Logf("300 open streams: shutdown in %v (drain 300 ms + cancel), all upstreams released", took.Round(time.Millisecond))
}

// Reload swaps channels while streams run; a bad configuration changes nothing.
func TestReloadDuringStreams(t *testing.T) {
	a, b := fakeUpstream(t, 10*time.Millisecond, 60), fakeUpstream(t, 10*time.Millisecond, 60)
	g := start(t, a.URL, nil)
	load := func(url, profile string) {
		cfg := config.Default()
		cfg.Channels = []config.Channel{{ID: "fake", BaseURL: url, Profile: json.RawMessage(profile), Models: map[string]string{"qwen3.6": "qwen3.6"}}}
		cfg.Routing = map[string][]string{"qwen3.6": {"fake"}}
		g.reload <- func() (config.Config, error) { return cfg, nil }
	}
	var wg sync.WaitGroup
	var bad atomic.Int64
	for range 40 {
		wg.Go(func() {
			for range 3 {
				resp, err := http.Post("http://"+g.public+"/v1/chat/completions", "application/json", strings.NewReader(streamBody()))
				if err != nil {
					t.Error(err)
					return
				}
				out, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil || resp.StatusCode != 200 || strings.Count(string(out), `"tok"`) != 60 || !strings.Contains(string(out), "[DONE]") {
					bad.Add(1)
				}
			}
		})
	}
	for i := range 60 {
		switch i % 3 {
		case 0:
			load(b.URL, `"openai"`)
		case 1:
			load(a.URL, `"no such profile"`) // refused
		default:
			load(a.URL, `"openai"`)
		}
		time.Sleep(20 * time.Millisecond)
	}
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d streams were disturbed by reloads", bad.Load())
	}
}

// Many users with large inputs at once, two channels of which one often fails, a small body budget, users
// that leave in the middle: what reaches a provider is byte for byte what the user sent (also on the second
// attempt), the budget is never passed, and nothing is left over. The race detector runs this too.
func TestUsersWithLargeInputs(t *testing.T) {
	users, rounds := 40, 6
	if testing.Short() {
		users, rounds = 16, 2
	}
	const budget = 5 << 20
	var seen, corrupt, n atomic.Int64
	mk := func(failEvery int64) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				return // the user left
			}
			var v struct {
				User     string
				Messages []struct{ Content string }
			}
			if json.Unmarshal(b, &v) != nil || int64(len(b)) != r.ContentLength || fmt.Sprintf("%x", sha256.Sum256([]byte(v.Messages[0].Content))) != v.User {
				corrupt.Add(1)
			}
			seen.Add(1)
			if failEvery > 0 && n.Add(1)%failEvery == 0 {
				w.Header().Set("Retry-After-Ms", "1")
				w.WriteHeader(503)
				return
			}
			io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`)
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	a, b := mk(2), mk(0)
	g := start(t, a.URL, func(c *config.Config) {
		c.Channels = append(c.Channels, config.Channel{ID: "second", BaseURL: b.URL, Profile: json.RawMessage(`"openai"`), Models: map[string]string{"qwen3.6": "a-longer/upstream-name"}})
		c.Routing["qwen3.6"] = []string{"fake", "second"}
		c.Limits.BodyBudgetBytes = budget
		c.Limits.MaxBodyBytes = 4 << 20
	})
	stop := make(chan struct{})
	var peak float64
	var watcher sync.WaitGroup
	watcher.Go(func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				var v float64
				fmt.Sscan(metric(t, g.ops, "tracer_body_bytes"), &v)
				peak = max(peak, v)
			}
		}
	})
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: users}}
	defer client.CloseIdleConnections()
	var ok, refused, left atomic.Int64
	var wg sync.WaitGroup
	for u := range users {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(3, uint64(u)))
			for range rounds {
				text := strings.Repeat(string(rune('a'+r.IntN(26)))+" é\\", (100_000+r.IntN(400_000))/5)
				q, _ := json.Marshal(text)
				body := fmt.Sprintf(`{"model":"qwen3.6","user":"%x","messages":[{"role":"user","content":%s}]}`, sha256.Sum256([]byte(text)), q)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				if r.IntN(5) == 0 {
					ctx, cancel = context.WithTimeout(context.Background(), time.Duration(r.IntN(20))*time.Millisecond)
				}
				req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(body))
				resp, err := client.Do(req)
				switch {
				case err != nil:
					left.Add(1)
				case resp.StatusCode == 200:
					ok.Add(1)
				case resp.StatusCode == 503:
					refused.Add(1)
				default:
					t.Errorf("status %d", resp.StatusCode)
				}
				if err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				cancel()
			}
		})
	}
	wg.Wait()
	close(stop)
	watcher.Wait()
	for end := time.Now().Add(5 * time.Second); metric(t, g.ops, "tracer_body_bytes") != "0" && time.Now().Before(end); {
		time.Sleep(10 * time.Millisecond)
	}
	t.Logf("ok %d, refused %d, left %d, provider saw %d, peak body bytes %.1f MB of %d MB", ok.Load(), refused.Load(), left.Load(), seen.Load(), peak/(1<<20), budget>>20)
	if corrupt.Load() != 0 || peak > budget || ok.Load() == 0 || !testing.Short() && refused.Load() == 0 || metric(t, g.ops, "tracer_body_bytes") != "0" || metric(t, g.ops, "tracer_open_requests") != "0" {
		t.Fatalf("corrupt %d, peak %.0f, left over: body %s open %s", corrupt.Load(), peak, metric(t, g.ops, "tracer_body_bytes"), metric(t, g.ops, "tracer_open_requests"))
	}
}
