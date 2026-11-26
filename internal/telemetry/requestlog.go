package telemetry

import (
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// RequestLog appends one JSON line per request to a daily file (requests-YYYY-MM-DD.jsonl).
// Write only enqueues: one background goroutine owns the file, batches writes, rotates at the
// day boundary, gzips finished days and deletes files older than keepDays. The request path never
// waits for a disk; when the queue is full the line is dropped and counted (D-43).
//
// Several processes may share the directory (a rolling restart: the old one drains while the new one
// serves). So a write never splits a line (an O_APPEND write is placed whole), a day is compressed only
// when it is two days old (no process can still be writing it), and a file is claimed by renaming it
// before it is compressed, so two processes never compress it twice (BUG-34).
type RequestLog struct {
	dir      string
	keepDays int
	now      func() time.Time
	ch       chan []byte
	dropped  *Counter
	written  *Counter
	done     chan struct{}
	mu       sync.RWMutex // Write holds it shared, Close exclusively: no send after close
	closed   bool
	gzipWait sync.WaitGroup
}

// NewRequestLog starts the writer. dir "" returns a log that drops everything silently (counted as
// written so tests and local runs need no disk).
func NewRequestLog(dir string, queue, keepDays int, now func() time.Time, reg *Registry) (*RequestLog, error) {
	l := &RequestLog{
		dir: dir, keepDays: keepDays, now: now,
		ch:      make(chan []byte, queue),
		dropped: reg.Counter("llmgw_request_log_dropped_total", "Request log lines dropped because the queue was full."),
		written: reg.Counter("llmgw_request_log_lines_total", "Request log lines written."),
		done:    make(chan struct{}),
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, err
		}
	}
	go l.run()
	return l, nil
}

// Write queues one line (without the trailing newline). Never blocks. A line written after Close
// (a request still finishing past the drain deadline) is dropped and counted (BUG-9).
func (l *RequestLog) Write(line []byte) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.closed {
		l.dropped.Inc()
		return
	}
	select {
	case l.ch <- line:
	default:
		l.dropped.Inc()
	}
}

// Close flushes queued lines and stops the writer. Safe to call more than once.
func (l *RequestLog) Close() {
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.ch)
	}
	l.mu.Unlock()
	<-l.done
	l.gzipWait.Wait()
}

func (l *RequestLog) run() {
	defer close(l.done)
	var (
		f    *os.File
		buf  []byte // whole lines only
		day  string
		tick = time.NewTicker(time.Second)
	)
	defer tick.Stop()
	flush := func() {
		if f != nil && len(buf) > 0 {
			f.Write(buf) // one write: another process's lines go before or after, never inside
		}
		buf = buf[:0]
	}
	// closeFile only closes: today's file stays plain so a restart on the same day keeps appending
	// to it. Finished days are compressed by compressOld two days later.
	closeFile := func() {
		if f != nil {
			flush()
			f.Close()
			f = nil
		}
	}
	defer closeFile()
	for {
		select {
		case line, ok := <-l.ch:
			if !ok {
				return
			}
			if l.dir == "" {
				l.written.Inc()
				continue
			}
			today := l.now().UTC().Format("2006-01-02")
			if today != day {
				closeFile()
				day = today
				var err error
				f, err = os.OpenFile(filepath.Join(l.dir, "requests-"+day+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
				if err != nil {
					l.dropped.Inc()
					f = nil
					day = ""
					continue
				}
				l.prune()
				l.compressOld(day)
			}
			if len(buf)+len(line)+1 > maxBatch {
				flush()
			}
			buf = append(append(buf, line...), '\n')
			l.written.Inc()
		case <-tick.C:
			flush() // at most one second of lines in memory
		}
	}
}

// prune deletes log files older than keepDays.
func (l *RequestLog) prune() {
	cutoff := l.now().UTC().AddDate(0, 0, -l.keepDays).Format("2006-01-02")
	entries, _ := os.ReadDir(l.dir)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, n := range names {
		if !strings.HasPrefix(n, "requests-") {
			continue
		}
		if d := dayOf(n); d != "" && d < cutoff {
			os.Remove(filepath.Join(l.dir, n))
		}
	}
}

// maxBatch is the most written at once; a longer line is written alone, still whole.
const maxBatch = 64 << 10

// dayOf is the date in a log file name, "" if it has none.
func dayOf(name string) string {
	const p = "requests-"
	if !strings.HasPrefix(name, p) || len(name) < len(p)+10 {
		return ""
	}
	return name[len(p) : len(p)+10]
}

// compressOld gzips, in the background, every plain day file at least two days older than today. Yesterday is left alone: a process that has not written since midnight
// still has it open.
func (l *RequestLog) compressOld(today string) {
	t, err := time.Parse("2006-01-02", today)
	if err != nil {
		return
	}
	before := t.AddDate(0, 0, -1).Format("2006-01-02")
	entries, _ := os.ReadDir(l.dir)
	for _, e := range entries {
		n := e.Name()
		// A claim is another process's work in progress (or a crash's leftover, still readable): never taken over.
		if d := dayOf(n); d == "" || d >= before || !strings.HasSuffix(n, ".jsonl") {
			continue
		}
		// Claim it: a rename is atomic, so of two processes exactly one gets the file.
		claimed := filepath.Join(l.dir, "requests-"+dayOf(n)+".jsonl.claim."+strconv.Itoa(os.Getpid())+"."+strconv.FormatInt(l.now().UnixNano(), 36))
		if os.Rename(filepath.Join(l.dir, n), claimed) != nil {
			continue
		}
		gz := filepath.Join(l.dir, "requests-"+dayOf(n)+".jsonl.gz")
		l.gzipWait.Add(1)
		go func() { defer l.gzipWait.Done(); gzipFile(claimed, gz) }()
	}
}

// gzipFile compresses a finished day file into dst and removes it. If dst already exists it appends a
// new gzip member (gzip readers read concatenated members), so nothing is overwritten.
func gzipFile(name, dst string) {
	in, err := os.Open(name)
	if err != nil {
		return
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		return
	}
	zw := gzip.NewWriter(out)
	_, err = io.Copy(zw, in)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		os.Remove(name)
	}
}
