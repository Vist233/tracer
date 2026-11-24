package telemetry

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExpositionGolden(t *testing.T) {
	r := NewRegistry()
	r.CounterVec("llmgw_requests_total", "Requests by status class.", "class").With("2xx").Add(3)
	r.CounterVec("llmgw_requests_total", "Requests by status class.", "class").With("5xx").Inc()
	r.Gauge("llmgw_open_streams", "Open streams.").Set(2)
	r.GaugeFunc("llmgw_goroutines", "Goroutines.", func() float64 { return 7 })
	h := r.HistogramVec("llmgw_ttft_seconds", "TTFT.", []float64{0.5, 2}, "stream")
	h.With("true").Observe(100 * time.Millisecond)
	h.With("true").Observe(2 * time.Second) // exactly on the edge counts as within it
	h.With("true").Observe(3 * time.Second)
	r.Counter("llmgw_unused_total", "Never touched.") // series exists with value 0

	var b bytes.Buffer
	if err := r.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	want := `# HELP llmgw_requests_total Requests by status class.
# TYPE llmgw_requests_total counter
llmgw_requests_total{class="2xx"} 3
llmgw_requests_total{class="5xx"} 1
# HELP llmgw_open_streams Open streams.
# TYPE llmgw_open_streams gauge
llmgw_open_streams 2
# HELP llmgw_goroutines Goroutines.
# TYPE llmgw_goroutines gauge
llmgw_goroutines 7
# HELP llmgw_ttft_seconds TTFT.
# TYPE llmgw_ttft_seconds histogram
llmgw_ttft_seconds_bucket{stream="true",le="0.5"} 1
llmgw_ttft_seconds_bucket{stream="true",le="2"} 2
llmgw_ttft_seconds_bucket{stream="true",le="+Inf"} 3
llmgw_ttft_seconds_sum{stream="true"} 5.1
llmgw_ttft_seconds_count{stream="true"} 3
# HELP llmgw_unused_total Never touched.
# TYPE llmgw_unused_total counter
llmgw_unused_total 0
`
	if b.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}

func TestWithinAtPromiseEdges(t *testing.T) {
	r := NewRegistry()
	h := r.Histogram("ttft", "x", BucketsTTFT)
	for _, ms := range []int{100, 1999, 2000, 2001, 5000} {
		h.Observe(time.Duration(ms) * time.Millisecond)
	}
	if n, ok := h.Within(2); !ok || n != 3 {
		t.Fatalf("within 2s = %d %v, want 3", n, ok)
	}
	tp := r.Histogram("tpot", "x", BucketsTPOT)
	tp.Observe(33 * time.Millisecond)
	tp.Observe(34 * time.Millisecond)
	if n, ok := tp.Within(0.033); !ok || n != 1 {
		t.Fatalf("within 33ms = %d %v", n, ok)
	}
}

func TestConcurrentObserve(t *testing.T) {
	r := NewRegistry()
	h := r.Histogram("h", "x", BucketsGap)
	c := r.CounterVec("c", "x", "k")
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 10000; i++ {
				h.Observe(time.Millisecond)
				c.With("a").Inc()
			}
		}()
	}
	go func() { var b bytes.Buffer; r.WriteText(&b) }() // exposition while observing
	wg.Wait()
	if _, _, n := h.Snapshot(); n != 80000 || c.With("a").Value() != 80000 {
		t.Fatalf("lost updates: %d %d", n, c.With("a").Value())
	}
}

func TestLabelEscaping(t *testing.T) {
	r := NewRegistry()
	r.CounterVec("c", "x", "v").With(`a"b\c` + "\n").Inc()
	var b bytes.Buffer
	r.WriteText(&b)
	if !strings.Contains(b.String(), `c{v="a\"b\\c\n"} 1`) {
		t.Fatalf("escaping: %s", b.String())
	}
}

func TestRequestLogRotatesGzipsAndPrunes(t *testing.T) {
	dir := t.TempDir()
	// An old file that must be pruned, and one inside the window that must stay.
	os.WriteFile(filepath.Join(dir, "requests-2026-01-01.jsonl.gz"), []byte("x"), 0o640)
	os.WriteFile(filepath.Join(dir, "requests-2026-11-20.jsonl.gz"), []byte("x"), 0o640)
	var day atomic.Int64
	day.Store(time.Date(2026, 11, 24, 23, 59, 0, 0, time.UTC).Unix())
	now := func() time.Time { return time.Unix(day.Load(), 0) }
	l, err := NewRequestLog(dir, 16, 14, now, NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	l.Write([]byte(`{"id":"a"}`))
	waitLines(t, l, 1)
	day.Add(120) // past midnight
	l.Write([]byte(`{"id":"b"}`))
	l.Close()

	if _, err := os.Stat(filepath.Join(dir, "requests-2026-01-01.jsonl.gz")); !os.IsNotExist(err) {
		t.Fatal("old file not pruned")
	}
	if _, err := os.Stat(filepath.Join(dir, "requests-2026-11-20.jsonl.gz")); err != nil {
		t.Fatal("file inside the window deleted")
	}
	if got := readGz(t, filepath.Join(dir, "requests-2026-11-24.jsonl.gz")); got != "{\"id\":\"a\"}\n" {
		t.Fatalf("day 1: %q", got)
	}
	// Today's file stays plain across a restart; a second run on the same day appends to it.
	l2, _ := NewRequestLog(dir, 16, 14, now, NewRegistry())
	l2.Write([]byte(`{"id":"c"}`))
	l2.Close()
	if b, _ := os.ReadFile(filepath.Join(dir, "requests-2026-11-25.jsonl")); string(b) != "{\"id\":\"b\"}\n{\"id\":\"c\"}\n" {
		t.Fatalf("day 2 after restart: %q", b)
	}
}

func TestGzipAppendsInsteadOfOverwriting(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "requests-2026-11-01.jsonl")
	os.WriteFile(name, []byte("morning\n"), 0o640)
	gzipFile(name)
	os.WriteFile(name, []byte("evening\n"), 0o640) // e.g. written after a restart
	gzipFile(name)
	if got := readGz(t, name+".gz"); got != "morning\nevening\n" {
		t.Fatalf("got %q", got)
	}
}

func waitLines(t *testing.T, l *RequestLog, n uint64) {
	deadline := time.Now().Add(2 * time.Second)
	for l.written.Value() < n {
		if time.Now().After(deadline) {
			t.Fatal("line not written")
		}
		time.Sleep(time.Millisecond)
	}
}

func readGz(t *testing.T, name string) string {
	t.Helper()
	f, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(zr)
	return string(b)
}

func TestRequestLogFullQueueDropsInsteadOfBlocking(t *testing.T) {
	reg := NewRegistry()
	l := &RequestLog{ch: make(chan []byte, 1), dropped: reg.Counter("d", "x"), written: reg.Counter("w", "x")}
	l.Write([]byte("1")) // fills the queue; no writer is running
	done := make(chan struct{})
	go func() { l.Write([]byte("2")); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Write blocked on a full queue")
	}
	if l.dropped.Value() != 1 {
		t.Fatalf("dropped = %d", l.dropped.Value())
	}
}

func BenchmarkObserve(b *testing.B) {
	h := NewRegistry().Histogram("h", "x", BucketsTTFT)
	b.ReportAllocs()
	for b.Loop() {
		h.Observe(1500 * time.Millisecond)
	}
}

func BenchmarkCounterInc(b *testing.B) {
	c := NewRegistry().Counter("c", "x")
	b.ReportAllocs()
	for b.Loop() {
		c.Inc()
	}
}
