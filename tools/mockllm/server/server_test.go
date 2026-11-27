package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"mockllm/calib"
	"mockllm/engine"
)

func fastProfile() engine.Profile {
	return engine.Profile{
		Name: "fast", StepBase: time.Millisecond, PerDecodeSeq: 10 * time.Microsecond,
		PerPrefillToken: 100 * time.Nanosecond, MaxNumSeqs: 64, MaxBatchedTokens: 8192,
		KVTokens: 1 << 20, MaxModelLen: 32768, PrefixCaching: true, BlockSize: 16,
	}
}

func startBackend(t *testing.T, p engine.Profile) (*Backend, *httptest.Server) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	b := NewBackend(0, "m", p)
	done := make(chan struct{})
	go func() { b.Run(ctx); close(done) }()
	srv := httptest.NewServer(Handler(b, Options{DefaultOutputTokens: 8, Seed: 1}))
	t.Cleanup(func() { srv.Close(); cancel(); <-done })
	return b, srv
}

func post(t *testing.T, ctx context.Context, url, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "POST", url+"/v1/chat/completions", strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

type sseResult struct {
	content string
	finish  string
	usage   map[string]any
	done    bool
	chunks  int
}

func readSSE(t *testing.T, r io.Reader) sseResult {
	t.Helper()
	var res sseResult
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			t.Fatalf("unexpected SSE line %q", line)
		}
		if data == "[DONE]" {
			res.done = true
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]any `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("bad chunk %q: %v", data, err)
		}
		res.chunks++
		if c.Usage != nil {
			res.usage = c.Usage
		}
		for _, ch := range c.Choices {
			res.content += ch.Delta.Content
			if ch.FinishReason != nil {
				res.finish = *ch.FinishReason
			}
		}
	}
	return res
}

func TestStreamingShapeAndUsage(t *testing.T) {
	_, srv := startBackend(t, fastProfile())
	resp := post(t, context.Background(), srv.URL,
		`{"model":"m","messages":[{"role":"user","content":"hello world"}],"max_tokens":5,"stream":true,"stream_options":{"include_usage":true}}`)
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	res := readSSE(t, resp.Body)
	if !res.done || res.finish != "length" {
		t.Fatalf("done=%v finish=%q", res.done, res.finish)
	}
	if got := countTokens(res.content); got != 5 {
		t.Fatalf("content %q has %d tokens, want 5", res.content, got)
	}
	// "<|user|>hello world" = 19 bytes → 5 tokens, + 4 per message.
	if res.usage["prompt_tokens"] != float64(9) || res.usage["completion_tokens"] != float64(5) {
		t.Fatalf("usage = %v", res.usage)
	}
}

func TestNonStreaming(t *testing.T) {
	_, srv := startBackend(t, fastProfile())
	resp := post(t, context.Background(), srv.URL, `{"messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	var body struct {
		Choices []struct {
			Message      struct{ Content string } `json:"message"`
			FinishReason string                   `json:"finish_reason"`
		}
		Usage struct {
			CompletionTokens int `json:"completion_tokens"`
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if body.Usage.CompletionTokens != 8 || countTokens(body.Choices[0].Message.Content) != 8 {
		t.Fatalf("default output: %+v", body)
	}
	if body.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish = %q", body.Choices[0].FinishReason)
	}
}

func TestClientDisconnectCancelsEngine(t *testing.T) {
	p := fastProfile()
	p.StepBase = 5 * time.Millisecond
	b, srv := startBackend(t, p)
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	resp := post(t, ctx, srv.URL, `{"messages":[{"role":"user","content":"x"}],"stream":true,"mock":{"output_tokens":100000}}`)
	br := bufio.NewReader(resp.Body)
	_, _ = br.ReadString('\n') // first chunk arrived: the request is running
	cancel()
	resp.Body.Close()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b.Stats().Cancelled == 1 && b.Stats().Running == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if st := b.Stats(); st.Cancelled != 1 || st.Running != 0 || st.KVUsedTokens != 0 {
		t.Fatalf("after disconnect: %+v", st)
	}
	if b.httpCancelled.Load() != 1 {
		t.Fatalf("http cancelled = %d", b.httpCancelled.Load())
	}
	time.Sleep(50 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("goroutines %d → %d", before, after)
	}
}

func TestInjectedError(t *testing.T) {
	b, srv := startBackend(t, fastProfile())
	resp := post(t, context.Background(), srv.URL,
		`{"messages":[{"role":"user","content":"x"}],"mock":{"fault":{"error_rate":1,"error_status":429}}}`)
	resp.Body.Close()
	if resp.StatusCode != 429 {
		t.Fatalf("status %d, want 429", resp.StatusCode)
	}
	if b.faultCounts[faultError].Load() != 1 {
		t.Fatal("fault not counted")
	}
}

func TestInjectedCut(t *testing.T) {
	_, srv := startBackend(t, fastProfile())
	resp := post(t, context.Background(), srv.URL,
		`{"messages":[{"role":"user","content":"x"}],"stream":true,"mock":{"output_tokens":50,"fault":{"cut_rate":1,"cut_after_tokens":3}}}`)
	defer resp.Body.Close()
	_, err := io.ReadAll(resp.Body)
	if err == nil {
		t.Fatal("expected a broken stream")
	}
}

func TestPrefixCacheReported(t *testing.T) {
	_, srv := startBackend(t, fastProfile())
	long := strings.Repeat("abcd", 200) // 200 tokens = 12 full blocks of 16
	body := fmt.Sprintf(`{"messages":[{"role":"system","content":%q},{"role":"user","content":"q"}],"stream":true,"stream_options":{"include_usage":true},"max_tokens":2}`, long)
	for i, wantCached := range []bool{false, true} {
		resp := post(t, context.Background(), srv.URL, body)
		res := readSSE(t, resp.Body)
		resp.Body.Close()
		cached := res.usage["prompt_tokens_details"].(map[string]any)["cached_tokens"].(float64)
		if (cached > 0) != wantCached {
			t.Fatalf("request %d: cached = %v", i, cached)
		}
	}
}

func TestContextLengthExceeded(t *testing.T) {
	_, srv := startBackend(t, fastProfile())
	resp := post(t, context.Background(), srv.URL, `{"messages":[{"role":"user","content":"x"}],"max_tokens":40000}`)
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("status %d, want 400", resp.StatusCode)
	}
}

