package server

import (
	"context"
	"math"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/reqctx"
)

func TestP99Since(t *testing.T) {
	buckets := []float64{0, 0.001, 0.01, 0.1, math.Inf(1)} // 3 finite buckets and one open one
	for _, tc := range []struct {
		prev, counts []uint64
		want         time.Duration
	}{
		{nil, []uint64{0, 0, 0, 0}, 0},
		{nil, []uint64{100, 0, 0, 0}, time.Millisecond},                        // all under 1 ms
		{nil, []uint64{98, 2, 0, 0}, 10 * time.Millisecond},                    // the 99th is in the second bucket
		{[]uint64{98, 0, 0, 0}, []uint64{98, 0, 5, 0}, 100 * time.Millisecond}, // only what happened since counts
		{nil, []uint64{0, 0, 0, 7}, 100 * time.Millisecond},                    // the open bucket reports its lower bound
		{[]uint64{5, 5, 5, 5}, []uint64{3, 5, 5, 5}, time.Millisecond},         // a reset histogram is read as new counts
	} {
		if got := p99Since(tc.prev, tc.counts, buckets); got != tc.want {
			t.Errorf("prev %v counts %v: %v, want %v", tc.prev, tc.counts, got, tc.want)
		}
	}
}

func TestGuardHysteresis(t *testing.T) {
	g := &guard{limit: 20 * time.Millisecond}
	for _, step := range []struct {
		p99  time.Duration
		want bool
	}{{5 * time.Millisecond, false}, {25 * time.Millisecond, false}, {15 * time.Millisecond, false}, {25 * time.Millisecond, false},
		{25 * time.Millisecond, true}, {15 * time.Millisecond, true}, {9 * time.Millisecond, false}, {15 * time.Millisecond, false}} {
		if g.decide(step.p99); g.shedding.Load() != step.want {
			t.Fatalf("after %v: shedding %v, want %v", step.p99, !step.want, step.want)
		}
	}
}

// While the guard sheds, a request is refused before the key, the body or the handler (cheap), with 503 and
// Retry-After; the refusals are counted; when it stops, requests are served again.
func TestShedRefusesBeforeAnyWork(t *testing.T) {
	var called atomic.Int64
	cfg := testConfig()
	cfg.Limits.MaxSchedDelay = 0 // no sampler: the test sets the decision
	h := start(t, cfg, handlerFunc(func(_ context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) {
		called.Add(1)
		rc.Finish()
		w.Write([]byte("ok"))
	}))
	h.s.guard = &guard{limit: time.Second} // before the first request: the request orders it
	h.s.guard.shedding.Store(true)
	resp := h.post(t, strings.Repeat("x", 1000))
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" || errorCode(t, resp) != "overloaded" || called.Load() != 0 {
		t.Fatalf("while shedding: %d, handler called %d times", resp.StatusCode, called.Load())
	}
	if _, _, n := h.s.Overload(); n != 1 {
		t.Fatalf("shed count %d", n)
	}
	h.s.guard.shedding.Store(false)
	if resp := h.post(t, "{}"); resp.StatusCode != 200 || called.Load() != 1 {
		t.Fatalf("after shedding: %d", resp.StatusCode)
	}
}

// The signal itself: with the CPU taken by busy goroutines (one P, many spinners), the sampled wait rises above
// the limit and the guard sheds; when the spinners stop, it falls and the guard stops shedding.
func TestGuardSeesASaturatedCPU(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	g := &guard{limit: 5 * time.Millisecond}
	g.sample()
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for x := 0; !stop.Load(); x++ {
			}
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for !g.shedding.Load() && time.Now().Before(deadline) {
		time.Sleep(guardPeriod)
		g.sample()
	}
	stop.Store(true)
	wg.Wait()
	if !g.shedding.Load() {
		t.Fatalf("20 spinners on one CPU: p99 wait %v, not above %v", time.Duration(g.p99.Load()), g.limit)
	}
	t.Logf("saturated: p99 wait %v", time.Duration(g.p99.Load()))
	deadline = time.Now().Add(5 * time.Second)
	for g.shedding.Load() && time.Now().Before(deadline) {
		time.Sleep(guardPeriod)
		g.sample()
	}
	if g.shedding.Load() {
		t.Fatalf("idle again: p99 wait %v, still shedding", time.Duration(g.p99.Load()))
	}
}

func TestPeripheralServerMethodsAndAccessors(t *testing.T) {
	// New validation errors.
	if _, err := New(Options{Config: testConfig()}); err == nil {
		t.Fatal("New accepted nil Chat")
	}
	badCfg := testConfig()
	badCfg.TrustedProxies = []string{"not-a-cidr"}
	if _, err := New(Options{Config: badCfg, Chat: echo}); err == nil {
		t.Fatal("New accepted invalid TrustedProxies")
	}

	// Guard off: Overload() returns all zeros; Shutdown() twice is idempotent; nil Admin/Models return 404;
	// wrong HTTP methods return 405 with Allow header.
	cfg := testConfig()
	cfg.Limits.MaxSchedDelay = 0
	s, err := New(Options{Config: cfg, Chat: echo})
	if err != nil {
		t.Fatal(err)
	}
	if shedding, p99, shed := s.Overload(); shedding || p99 != 0 || shed != 0 {
		t.Fatalf("guard off Overload() = %v %v %d", shedding, p99, shed)
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	pub, adm, _ := s.Addrs()

	resp, err := http.Get("http://" + adm + "/admin/accounts")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("nil Admin status = %d, want 404", resp.StatusCode)
	}

	resp, err = http.Get("http://" + pub + pathModels)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 404 {
		t.Fatalf("nil Models status = %d, want 404", resp.StatusCode)
	}

	resp, err = http.Get("http://" + pub + pathChat)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 405 || resp.Header.Get("Allow") != http.MethodPost {
		t.Fatalf("GET chat: %d Allow=%q", resp.StatusCode, resp.Header.Get("Allow"))
	}

	resp, err = http.Post("http://"+pub+pathModels, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 405 || resp.Header.Get("Allow") != http.MethodGet {
		t.Fatalf("POST models: %d Allow=%q", resp.StatusCode, resp.Header.Get("Allow"))
	}

	// trackingWriter.Unwrap exposes the underlying ResponseWriter.
	tw := &trackingWriter{ResponseWriter: nil, rc: reqctx.New("id", time.Now())}
	if tw.Unwrap() != nil {
		t.Fatal("Unwrap mismatch")
	}

	if err := s.Shutdown(); err != nil {
		t.Fatalf("first Shutdown: %v", err)
	}
	if err := s.Shutdown(); err != nil {
		t.Fatalf("second Shutdown: %v", err)
	}
}
