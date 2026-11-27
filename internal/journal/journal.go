// Package journal keeps every request in full, encrypted, on a local disk: a side branch at the end of a
// request's flow that never affects the gateway.
//
// Hides: the queue, batching, compression, encryption, the file format, rotation, retention.
// Invariants:
//   - Write never blocks and never fails the request: when the queue is full (the disk is slower than the
//     traffic) the record is dropped and counted;
//   - one goroutine owns the files; a frame (one batch) is written whole with O_APPEND and synced, so several
//     processes may share the directory and a crash leaves at most a torn last frame, which Read skips;
//   - plaintext never reaches the disk: each frame is gzip, then AES-256-GCM with a fresh nonce.
//
// What can be lost, and why: a record lives in memory from Write until its frame is synced. It is lost when the
// queue is full (counted), when the disk write fails (counted), or when the process dies at once (kill -9, power
// loss) before the next sync (every SyncEvery, 200 ms by default): that cannot be counted. Close writes the queue
// out within its deadline.
//
// File format: segments journal-<instance>-<boot>-<YYYYMMDDHH>.seg, each a sequence of frames:
//
//	uint32 length of the rest (big endian) | uint32 CRC-32 (IEEE) of the rest | 12-byte nonce | ciphertext
//
// The plaintext of a frame is gzip(record "\n" record "\n" ...); a record is one JSON object.
package journal

import (
	"bytes"
	"compress/gzip"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Vist233/tracer/internal/telemetry"
)

// Options configure a journal.
type Options struct {
	Dir        string
	Key        []byte // 32 bytes (AES-256)
	Instance   string // this process's name, in the file names
	QueueBytes int64  // records waiting in memory, at most; default 64 MB
	SyncEvery  time.Duration
	KeepDays   int // segments older than this are deleted; 0: kept
	Now        func() time.Time
	Reg        *telemetry.Registry

	writeFile func(f *os.File, b []byte) error // tests: a slow, hung or full disk; default f.Write
}

// Journal is the writer.
type Journal struct {
	o       Options
	aead    cipher.AEAD
	boot    string
	ch      chan []byte
	queued  atomic.Int64 // bytes in ch
	mu      sync.RWMutex // Write holds it shared, Close exclusively: no send after close
	closed  bool
	done    chan struct{}
	stop    chan time.Duration
	written *telemetry.Counter
	dropped *telemetry.Counter
	errs    *telemetry.Counter

	file *os.File
	hour string
}

// frameMax bounds one batch's plaintext; sync happens earlier when the timer fires.
const frameMax = 1 << 20

