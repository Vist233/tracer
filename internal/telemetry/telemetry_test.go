package telemetry

import (
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestExpositionGolden(t *testing.T) {
	r := NewRegistry()
	r.CounterVec("tracer_requests_total", "Requests by status class.", "class").With("2xx").Add(3)
	r.CounterVec("tracer_requests_total", "Requests by status class.", "class").With("5xx").Inc()
	r.Gauge("tracer_open_streams", "Open streams.").Set(2)
	r.GaugeFunc("tracer_goroutines", "Goroutines.", func() float64 { return 7 })
	h := r.HistogramVec("tracer_ttft_seconds", "TTFT.", []float64{0.5, 2}, "stream")
	h.With("true").Observe(100 * time.Millisecond)
	h.With("true").Observe(2 * time.Second) // exactly on the edge counts as within it
	h.With("true").Observe(3 * time.Second)
	r.Counter("tracer_unused_total", "Never touched.") // series exists with value 0

	var b bytes.Buffer
	if err := r.WriteText(&b); err != nil {
		t.Fatal(err)
	}
	want := `# HELP tracer_requests_total Requests by status class.
# TYPE tracer_requests_total counter
tracer_requests_total{class="2xx"} 3
tracer_requests_total{class="5xx"} 1
# HELP tracer_open_streams Open streams.
# TYPE tracer_open_streams gauge
tracer_open_streams 2
# HELP tracer_goroutines Goroutines.
# TYPE tracer_goroutines gauge
tracer_goroutines 7
# HELP tracer_ttft_seconds TTFT.
# TYPE tracer_ttft_seconds histogram
tracer_ttft_seconds_bucket{stream="true",le="0.5"} 1
tracer_ttft_seconds_bucket{stream="true",le="2"} 2
tracer_ttft_seconds_bucket{stream="true",le="+Inf"} 3
tracer_ttft_seconds_sum{stream="true"} 5.1
tracer_ttft_seconds_count{stream="true"} 3
# HELP tracer_unused_total Never touched.
# TYPE tracer_unused_total counter
tracer_unused_total 0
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
	// Yesterday stays plain: another process may still write it (BUG-34); it is compressed two days later.
	if b, _ := os.ReadFile(filepath.Join(dir, "requests-2026-11-24.jsonl")); string(b) != "{\"id\":\"a\"}\n" {
		t.Fatalf("day 1: %q", b)
	}
	// Today's file stays plain across a restart; a second run on the same day appends to it.
	l2, _ := NewRequestLog(dir, 16, 14, now, NewRegistry())
	l2.Write([]byte(`{"id":"c"}`))
	l2.Close()
	if b, _ := os.ReadFile(filepath.Join(dir, "requests-2026-11-25.jsonl")); string(b) != "{\"id\":\"b\"}\n{\"id\":\"c\"}\n" {
		t.Fatalf("day 2 after restart: %q", b)
	}
	day.Add(2 * 86400)
	l3, _ := NewRequestLog(dir, 16, 14, now, NewRegistry())
	l3.Write([]byte(`{"id":"d"}`))
	l3.Close()
	if got := readGz(t, filepath.Join(dir, "requests-2026-11-24.jsonl.gz")); got != "{\"id\":\"a\"}\n" {
		t.Fatalf("day 1 two days later: %q", got)
	}
}

// A second compression of the same day neither overwrites nor appends: it gets a file of its own.
func TestGzipNeverOverwritesOrAppends(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "requests-2026-11-01.jsonl")
	os.WriteFile(name, []byte("morning\n"), 0o640)
	gzipFile(name, dir, "requests-2026-11-01", "a")
	os.WriteFile(name, []byte("evening\n"), 0o640) // e.g. written after a restart
	gzipFile(name, dir, "requests-2026-11-01", "b")
	if got := readGz(t, filepath.Join(dir, "requests-2026-11-01.jsonl.gz")); got != "morning\n" {
		t.Fatalf("first: %q", got)
	}
	if got := readGz(t, filepath.Join(dir, "requests-2026-11-01-b.jsonl.gz")); got != "evening\n" {
		t.Fatalf("second: %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.part.*")); len(left) != 0 || fileExists(name) {
		t.Fatalf("left behind: %v, plain file %v", left, fileExists(name))
	}
}

func fileExists(name string) bool { _, err := os.Stat(name); return err == nil }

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

// TestRequestLogWriteAfterClose: requests still finishing while the gateway shuts down (after the
// drain deadline) may write a line after Close. That must be dropped, never panic.
func TestRequestLogWriteAfterClose(t *testing.T) {
	for round := 0; round < 50; round++ {
		l, err := NewRequestLog("", 64, 14, time.Now, NewRegistry())
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					l.Write([]byte(`{"x":1}`))
				}
			}()
		}
		l.Close()
		wg.Wait()
	}
}

// TestConcurrentLabelCreation: new label sets are created by many goroutines at once while the
// registry is being exposed; every increment must be counted exactly once, in exactly one series.
func TestConcurrentLabelCreation(t *testing.T) {
	r := NewRegistry()
	v := r.CounterVec("c", "x", "code")
	h := r.HistogramVec("h", "x", BucketsGap, "stage")
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				var b bytes.Buffer
				r.WriteText(&b)
			}
		}
	}()
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				code := "c" + strconv.Itoa(i%50) // 50 label sets, created concurrently
				v.With(code).Inc()
				h.With(code).Observe(time.Millisecond)
			}
		}()
	}
	wg.Wait()
	close(stop)
	var total uint64
	for i := 0; i < 50; i++ {
		total += v.With("c" + strconv.Itoa(i)).Value()
	}
	if total != 16*2000 {
		t.Fatalf("counted %d, want %d", total, 16*2000)
	}
	var b bytes.Buffer
	r.WriteText(&b)
	if n := strings.Count(b.String(), "\nc{code="); n != 50 {
		t.Fatalf("%d series exposed, want 50 (a duplicate series would mean a lost race)", n)
	}
}

// BUG-95: dayOf took any 10 bytes after "requests-" without validating YYYY-MM-DD, so prune and compressOld
// deleted or renamed non-date files like requests-0000-backup.jsonl.
func TestBUG95DayOfValidatesDate(t *testing.T) {
	if got := dayOf("requests", "requests-2026-11-27.jsonl"); got != "2026-11-27" {
		t.Fatalf("valid date: got %q", got)
	}
	for _, bad := range []string{"requests-0000-backup.jsonl", "requests-2026-13-99.jsonl", "requests-short.jsonl", "other-2026-11-27.jsonl"} {
		if got := dayOf("requests", bad); got != "" {
			t.Errorf("dayOf(%q) = %q, want empty", bad, got)
		}
	}
	dir := t.TempDir()
	keep := filepath.Join(dir, "requests-0000-backup.jsonl")
	if err := os.WriteFile(keep, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	l, err := NewRequestLog(dir, 16, 14, func() time.Time { return now }, NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	l.Write([]byte(`{"ok":true}`))
	l.Close()
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("non-date file was pruned or renamed: %v", err)
	}
}

// The failure log keeps three days of the provider's words beside the request log, and each log prunes only its
// own files (owner, 2026-12-01).
func TestFailureLogKeepsThreeDaysAndOnlyItsOwnFiles(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"failures-2026-11-20.jsonl.gz", "failures-2026-11-23.jsonl.gz", "requests-2026-11-20.jsonl.gz"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	var day atomic.Int64
	day.Store(time.Date(2026, 11, 24, 23, 59, 0, 0, time.UTC).Unix())
	now := func() time.Time { return time.Unix(day.Load(), 0) }
	l, err := NewFailureLog(dir, 16, now, NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	l.Write([]byte(`{"said":"insufficient credits"}`))
	waitLines(t, l, 1)
	day.Add(120) // past midnight: the day turns and old files are pruned
	l.Write([]byte(`{"said":"x"}`))
	l.Close()
	exists := func(n string) bool { _, err := os.Stat(filepath.Join(dir, n)); return err == nil }
	if exists("failures-2026-11-20.jsonl.gz") {
		t.Error("a failure file older than three days was kept")
	}
	if !exists("failures-2026-11-23.jsonl.gz") || !exists("requests-2026-11-20.jsonl.gz") {
		t.Error("the failure log deleted a file inside its window, or a request log file")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "failures-2026-11-24.jsonl")); string(b) != "{\"said\":\"insufficient credits\"}\n" {
		t.Fatalf("failure file: %q", b)
	}
}