func TestMetricsNames(t *testing.T) {
	_, srv := startBackend(t, fastProfile())
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, name := range []string{"vllm:num_requests_running", "vllm:num_requests_waiting",
		"vllm:kv_cache_usage_perc", "vllm:prefix_cache_hits_total", "mock_requests_cancelled_total"} {
		if !bytes.Contains(body, []byte(name+`{model_name="m"}`)) {
			t.Errorf("metric %s missing", name)
		}
	}
}

// TestRealTimeMatchesVirtualTime runs the short scenario at concurrency 8 over HTTP and compares
// with the virtual-time engine. Takes a few seconds.
func TestRealTimeMatchesVirtualTime(t *testing.T) {
	if testing.Short() {
		t.Skip("real-time run")
	}
	p := engine.A100_35B
	_, srv := startBackend(t, p)
	const conc, total = 8, 24
	sc := calib.Scenario{Name: "short", Concurrency: conc, Requests: total, Lengths: calib.LengthsFor("short")}
	virtual := calib.Run(p, sc, 1)

	prompt := strings.Repeat("a", 4*(512-4-2)) // 512 prompt tokens incl. message overhead and role marker
	body := fmt.Sprintf(`{"messages":[{"role":"u","content":%q}],"stream":true,"mock":{"output_tokens":256}}`, prompt)
	var mu sync.Mutex
	var ttft, tpot []float64
	jobs := make(chan struct{}, total)
	for range total {
		jobs <- struct{}{}
	}
	close(jobs)
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: conc}}
	defer client.CloseIdleConnections()
	var ready, wg sync.WaitGroup
	ready.Add(conc)
	goCh := make(chan struct{})
	for range conc {
		wg.Go(func() {
			ready.Done()
			<-goCh
			for range jobs {
				start := time.Now()
				req, _ := http.NewRequestWithContext(context.Background(), "POST", srv.URL+"/v1/chat/completions", strings.NewReader(body))
				resp, err := client.Do(req)
				if err != nil {
					t.Error(err)
					return
				}
				sc := bufio.NewScanner(resp.Body)
				var first, last time.Time
				n := 0
				for sc.Scan() {
					if strings.Contains(sc.Text(), `"content":" `) {
						if n == 0 {
							first = time.Now()
						}
						last = time.Now()
						n++
					}
				}
				resp.Body.Close()
				mu.Lock()
				ttft = append(ttft, float64(first.Sub(start))/1e6)
				tpot = append(tpot, float64(last.Sub(first))/1e6/float64(n-1))
				mu.Unlock()
			}
		})
	}
	ready.Wait()
	close(goCh)
	wg.Wait()
	gotTTFT, gotTPOT := calib.Percentile(ttft, 50), calib.Percentile(tpot, 50)
	t.Logf("TTFT p50 real %.0f virtual %.0f ms; TPOT p50 real %.2f virtual %.2f ms",
		gotTTFT, virtual.TTFTp50, gotTPOT, virtual.TPOTp50)
	if rel(gotTPOT, virtual.TPOTp50) > 0.10 || rel(gotTTFT, virtual.TTFTp50) > 0.15 {
		t.Fatal("real-time mock deviates from the virtual-time engine")
	}
}

func rel(a, b float64) float64 {
	d := a/b - 1
	if d < 0 {
		return -d
	}
	return d
}

func FuzzPrompt(f *testing.F) {
	f.Add([]byte(`"hello"`))
	f.Add([]byte(`[{"type":"text","text":"a"},{"type":"image_url"}]`))
	f.Add([]byte(`null`))
	f.Fuzz(func(t *testing.T, content []byte) {
		text, n := prompt([]chatMessage{{Role: "user", Content: content}})
		if n < perMessageTokens || n != perMessageTokens+countTokens(text) {
			t.Fatalf("tokens %d for %q", n, text)
		}
		_ = blockHashes(text, 16)
	})
}
