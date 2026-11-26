package telemetry

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Two gateway processes on one machine share the request log directory during a rolling restart (the old one
// drains while the new one serves). Each test failed before its fix (BUG-34).

// allLines reads every line of every plain and gzipped file and checks that each one is a whole JSON object.
func allLines(t *testing.T, dir string) int {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "requests-*"))
	n := 0
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		var r io.Reader = f
		if strings.HasSuffix(name, ".gz") {
			zr, err := gzip.NewReader(f)
			if err != nil {
				t.Fatal(err)
			}
			r = zr
		}
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			var v map[string]any
			if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
				t.Fatalf("%s: a broken line (%d bytes): %v", filepath.Base(name), len(sc.Bytes()), err)
			}
			n++
		}
		f.Close()
	}
	return n
}

// BUG-34, first half: a line split over two writes interleaves with the other process's lines.
func TestBUG34TwoProcessesNeverBreakALine(t *testing.T) {
	dir := t.TempDir()
	now := func() time.Time { return time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC) }
	const perLog = 3000
	var wg sync.WaitGroup
	for p := range 2 {
		l, err := NewRequestLog(dir, perLog, 14, now, NewRegistry())
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perLog {
				pad := strings.Repeat("x", (i*7919)%9000) // lines from a few bytes to 9 KB cross the 64 KB buffer
				l.Write(fmt.Appendf(nil, `{"p":%d,"i":%d,"pad":%q}`, p, i, pad))
				if i%200 == 0 {
					time.Sleep(time.Millisecond) // let the other process write in between
				}
			}
			l.Close()
		}()
	}
	wg.Wait()
	if n := allLines(t, dir); n != 2*perLog {
		t.Fatalf("%d lines, want %d", n, 2*perLog)
	}
}

// BUG-34, second half: the process that sees midnight first compressed and removed yesterday's file while the
// other one still wrote to it; those lines were lost.
func TestBUG34ADayIsCompressedOnlyWhenNobodyWritesIt(t *testing.T) {
	dir := t.TempDir()
	var a, b atomic.Int64
	a.Store(time.Date(2026, 11, 25, 23, 59, 0, 0, time.UTC).Unix())
	b.Store(a.Load())
	la, _ := NewRequestLog(dir, 16, 14, func() time.Time { return time.Unix(a.Load(), 0) }, NewRegistry())
	lb, _ := NewRequestLog(dir, 16, 14, func() time.Time { return time.Unix(b.Load(), 0) }, NewRegistry())
	la.Write([]byte(`{"w":"a1"}`))
	lb.Write([]byte(`{"w":"b1"}`))
	waitLines(t, la, 1)
	waitLines(t, lb, 1)
	a.Add(120) // a is past midnight: it starts a new day
	la.Write([]byte(`{"w":"a2"}`))
	waitLines(t, la, 2)
	time.Sleep(50 * time.Millisecond) // let a background compression run
	lb.Write([]byte(`{"w":"b2"}`))    // b's clock is still before midnight
	lb.Close()
	la.Close()
	if n := allLines(t, dir); n != 4 {
		t.Fatalf("%d lines, want 4", n)
	}
	// Two days later one of them compresses the day; the other one at the same time does not compress it twice.
	a.Add(2 * 86400)
	b.Store(a.Load())
	la, _ = NewRequestLog(dir, 16, 14, func() time.Time { return time.Unix(a.Load(), 0) }, NewRegistry())
	lb, _ = NewRequestLog(dir, 16, 14, func() time.Time { return time.Unix(b.Load(), 0) }, NewRegistry())
	la.Write([]byte(`{"w":"a3"}`))
	lb.Write([]byte(`{"w":"b3"}`))
	la.Close()
	lb.Close()
	if n := allLines(t, dir); n != 6 {
		t.Fatalf("after compression: %d lines, want 6", n)
	}
	if _, err := os.Stat(filepath.Join(dir, "requests-2026-11-25.jsonl.gz")); err != nil {
		t.Fatal("the old day was not compressed")
	}
}
