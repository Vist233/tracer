//go:build e2e

package main

// End-to-end tests against real processes started by scripts/e2e.sh (make e2e): the gateway binary
// in front of the mockllm binary (calibrated A100 engine). Run in source order; the drain test is
// last because it stops the gateway.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
)

var (
	e2ePublic = os.Getenv("TRACER_E2E_PUBLIC")
	e2eOps    = os.Getenv("TRACER_E2E_OPS")
	e2eMock   = os.Getenv("TRACER_E2E_MOCK_ADMIN")
)

func e2eSkip(t *testing.T) {
	if e2ePublic == "" {
		t.Skip("run through make e2e")
	}
}

func chatBody(stream bool, maxTokens int) string {
	return fmt.Sprintf(`{"model":"qwen3.6","messages":[{"role":"user","content":"Explain the gateway in one paragraph."}],"stream":%v,"max_tokens":%d}`, stream, maxTokens)
}

func mockCancelled(t *testing.T) uint64 {
	t.Helper()
	resp, err := http.Get("http://" + e2eMock + "/mock/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var rows []struct{ Cancelled uint64 }
	if err := json.NewDecoder(resp.Body).Decode(&rows); err != nil {
		t.Fatal(err)
	}
	var n uint64
	for _, r := range rows {
		n += r.Cancelled
	}
	return n
}

func gauge(t *testing.T, name string) float64 {
	v, _ := strconv.ParseFloat(metric(t, e2eOps, name), 64)
	return v
}

func TestE2EStream(t *testing.T) {
	e2eSkip(t)
	resp, err := http.Post("http://"+e2ePublic+"/v1/chat/completions", "application/json", strings.NewReader(chatBody(true, 40)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sr := protocol.NewSSEReader(resp.Body, nil)
	content, done := 0, false
	for {
		ev, err := sr.Next()
		if err != nil {
			break
		}
		if ev.Done {
			done = true
			continue
		}
		c, err := protocol.ClassifyChunk(ev.Data)
		if err != nil {
			t.Fatalf("bad event %q", ev.Data)
		}
		if c.HasUsage {
			t.Fatal("forced usage reached the client")
		}
		if c.HasContent {
			content++
		}
	}
	if resp.StatusCode != 200 || !done || content == 0 {
		t.Fatalf("status %d done %v content events %d", resp.StatusCode, done, content)
	}
}

func TestE2ENonStream(t *testing.T) {
	e2eSkip(t)
	resp, err := http.Post("http://"+e2ePublic+"/v1/chat/completions", "application/json", strings.NewReader(chatBody(false, 20)))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	c, err := protocol.ClassifyChunk(b)
	if resp.StatusCode != 200 || err != nil || !c.HasUsage || c.Usage.CompletionTokens != 20 {
		t.Fatalf("status %d usage %+v err %v body %s", resp.StatusCode, c.Usage, err, b)
	}
}

// TestE2ECancel: clients disconnect at random points; the mock must see every request cancelled.
func TestE2ECancel(t *testing.T) {
	e2eSkip(t)
	before := mockCancelled(t)
	const n = 30
	for i := 0; i < n; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+e2ePublic+"/v1/chat/completions", strings.NewReader(chatBody(true, 2000)))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		sr := protocol.NewSSEReader(resp.Body, nil)
		for k := 1 + rand.IntN(30); k > 0; k-- {
			sr.Next()
		}
		cancel()
		resp.Body.Close()
	}
	deadline := time.Now().Add(5 * time.Second)
	for mockCancelled(t)-before < n && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := mockCancelled(t) - before; got != n {
		t.Fatalf("mock saw %d of %d requests cancelled", got, n)
	}
}

// TestE2EMemoryPerStream holds N long streams open and reads the gateway's own heap and goroutine
// gauges (separate process: nothing of the client or the mock is counted).
func TestE2EMemoryPerStream(t *testing.T) {
	e2eSkip(t)
	const n = 500
	heap0, gor0 := gauge(t, "tracer_heap_objects_bytes"), gauge(t, "tracer_goroutines")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: n}}
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		time.Sleep(time.Millisecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+e2ePublic+"/v1/chat/completions", strings.NewReader(chatBody(true, 20000)))
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}()
	}
	deadline := time.Now().Add(60 * time.Second)
	for gauge(t, "tracer_open_streams") < n {
		if time.Now().After(deadline) {
			t.Fatalf("only %v streams open", gauge(t, "tracer_open_streams"))
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(time.Second)
	heap1, gor1 := gauge(t, "tracer_heap_objects_bytes"), gauge(t, "tracer_goroutines")
	t.Logf("%d open streams: heap +%.1f KB per stream, goroutines +%.2f per stream (target < 100 KB)",
		n, (heap1-heap0)/n/1024, (gor1-gor0)/n)
	cancel()
	wg.Wait()
}

func mockFaults(t *testing.T, body string) {
	t.Helper()
	resp, err := http.Post("http://"+e2eMock+"/mock/faults", "application/json", strings.NewReader(body))
	if err != nil || resp.StatusCode/100 != 2 {
		t.Fatalf("faults %s: %v %v", body, resp, err)
	}
	resp.Body.Close()
}

type e2eAnswer struct {
	status, retryAfter int
	raw, text, id      string
	done, errEvent     bool
}

func e2eAsk(t *testing.T, stream bool, tokens int) (a e2eAnswer) {
	t.Helper()
	resp, err := http.Post("http://"+e2ePublic+"/v1/chat/completions", "application/json", strings.NewReader(chatBody(stream, tokens)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	a.status, a.raw, a.id = resp.StatusCode, string(b), resp.Header.Get("X-Request-Id")
	a.retryAfter, _ = strconv.Atoi(resp.Header.Get("Retry-After"))
	sr := protocol.NewSSEReader(strings.NewReader(a.raw), nil)
	for stream {
		ev, err := sr.Next()
		if err != nil {
			break
		}
		if ev.Done {
			a.done = true
			continue
		}
		var c struct {
			Choices []struct{ Delta struct{ Content string } }
			Error   *struct{ Code string }
		}
		if json.Unmarshal(ev.Data, &c) != nil {
			t.Fatalf("bad event %q", ev.Data)
		}
		a.errEvent = a.errEvent || c.Error != nil
		for _, ch := range c.Choices {
			a.text += ch.Delta.Content
		}
	}
	return a
}

// logLine waits for the request log line of a request id.
func logLine(t *testing.T, id string) map[string]any {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		files, _ := filepath.Glob(filepath.Join(os.Getenv("TRACER_E2E_LOGS"), "requests-*.jsonl"))
		for _, f := range files {
			b, _ := os.ReadFile(f)
			for _, l := range strings.Split(string(b), "\n") {
				if strings.Contains(l, id) {
					var v map[string]any
					if json.Unmarshal([]byte(l), &v) == nil {
						return v
					}
				}
			}
		}
	}
	t.Fatalf("no log line for request %q", id)
	return nil
}

// TestE2EHabits drives the gateway through every provider habit the mock knows, with the real binaries.
func TestE2EHabits(t *testing.T) {
	e2eSkip(t)
	defer mockFaults(t, `{}`)
	const tokens = 30 // 4 bytes of text each
	for _, h := range []struct{ name, faults string }{
		{"plain", `{}`},
		{"headers early, comments, then the answer (DeepSeek waiting)", `{"early_ms":400}`},
		{"role event early, then a long prefill (BUG-17)", `{"early_ms":400,"role_early":true}`},
		{"usage on every event (Command Code)", `{"usage_every_event":true}`},
		{"several tokens in one event (Command Code)", `{"usage_every_event":true,"tokens_per_event":5}`},
		{"usage on the finish event (DeepSeek, BUG-12)", `{"usage_on_finish":true}`},
	} {
		mockFaults(t, h.faults)
		for _, stream := range []bool{true, false} {
			a := e2eAsk(t, stream, tokens)
			if a.status != 200 || stream && (!a.done || a.errEvent || len(a.text) != 4*tokens) || !stream && !json.Valid([]byte(a.raw)) {
				t.Errorf("%s stream %v: status %d done %v text %d bytes", h.name, stream, a.status, a.done, len(a.text))
			}
			if l := logLine(t, a.id); l["completion_tokens"] != float64(tokens) || l["usage_source"] != "upstream" {
				t.Errorf("%s stream %v: usage %v from %v", h.name, stream, l["completion_tokens"], l["usage_source"])
			}
		}
	}
	mockFaults(t, `{"no_finish":true}`)
	if a := e2eAsk(t, true, tokens); a.done || !a.errEvent {
		t.Errorf("a stream without an end was passed on as complete: %+v", a.done)
	}
}

// TestE2ELimitAndReset: a provider's window is used up, says until when, and opens again. The real binaries,
// real time.
func TestE2ELimitAndReset(t *testing.T) {
	e2eSkip(t)
	defer mockFaults(t, `{}`)
	until := time.Now().Add(3 * time.Second)
	mockFaults(t, fmt.Sprintf(`{"limit_until_ms":%d,"error_body":"{\"error\":{\"message\":\"You've reached your 5-hour usage limit.\",\"resetAt\":%d}}"}`, until.UnixMilli(), until.UnixMilli()))
	a := e2eAsk(t, false, 5)
	if a.status != 503 || a.retryAfter < 1 || a.retryAfter > 5 {
		t.Fatalf("status %d retry after %d", a.status, a.retryAfter)
	}
	if v := logLine(t, a.id)["attempts"].([]any)[0].(map[string]any)["verdict"]; v != "plan" {
		t.Fatalf("verdict %v", v)
	}
	before := mockRequests(t)
	for range 20 { // while it rests nothing reaches the provider
		if a := e2eAsk(t, true, 5); a.status != 503 {
			t.Fatalf("while resting: %d", a.status)
		}
	}
	if after := mockRequests(t); after != before {
		t.Fatal("requests reached a resting provider")
	}
	time.Sleep(time.Until(until.Add(1200 * time.Millisecond)))
	if a := e2eAsk(t, true, 5); a.status != 200 || !a.done {
		t.Fatalf("after the reset time: %d", a.status)
	}
}

// TestE2EBUG26: the probe after a rest is somebody's long answer. Its first content proves the place works, so
// others must not wait for its end.
func TestE2EBUG26OthersNeedNotWaitForTheProbesEnd(t *testing.T) {
	e2eSkip(t)
	defer mockFaults(t, `{}`)
	until := time.Now().Add(1500 * time.Millisecond)
	mockFaults(t, fmt.Sprintf(`{"limit_until_ms":%d,"error_body":"{\"error\":{\"message\":\"usage limit\",\"resetAt\":%d}}"}`, until.UnixMilli(), until.UnixMilli()))
	if a := e2eAsk(t, false, 5); a.status != 503 {
		t.Fatalf("limited: %d", a.status)
	}
	time.Sleep(time.Until(until.Add(1200 * time.Millisecond)))
	resp, err := http.Post("http://"+e2ePublic+"/v1/chat/completions", "application/json", strings.NewReader(chatBody(true, 600)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sr := protocol.NewSSEReader(resp.Body, nil)
	for {
		ev, err := sr.Next()
		if err != nil {
			t.Fatal("the probe ended without content")
		}
		if c, _ := protocol.ClassifyChunk(ev.Data); c.HasContent {
			break
		}
	}
	for range 5 {
		if a := e2eAsk(t, true, 5); a.status != 200 || !a.done {
			t.Fatalf("while the probe is still answering: %d", a.status)
		}
	}
}

// TestE2EBUG27: a provider that fails one request in five is still a provider. Many users at once: their
// failures overlap, and overlapping failures are not "in a row".
func TestE2EBUG27AFlakyProviderIsNotClosed(t *testing.T) {
	e2eSkip(t)
	defer mockFaults(t, `{}`)
	mockFaults(t, `{"error_rate":0.2,"error_status":503}`)
	var ok, all atomic.Int64
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			for range 15 {
				all.Add(1)
				resp, err := http.Post("http://"+e2ePublic+"/v1/chat/completions", "application/json", strings.NewReader(chatBody(true, 2)))
				if err != nil {
					t.Error(err)
					return
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				if resp.StatusCode == 200 && strings.Contains(string(b), "[DONE]") {
					ok.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if 100*ok.Load() < 65*all.Load() {
		t.Fatalf("%d of %d answered; the provider answers 80%%", ok.Load(), all.Load())
	}
	t.Logf("flaky provider: ok %d of %d", ok.Load(), all.Load())
}

// mockRequests returns the mock's request counter as text, so any change shows.
func mockRequests(t *testing.T) string {
	resp, err := http.Get("http://" + os.Getenv("TRACER_E2E_MOCK") + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "mock_requests_total") {
			return l
		}
	}
	t.Fatal("no request counter")
	return ""
}

// TestE2EZDrain sends SIGTERM while a stream is open: the stream must finish, then the gateway exits.
func TestE2EZDrain(t *testing.T) {
	e2eSkip(t)
	pid, err := strconv.Atoi(os.Getenv("TRACER_E2E_GATEWAY_PID"))
	if err != nil {
		t.Skip("no gateway pid")
	}
	time.Sleep(2 * time.Second) // let the previous test's cancelled streams settle
	resp, err := http.Post("http://"+e2ePublic+"/v1/chat/completions", "application/json", strings.NewReader(chatBody(true, 150)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sr := protocol.NewSSEReader(resp.Body, nil)
	if _, err := sr.Next(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := false
	for {
		ev, err := sr.Next()
		if err != nil {
			break
		}
		if ev.Done {
			done = true
		}
	}
	if !done {
		t.Fatal("the open stream was cut by the shutdown instead of finishing")
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := http.Get("http://" + e2ePublic + "/v1/models"); err == nil {
		t.Fatal("still accepting new connections after shutdown")
	}
}
