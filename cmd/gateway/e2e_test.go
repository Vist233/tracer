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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"llmgateway/internal/protocol"
)

var (
	e2ePublic = os.Getenv("LLMGW_E2E_PUBLIC")
	e2eOps    = os.Getenv("LLMGW_E2E_OPS")
	e2eMock   = os.Getenv("LLMGW_E2E_MOCK_ADMIN")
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
	heap0, gor0 := gauge(t, "llmgw_heap_objects_bytes"), gauge(t, "llmgw_goroutines")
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
	for gauge(t, "llmgw_open_streams") < n {
		if time.Now().After(deadline) {
			t.Fatalf("only %v streams open", gauge(t, "llmgw_open_streams"))
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(time.Second)
	heap1, gor1 := gauge(t, "llmgw_heap_objects_bytes"), gauge(t, "llmgw_goroutines")
	t.Logf("%d open streams: heap +%.1f KB per stream, goroutines +%.2f per stream (target < 100 KB)",
		n, (heap1-heap0)/n/1024, (gor1-gor0)/n)
	cancel()
	wg.Wait()
}

// TestE2EZDrain sends SIGTERM while a stream is open: the stream must finish, then the gateway exits.
func TestE2EZDrain(t *testing.T) {
	e2eSkip(t)
	pid, err := strconv.Atoi(os.Getenv("LLMGW_E2E_GATEWAY_PID"))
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
