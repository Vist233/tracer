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
	name      string // file prefix: requests-DAY.jsonl, failures-DAY.jsonl
	dir       string
	keepDays  int
	now       func() time.Time
	ch        chan []byte
	dropped   *Counter
	written   *Counter
	writeErrs *Counter
	writeFile func(*os.File, []byte) (int, error)
	done      chan struct{}
	mu        sync.RWMutex // Write holds it shared, Close exclusively: no send after close
	closed    bool
	gzipWait  sync.WaitGroup
}

// NewRequestLog starts the writer. dir "" returns a log that drops everything silently (counted as
// written so tests and local runs need no disk).
func NewRequestLog(dir string, queue, keepDays int, now func() time.Time, reg *Registry) (*RequestLog, error) {
	return newLog(dir, "requests", "request_log", "Request log", queue, keepDays, now, reg)
}

// FailureKeepDays is how long upstream failure bodies are kept: long enough to read a refusal the
// gateway did not understand (OP-6), short because they are the provider's text (owner, 2026-12-01).
const FailureKeepDays = 3

// NewFailureLog starts a log of upstream failures with the provider's own words (failures-DAY.jsonl),
// in the same directory as the request log, kept FailureKeepDays.
func NewFailureLog(dir string, queue int, now func() time.Time, reg *Registry) (*RequestLog, error) {
	return newLog(dir, "failures", "failure_log", "Failure log", queue, FailureKeepDays, now, reg)
}

func newLog(dir, name, metric, title string, queue, keepDays int, now func() time.Time, reg *Registry) (*RequestLog, error) {
	l := &RequestLog{
		name: name, dir: dir, keepDays: keepDays, now: now,
		ch:        make(chan []byte, queue),
		dropped:   reg.Counter("tracer_"+metric+"_dropped_total", title+" lines dropped because the queue was full."),
		written:   reg.Counter("tracer_"+metric+"_lines_total", title+" lines written."),
		writeErrs: reg.Counter("tracer_"+metric+"_write_errors_total", title+" lines lost to write errors."),
		writeFile: (*os.File).Write,
		done:      make(chan struct{}),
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
		f        *os.File
		buf      []byte // whole lines only
		buffered uint64
		day      string
		tick     = time.NewTicker(time.Second)
	)
	defer tick.Stop()
	write := l.writeFile
	if write == nil {
		write = (*os.File).Write
	}
	flush := func() {
		if f != nil && len(buf) > 0 {
			if _, err := write(f, buf); err != nil { // one write: another process's lines go before or after, never inside
				l.writeErrs.Add(buffered)
			} else {
				l.written.Add(buffered)
			}
		}
		buf, buffered = buf[:0], 0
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
				f, err = os.OpenFile(filepath.Join(l.dir, l.name+"-"+day+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
				if err != nil {
					l.writeErrs.Inc()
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
			buffered++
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
		if d := dayOf(l.name, n); d != "" && d < cutoff {
			os.Remove(filepath.Join(l.dir, n))
		}
	}
}

// maxBatch is the most written at once; a longer line is written alone, still whole.
const maxBatch = 64 << 10

// dayOf is the date in a log file name, "" if it has none (BUG-95).
func dayOf(prefix, name string) string {
	p := prefix + "-"
	if !strings.HasPrefix(name, p) || len(name) < len(p)+10 {
		return ""
	}
	d := name[len(p) : len(p)+10]
	if _, err := time.Parse("2006-01-02", d); err != nil {
		return ""
	}
	return d
}

// compressOld gzips, in the background, every plain day file at least two days older than today, and any
// leftover claim file older than a day (a crash's leftover, R13). Yesterday is left alone: a process that
// has not written since midnight still has it open.
func (l *RequestLog) compressOld(today string) {
	t, err := time.Parse("2006-01-02", today)
	if err != nil {
		return
	}
	now := l.now()
	before := t.AddDate(0, 0, -1).Format("2006-01-02")
	entries, _ := os.ReadDir(l.dir)
	seq := 0
	for _, e := range entries {
		n := e.Name()
		d := dayOf(l.name, n)
		if d == "" {
			continue
		}
		switch {
		case strings.HasSuffix(n, ".jsonl"):
			if d >= before {
				continue
			}
		case strings.Contains(n, ".jsonl.claim."):
			if !staleClaim(n, e, now) {
				continue
			}
		default:
			continue
		}
		seq++
		// Claim it: a rename is atomic, so of two processes exactly one gets the file.
		id := strconv.Itoa(os.Getpid()) + "-" + strconv.Itoa(seq)
		claimed := filepath.Join(l.dir, l.name+"-"+d+".jsonl.claim."+id+"."+strconv.FormatInt(now.UnixNano(), 36))
		if os.Rename(filepath.Join(l.dir, n), claimed) != nil {
			continue
		}
		l.gzipWait.Add(1)
		go func() {
			defer l.gzipWait.Done()
			gzipFile(claimed, l.dir, l.name+"-"+d, id+"-"+strconv.FormatInt(now.UnixNano(), 36))
		}()
	}
}

// staleClaim reports whether a claim file is at least 24 hours old, reading the base-36 unix-nanosecond
// timestamp from its suffix (falling back to mtime).
func staleClaim(name string, e os.DirEntry, now time.Time) bool {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		if ns, err := strconv.ParseInt(name[i+1:], 36, 64); err == nil && ns > 0 {
			return now.Sub(time.Unix(0, ns)) >= 24*time.Hour
		}
	}
	if info, err := e.Info(); err == nil {
		return now.Sub(info.ModTime()) >= 24*time.Hour
	}
	return false
}

// gzipFile compresses a claimed day file into a file of its own and removes the claim. It writes a part
// file and links it into place only when it is whole: a crash half way leaves the claim and a stray part
// (pruned with its day), never half a gzip member inside a .gz, which would make everything after it
// unreadable. A link never replaces a file, so an existing .gz is never touched: the day's first file is
// requests-DAY.jsonl.gz, a later one requests-DAY-<id>.jsonl.gz.
func gzipFile(name, dir, day, id string) { // day is the prefixed day: requests-2026-12-01
	part := filepath.Join(dir, day+".part."+id)
	defer os.Remove(part)
	if writeGzip(name, part) != nil {
		return
	}
	for _, dst := range []string{day + ".jsonl.gz", day + "-" + id + ".jsonl.gz"} {
		if os.Link(part, filepath.Join(dir, dst)) == nil {
			os.Remove(name)
			return
		}
	}
}

func writeGzip(name, dst string) error {
	in, err := os.Open(name)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return err
	}
	zw := gzip.NewWriter(out)
	_, err = io.Copy(zw, in)
	if cerr := zw.Close(); err == nil {
		err = cerr
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}
