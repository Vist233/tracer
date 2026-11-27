package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/config"
)

// The queue end to end (D-60): the only channel answers 429 with Retry-After 1 once. With the queue the request
// waits for the rest to end and is answered (200); without it the client hears the refusal at once.
func TestQueueWaitsForTheRestInsteadOf503(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
		want int
	}{{"queue on", 5 * time.Second, 200}, {"queue off", 0, 503}} {
		t.Run(tc.name, func(t *testing.T) {
			ok := fakeUpstream(t, 0, 2)
			var calls atomic.Int64
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusTooManyRequests)
					w.Write([]byte(`{"error":{"message":"slow down","type":"rate_limit"}}`))
					return
				}
				ok.Config.Handler.ServeHTTP(w, r)
			}))
			t.Cleanup(up.Close)
			g := start(t, up.URL, func(c *config.Config) { c.Queue.MaxWait = config.D(tc.wait) })
			t0 := time.Now()
			code := callWhole(g.public, "", []byte(streamBody()))
			d := time.Since(t0)
			if code != tc.want {
				t.Fatalf("status %d after %v, want %d", code, d, tc.want)
			}
			if tc.want == 200 && d < 500*time.Millisecond {
				t.Fatalf("answered after %v: it did not wait for the rest", d)
			}
			if tc.want == 200 && metric(t, g.ops, "tracer_queued_total") != "1" {
				t.Fatal("the wait was not counted")
			}
		})
	}
}

// Clients that leave while they wait in the queue give everything back: the money held for them, their
// open-request slot and their queue place. The only channel always answers 429 with Retry-After 3, so every
// request waits; each client gives up after 700 ms.
func TestQueueLeaversGiveEverythingBackWithTheDatabase(t *testing.T) {
	url, db := pgSchema(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":{"message":"slow down","type":"rate_limit"}}`))
	}))
	t.Cleanup(up.Close)
	g := start(t, up.URL, func(c *config.Config) {
		withStoreNamed(url, "gw-q")(c)
		c.Queue.MaxWait = config.D(10 * time.Second)
	})
	key := paidAccount(t, g.admin, 1000)
	time.Sleep(1200 * time.Millisecond) // the next key reload
	var wg sync.WaitGroup
	var codes sync.Map
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "POST", "http://"+g.public+"/v1/chat/completions", strings.NewReader(streamBody()))
			req.Header.Set("Authorization", "Bearer "+key)
			code := 0
			if resp, err := http.DefaultClient.Do(req); err == nil {
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				code = resp.StatusCode
			}
			n, _ := codes.LoadOrStore(code, new(atomic.Int64))
			n.(*atomic.Int64).Add(1)
		}()
	}
	wg.Wait()
	deadline := time.Now().Add(3 * time.Second)
	for metric(t, g.ops, "tracer_queue_waiting") != "0" || metric(t, g.ops, "tracer_open_requests") != "0" {
		if time.Now().After(deadline) {
			t.Fatalf("after the clients left: waiting %s, open %s", metric(t, g.ops, "tracer_queue_waiting"), metric(t, g.ops, "tracer_open_requests"))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if metric(t, g.ops, "tracer_queued_total") == "0" {
		t.Fatal("nobody waited: the test does not exercise the queue")
	}
	g.stop()
	if balance, held, _, _ := totals(t, db); balance != 1000 || held != 0 {
		codes.Range(func(k, v any) bool { t.Logf("status %v: %d", k, v.(*atomic.Int64).Load()); return true })
		t.Fatalf("balance %d (nothing was answered: 1000), held %d after stop", balance, held)
	}
}
