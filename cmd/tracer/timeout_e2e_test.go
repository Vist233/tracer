package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/route"
)

// TestBUG97PublicTimeoutsFailoverEndToEnd loads a non-loopback-style production timeouts block via
// config.Load and verifies over real TCP that (1) slow-but-within-limit headers succeed on channel 1,
// (2) exceeded upstream_header fails over cleanly to channel 2 before keep_alive_after locks HTTP 200,
// and (3) concurrent slow/fast failovers remain race-free.
func TestBUG97PublicTimeoutsFailoverEndToEnd(t *testing.T) {
	var delay1 atomic.Int64 // milliseconds
	delay1.Store(45)
	var hits1, hits2 atomic.Int64

	streamHandler := func(hits *atomic.Int64, delayMs *atomic.Int64, tag string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			if delayMs != nil {
				d := time.Duration(delayMs.Load()) * time.Millisecond
				if d > 0 {
					select {
					case <-r.Context().Done():
						return
					case <-time.After(d):
					}
				}
			}
			w.Header().Set("Content-Type", "text/event-stream")
			f := w.(http.Flusher)
			_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":%q}}]}\n\n", tag)
			f.Flush()
			_, _ = fmt.Fprintf(w, "data: [DONE]\n\n")
			f.Flush()
		}
	}
	up1 := httptest.NewServer(streamHandler(&hits1, &delay1, "ch1"))
	defer up1.Close()
	up2 := httptest.NewServer(streamHandler(&hits2, nil, "ch2"))
	defer up2.Close()

	cfgPath := filepath.Join(t.TempDir(), "prod.json")
	raw := fmt.Sprintf(`{
		"listen":{"public":"127.0.0.1:0","admin":"127.0.0.1:0","ops":"127.0.0.1:0"},
		"limits":{"max_context_tokens":131072,"max_open_requests":200,"body_budget_bytes":16777216,"max_sched_delay":"0s"},
		"timeouts":{"upstream_header":"80ms","first_token":"500ms","keep_alive_after":"200ms"},
		"channels":[
			{"id":"c1","base_url":%q,"profile":"openai","models":{"m":"m1"}},
			{"id":"c2","base_url":%q,"profile":"openai","models":{"m":"m2"}}
		],
		"routing":{"m":["c1","c2"]}
	}`, up1.URL, up2.URL)
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	cfg.Timeouts.Drain = config.D(2 * time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	var pub string
	go func() {
		done <- runWithPolicy(ctx, cfg, route.Ordered, slog.New(slog.DiscardHandler), func(p, _, _ string) {
			pub = p
			close(ready)
		}, nil)
	}()
	select {
	case <-ready:
	case err := <-done:
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("shutdown: %v", err)
		}
	})

	call := func() string {
		t.Helper()
		resp, err := http.Post("http://"+pub+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("status %d body %s", resp.StatusCode, b)
		}
		return string(b)
	}

	// 1. 45 ms header delay < 80 ms upstream_header: answered directly by c1 with zero failovers.
	got1 := call()
	if !strings.Contains(got1, `"ch1"`) || hits2.Load() != 0 {
		t.Fatalf("expected direct c1 answer, got %q (hits2=%d)", got1, hits2.Load())
	}

	// 2. 140 ms header delay > 80 ms upstream_header (< 200 ms keep_alive_after): c1 times out and fails over to c2.
	delay1.Store(140)
	var wg sync.WaitGroup
	errs := make(chan string, 12)
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post("http://"+pub+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
			if err != nil {
				errs <- err.Error()
				return
			}
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != 200 || !strings.Contains(string(b), `"ch2"`) {
				errs <- fmt.Sprintf("status=%d body=%q", resp.StatusCode, b)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	if hits2.Load() != 12 {
		t.Fatalf("expected 12 failover answers on c2, got %d", hits2.Load())
	}
	_ = json.Valid
}
