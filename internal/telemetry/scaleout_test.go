package telemetry

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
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

// R13: a crash's leftover claim file was never compressed; claims older than a day must be reclaimed and
// compressed, while a recent claim belonging to a live process is left alone.
func TestR13StaleClaimIsCompressedAndFreshClaimIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	staleTime := now.Add(-25 * time.Hour)
	freshTime := now.Add(-1 * time.Hour)
	staleName := filepath.Join(dir, "requests-2026-11-20.jsonl.claim.99999."+strconv.FormatInt(staleTime.UnixNano(), 36))
	freshName := filepath.Join(dir, "requests-2026-11-21.jsonl.claim.99998."+strconv.FormatInt(freshTime.UnixNano(), 36))
	if err := os.WriteFile(staleName, []byte("{\"stale\":true}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshName, []byte("{\"fresh\":true}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	l, err := NewRequestLog(dir, 16, 14, func() time.Time { return now }, NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	l.Write([]byte(`{"today":true}`))
	l.Close()

	if _, err := os.Stat(staleName); !os.IsNotExist(err) {
		t.Fatal("stale claim older than a day was not removed after compression")
	}
	if got := readGz(t, filepath.Join(dir, "requests-2026-11-20.jsonl.gz")); got != "{\"stale\":true}\n" {
		t.Fatalf("compressed stale claim: %q", got)
	}
	if _, err := os.Stat(freshName); err != nil {
		t.Fatal("fresh claim less than a day old was touched")
	}
}

// R13: lines are counted as written only after f.Write succeeds; write errors increment writeErrs instead.
func TestR13WriteErrorsAreCountedAndNotMarkedWritten(t *testing.T) {
	dir := t.TempDir()
	reg := NewRegistry()
	l := &RequestLog{
		dir:       dir,
		keepDays:  14,
		now:       func() time.Time { return time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC) },
		ch:        make(chan []byte, 16),
		dropped:   reg.Counter("tracer_request_log_dropped_total", "dropped"),
		written:   reg.Counter("tracer_request_log_lines_total", "written"),
		writeErrs: reg.Counter("tracer_request_log_write_errors_total", "write errors"),
		writeFile: func(*os.File, []byte) (int, error) { return 0, io.ErrShortWrite },
		done:      make(chan struct{}),
	}
	go l.run()
	l.Write([]byte(`{"n":1}`))
	l.Write([]byte(`{"n":2}`))
	l.Close()
	if l.written.Value() != 0 {
		t.Fatalf("failed write counted as written: %d", l.written.Value())
	}
	if l.writeErrs.Value() != 2 {
		t.Fatalf("writeErrs = %d, want 2", l.writeErrs.Value())
	}
}

// A crash half way through a compression leaves half a gzip member. Anything appended after it is unreadable
// (a reader stops at the broken member), so a later compression of the same day, such as a stale claim taken
// over (R13), must never append to an existing .gz: it leaves the file as it is and writes a whole file of its
// own (found in the review of R13; failed first).
func TestACompressionNeverAppendsAfterAHalfMember(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	half := []byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff, 0x4a, 0x2b} // a member cut short by the crash
	old := filepath.Join(dir, "requests-2026-11-20.jsonl.gz")
	if err := os.WriteFile(old, half, 0o640); err != nil {
		t.Fatal(err)
	}
	claim := filepath.Join(dir, "requests-2026-11-20.jsonl.claim.99999."+strconv.FormatInt(now.Add(-25*time.Hour).UnixNano(), 36))
	if err := os.WriteFile(claim, []byte("{\"kept\":true}\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	l, err := NewRequestLog(dir, 16, 14, func() time.Time { return now }, NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	l.Write([]byte(`{"today":true}`)) // opening today's file starts the compression of old days
	l.Close()
	if b, _ := os.ReadFile(old); !bytes.Equal(b, half) {
		t.Fatalf("the existing .gz was changed: %d bytes, was %d", len(b), len(half))
	}
	if _, err := os.Stat(claim); !os.IsNotExist(err) {
		t.Fatal("the claim was not compressed")
	}
	got, _ := filepath.Glob(filepath.Join(dir, "requests-2026-11-20-*.jsonl.gz"))
	if len(got) != 1 || readGz(t, got[0]) != "{\"kept\":true}\n" {
		t.Fatalf("the claim's lines are not in a whole file of their own: %v", got)
	}
}
