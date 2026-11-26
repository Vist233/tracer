package main

import (
	"net/http"
	"net/http/httptest"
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