// New starts the writer.
func New(o Options) (*Journal, error) {
	if len(o.Key) != 32 {
		return nil, errors.New("journal: the key must be 32 bytes")
	}
	if o.Now == nil {
		return nil, errors.New("journal: Now clock is required")
	}
	if o.QueueBytes <= 0 {
		o.QueueBytes = 64 << 20
	}
	if o.SyncEvery <= 0 {
		o.SyncEvery = 200 * time.Millisecond
	}
	if o.Instance == "" {
		o.Instance = "tracer"
	}
	if o.Reg == nil {
		o.Reg = telemetry.NewRegistry()
	}
	if o.writeFile == nil {
		o.writeFile = func(f *os.File, b []byte) error { _, err := f.Write(b); return err }
	}
	block, err := aes.NewCipher(o.Key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(o.Dir, 0o700); err != nil {
		return nil, err
	}
	j := &Journal{
		o: o, aead: aead, boot: fmt.Sprint(o.Now().UnixNano()),
		ch:      make(chan []byte, 1<<16),
		done:    make(chan struct{}),
		stop:    make(chan time.Duration, 1),
		written: o.Reg.Counter("tracer_journal_records_total", "Journal records written and synced."),
		dropped: o.Reg.Counter("tracer_journal_dropped_total", "Journal records dropped because the queue was full or the journal closed."),
		errs:    o.Reg.Counter("tracer_journal_write_errors_total", "Journal records lost to write errors."),
	}
	o.Reg.GaugeFunc("tracer_journal_queued_bytes", "Journal bytes waiting in memory.", func() float64 { return float64(j.queued.Load()) })
	go j.run()
	return j, nil
}

// Write queues one record (a JSON object, no newline). It never blocks; false means dropped (counted).
func (j *Journal) Write(rec []byte) bool {
	if j == nil {
		return false
	}
	j.mu.RLock()
	defer j.mu.RUnlock()
	n := int64(len(rec))
	if j.closed || j.queued.Add(n) > j.o.QueueBytes {
		if !j.closed {
			j.queued.Add(-n)
		}
		j.dropped.Inc()
		return false
	}
	select {
	case j.ch <- rec:
		return true
	default:
		j.queued.Add(-n)
		j.dropped.Inc()
		return false
	}
}

// Close writes what is queued, within deadline (a dead disk must not hold the shutdown), and stops the writer.
// When the writer is stuck in a write that does not return (a hung mount), Close returns a moment after the
// deadline anyway and the writer is left behind: the records it held are lost with the process.
// Safe to call more than once.
func (j *Journal) Close(deadline time.Duration) {
	if j == nil {
		return
	}
	j.mu.Lock()
	if !j.closed {
		j.closed = true
		j.stop <- deadline
		close(j.ch)
	}
	j.mu.Unlock()
	t := time.NewTimer(deadline + time.Second) // the writer gives up at deadline when it can; a second more for it
	defer t.Stop()
	select {
	case <-j.done:
	case <-t.C:
	}
}

func (j *Journal) run() {
	defer close(j.done)
	var batch bytes.Buffer
	var n int
	tick := time.NewTicker(j.o.SyncEvery)
	defer tick.Stop()
	flush := func() {
		if n > 0 {
			j.writeFrame(batch.Bytes(), n)
			batch.Reset()
			n = 0
		}
	}
	var giveUp <-chan time.Time
	for {
		select {
		case d := <-j.stop:
			t := time.NewTimer(d)
			defer t.Stop()
			giveUp = t.C
		case rec, ok := <-j.ch:
			if !ok {
				flush()
				j.closeFile()
				return
			}
			j.queued.Add(-int64(len(rec)))
			batch.Write(rec)
			batch.WriteByte('\n')
			n++
			if batch.Len() >= frameMax {
				flush()
			}
		case <-tick.C:
			flush()
			j.prune()
		case <-giveUp: // the disk does not keep up with the shutdown: count the rest as dropped
			for rec := range j.ch {
				j.queued.Add(-int64(len(rec)))
				j.dropped.Inc()
			}
			j.dropped.Add(uint64(n))
			j.closeFile()
			return
		}
	}
}

func (j *Journal) writeFrame(plain []byte, records int) {
	frame, err := seal(j.aead, plain)
	if err == nil {
		err = j.openFile()
	}
	if err == nil {
		err = j.o.writeFile(j.file, frame) // O_APPEND: placed whole
	}
	if err == nil {
		err = j.file.Sync()
	}
	if err != nil {
		j.errs.Add(uint64(records))
		j.closeFile() // reopen next time: the disk may come back
		return
	}
	j.written.Add(uint64(records))
}

func seal(aead cipher.AEAD, plain []byte) ([]byte, error) {
	var z bytes.Buffer
	zw := gzip.NewWriter(&z)
	if _, err := zw.Write(plain); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	rest := aead.Seal(nonce, nonce, z.Bytes(), nil)
	frame := make([]byte, 8, 8+len(rest))
	binary.BigEndian.PutUint32(frame[0:4], uint32(len(rest)))
	binary.BigEndian.PutUint32(frame[4:8], crc32.ChecksumIEEE(rest))
	return append(frame, rest...), nil
}

func (j *Journal) openFile() error {
	hour := j.o.Now().UTC().Format("2006010215")
	if j.file != nil && hour == j.hour {
		return nil
	}
	j.closeFile()
	name := filepath.Join(j.o.Dir, "journal-"+j.o.Instance+"-"+j.boot+"-"+hour+".seg")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	j.file, j.hour = f, hour
	return nil
}

func (j *Journal) closeFile() {
	if j.file != nil {
		_ = j.file.Close()
		j.file = nil
	}
}

// prune deletes segments whose hour is older than KeepDays.
func (j *Journal) prune() {
	if j.o.KeepDays <= 0 {
		return
	}
	cut := j.o.Now().UTC().Add(-time.Duration(j.o.KeepDays) * 24 * time.Hour).Format("2006010215")
	names, _ := filepath.Glob(filepath.Join(j.o.Dir, "journal-*.seg"))
	sort.Strings(names)
	for _, name := range names {
		base := strings.TrimSuffix(filepath.Base(name), ".seg")
		if i := strings.LastIndexByte(base, '-'); i >= 0 {
			hour := base[i+1:]
			if len(hour) == 10 {
				if _, err := time.Parse("2006010215", hour); err == nil && hour < cut {
					_ = os.Remove(name)
				}
			}
		}
	}
}
