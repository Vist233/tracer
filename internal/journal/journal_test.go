package journal

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/telemetry"
)

var testKey = bytes.Repeat([]byte{7}, 32)

func fixed(t time.Time) func() time.Time { return func() time.Time { return t } }

var t0 = time.Date(2026, 11, 27, 9, 30, 0, 0, time.UTC)

func open(t *testing.T, dir string, o Options) (*Journal, *telemetry.Registry) {
	t.Helper()
	reg := telemetry.NewRegistry()
	o.Dir, o.Key, o.Reg = dir, testKey, reg
	if o.Now == nil {
		o.Now = fixed(t0)
	}
	j, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return j, reg
}

// readAll returns every record of every segment in dir, in file name order, and how many segments were torn.
func readAll(t *testing.T, dir string, key []byte) (recs []string, torn int) {
	t.Helper()
	names, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	sort.Strings(names)
	for _, name := range names {
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := Read(f, key, func(rec []byte) error { recs = append(recs, string(rec)); return nil })
		f.Close()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if tr {
			torn++
		}
	}
	return
}

func counter(reg *telemetry.Registry, name string) string {
	var b strings.Builder
	reg.WriteText(&b)
	for _, line := range strings.Split(b.String(), "\n") {
		if strings.HasPrefix(line, name+" ") {
			return strings.TrimPrefix(line, name+" ")
		}
	}
	return ""
}

func TestRoundTrip(t *testing.T) {
	dir := t.TempDir()
	j, reg := open(t, dir, Options{SyncEvery: time.Millisecond})
	var want []string
	for i := range 3000 {
		rec := fmt.Sprintf(`{"type":"answer","id":"r%d","text":"%s"}`, i, strings.Repeat("x", i%700))
		want = append(want, rec)
		if !j.Write([]byte(rec)) {
			t.Fatalf("record %d dropped", i)
		}
	}
	j.Close(5 * time.Second)
	got, torn := readAll(t, dir, testKey)
	if torn != 0 || len(got) != len(want) {
		t.Fatalf("read %d records (%d torn segments), wrote %d", len(got), torn, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("record %d: %q, want %q", i, got[i], want[i])
		}
	}
	if c := counter(reg, "tracer_journal_records_total"); c != "3000" {
		t.Fatalf("written counter %s", c)
	}
	if j.Write([]byte(`{}`)) {
		t.Fatal("a write after Close was accepted")
	}
}

// A crash while the last frame is written leaves part of it: the reader returns every earlier record and says
// the segment was torn; it never returns a broken record.
func TestTornLastFrame(t *testing.T) {
	j, _ := open(t, t.TempDir(), Options{})
	j.Close(time.Second)
	whole, _ := seal(j.aead, []byte("{\"id\":\"a\"}\n"))
	second, _ := seal(j.aead, []byte("{\"id\":\"b\"}\n"))
	for cut := 1; cut < len(second); cut++ {
		var recs []string
		torn, err := Read(bytes.NewReader(append(append([]byte(nil), whole...), second[:cut]...)), testKey, func(r []byte) error {
			recs = append(recs, string(r))
			return nil
		})
		if err != nil || !torn || len(recs) != 1 || recs[0] != `{"id":"a"}` {
			t.Fatalf("cut at %d of %d: records %v, torn %v, err %v", cut, len(second), recs, torn, err)
		}
	}
}

func TestDamageInTheMiddleIsAnError(t *testing.T) {
	j, _ := open(t, t.TempDir(), Options{})
	j.Close(time.Second)
	a, _ := seal(j.aead, []byte("{\"id\":\"a\"}\n"))
	b, _ := seal(j.aead, []byte("{\"id\":\"b\"}\n"))
	a[len(a)-1] ^= 1
	if _, err := Read(bytes.NewReader(append(a, b...)), testKey, func([]byte) error { return nil }); err == nil {
		t.Fatal("a damaged frame followed by a good one was accepted")
	}
}

func TestWrongKey(t *testing.T) {
	dir := t.TempDir()
	j, _ := open(t, dir, Options{})
	j.Write([]byte(`{"id":"a"}`))
	j.Close(time.Second)
	names, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	f, _ := os.Open(names[0])
	defer f.Close()
	if _, err := Read(f, bytes.Repeat([]byte{8}, 32), func([]byte) error { return nil }); err != ErrKey {
		t.Fatalf("err %v, want ErrKey", err)
	}
}

// Nothing a client sent may be readable on disk without the key.
func TestNoPlaintextOnDisk(t *testing.T) {
	dir := t.TempDir()
	j, _ := open(t, dir, Options{})
	secret := "the-prompt-nobody-may-read-0123456789"
	for range 100 {
		j.Write([]byte(`{"body":"` + secret + `"}`))
	}
	j.Close(time.Second)
	names, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, name := range names {
		b, _ := os.ReadFile(name)
		if bytes.Contains(b, []byte(secret)) || bytes.Contains(b, []byte("prompt")) {
			t.Fatalf("%s holds plaintext", name)
		}
	}
}

// The gateway is never affected by the disk: a full queue drops (counted) and Write returns at once.
func TestFullQueueDropsWithoutBlocking(t *testing.T) {
	j, reg := open(t, t.TempDir(), Options{QueueBytes: 1000, SyncEvery: time.Hour})
	rec := []byte(`{"text":"` + strings.Repeat("y", 200) + `"}`)
	start := time.Now()
	var kept int
	for range 10_000 {
		if j.Write(rec) {
			kept++
		}
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("10,000 writes took %v", d)
	}
	j.Close(5 * time.Second)
	dropped := counter(reg, "tracer_journal_dropped_total")
	if kept == 10_000 || dropped == "0" || dropped == "" {
		t.Fatalf("kept %d of 10,000 with a 1,000-byte queue, dropped %s", kept, dropped)
	}
	written := counter(reg, "tracer_journal_records_total")
	if written != fmt.Sprint(kept) {
		t.Fatalf("kept %d, written %s", kept, written)
	}
}

// A disk that refuses writes loses records (counted) and nothing else; when it comes back, writing goes on.
func TestFailingDiskIsCountedAndRecovers(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := t.TempDir()
	j, reg := open(t, dir, Options{SyncEvery: 5 * time.Millisecond})
	os.Chmod(dir, 0o500)
	j.Write([]byte(`{"id":"lost"}`))
	deadline := time.Now().Add(2 * time.Second)
	for counter(reg, "tracer_journal_write_errors_total") != "1" {
		if time.Now().After(deadline) {
			t.Fatal("the failed write was not counted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	os.Chmod(dir, 0o700)
	j.Write([]byte(`{"id":"kept"}`))
	j.Close(time.Second)
	got, _ := readAll(t, dir, testKey)
	if len(got) != 1 || got[0] != `{"id":"kept"}` {
		t.Fatalf("after the disk came back: %v", got)
	}
}

// Two processes on one directory (a rolling restart) write separate segments, both whole.
func TestTwoProcessesOneDirectory(t *testing.T) {
	dir := t.TempDir()
	a, _ := open(t, dir, Options{Instance: "gw1"})
	b, _ := open(t, dir, Options{Instance: "gw2"})
	for i := range 500 {
		a.Write([]byte(fmt.Sprintf(`{"a":%d}`, i)))
		b.Write([]byte(fmt.Sprintf(`{"b":%d}`, i)))
	}
	a.Close(time.Second)
	b.Close(time.Second)
	got, torn := readAll(t, dir, testKey)
	if len(got) != 1000 || torn != 0 {
		t.Fatalf("%d records, %d torn", len(got), torn)
	}
}

func TestOldSegmentsArePruned(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "journal-gw-1-"+t0.Add(-40*24*time.Hour).Format("2006010215")+".seg")
	recent := filepath.Join(dir, "journal-gw-1-"+t0.Add(-2*24*time.Hour).Format("2006010215")+".seg")
	os.WriteFile(old, nil, 0o600)
	os.WriteFile(recent, nil, 0o600)
	j, _ := open(t, dir, Options{KeepDays: 30, SyncEvery: time.Millisecond})
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(old); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a 40-day-old segment was kept")
		}
		time.Sleep(5 * time.Millisecond)
	}
	j.Close(time.Second)
	if _, err := os.Stat(recent); err != nil {
		t.Fatal("a 2-day-old segment was deleted")
	}
}

func TestBadKey(t *testing.T) {
	if _, err := New(Options{Dir: t.TempDir(), Key: []byte("short"), Now: fixed(t0)}); err == nil {
		t.Fatal("a short key was accepted")
	}
}

func FuzzRead(f *testing.F) {
	j, _ := New(Options{Dir: f.TempDir(), Key: testKey, Now: fixed(t0), Reg: telemetry.NewRegistry()})
	j.Close(time.Second)
	frame, _ := seal(j.aead, []byte("{\"id\":\"a\"}\n"))
	f.Add(frame)
	f.Add([]byte{0, 0, 0, 30, 1, 2, 3, 4})
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = Read(bytes.NewReader(b), testKey, func([]byte) error { return nil })
	})
}

// Writes from many goroutines while Close runs: no panic (no send on a closed channel), and every call is
// accounted for exactly once: written + dropped = calls; the queued bytes come back to zero.
func TestWritesRaceClose(t *testing.T) {
	for round := range 20 {
		dir := t.TempDir()
		j, reg := open(t, dir, Options{SyncEvery: time.Millisecond, QueueBytes: 4000})
		var calls atomic.Int64
		var wg sync.WaitGroup
		for g := range 50 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range 40 {
					j.Write([]byte(fmt.Sprintf(`{"g":%d,"i":%d}`, g, i)))
					calls.Add(1)
				}
			}()
		}
		time.Sleep(time.Duration(round%5) * 100 * time.Microsecond)
		j.Close(5 * time.Second)
		wg.Wait()
		written, dropped := counter(reg, "tracer_journal_records_total"), counter(reg, "tracer_journal_dropped_total")
		var w, d int64
		fmt.Sscan(written, &w)
		fmt.Sscan(dropped, &d)
		if w+d != calls.Load() || j.queued.Load() != 0 {
			t.Fatalf("round %d: written %d + dropped %d != calls %d; queued bytes %d", round, w, d, calls.Load(), j.queued.Load())
		}
		if got, _ := readAll(t, dir, testKey); int64(len(got)) != w {
			t.Fatalf("round %d: %d records on disk, %d counted written", round, len(got), w)
		}
	}
}

// A disk that hangs (a dead network mount): Write still never blocks, and Close returns within its deadline
// instead of holding the shutdown.
func TestAHungDiskHoldsNeitherWriteNorClose(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	j, reg := open(t, t.TempDir(), Options{SyncEvery: time.Millisecond, QueueBytes: 1000,
		writeFile: func(*os.File, []byte) error { <-release; return nil }})
	j.Write([]byte(`{"id":1}`))
	time.Sleep(20 * time.Millisecond) // the writer is now stuck in the write
	start := time.Now()
	for range 10_000 {
		j.Write([]byte(`{"id":2}`))
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("writes blocked behind the disk: %v", d)
	}
	start = time.Now()
	j.Close(100 * time.Millisecond)
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("Close waited %v for a hung disk", d)
	}
	if counter(reg, "tracer_journal_dropped_total") == "0" {
		t.Fatal("nothing counted dropped")
	}
}

// A slow disk: Write stays fast while every frame takes long to write.
func TestASlowDiskDoesNotSlowWrite(t *testing.T) {
	j, _ := open(t, t.TempDir(), Options{SyncEvery: time.Millisecond,
		writeFile: func(f *os.File, b []byte) error { time.Sleep(50 * time.Millisecond); _, err := f.Write(b); return err }})
	var worst time.Duration
	for i := range 2000 {
		s := time.Now()
		j.Write([]byte(fmt.Sprintf(`{"i":%d}`, i)))
		worst = max(worst, time.Since(s))
	}
	j.Close(5 * time.Second)
	if worst > 50*time.Millisecond {
		t.Fatalf("one Write took %v behind a slow disk", worst)
	}
}

// Records written across an hour boundary go to two segments, none lost at the switch.
func TestASegmentPerHour(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	now := time.Date(2026, 11, 27, 9, 59, 59, 0, time.UTC)
	j, _ := open(t, dir, Options{SyncEvery: time.Millisecond, Now: func() time.Time { mu.Lock(); defer mu.Unlock(); return now }})
	for i := range 100 {
		if i == 50 {
			time.Sleep(20 * time.Millisecond) // the first half is synced in the first hour
			mu.Lock()
			now = now.Add(2 * time.Second)
			mu.Unlock()
		}
		j.Write([]byte(fmt.Sprintf(`{"i":%d}`, i)))
	}
	j.Close(5 * time.Second)
	names, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	got, _ := readAll(t, dir, testKey)
	if len(names) != 2 || !strings.HasSuffix(names[0], "2026112709.seg") || !strings.HasSuffix(names[1], "2026112710.seg") || len(got) != 100 {
		t.Fatalf("segments %v, %d records", names, len(got))
	}
	for i, r := range got {
		if r != fmt.Sprintf(`{"i":%d}`, i) {
			t.Fatalf("record %d is %s", i, r)
		}
	}
}

// Segments and their directory are private: strangers' prompts.
func TestFilesArePrivate(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "j")
	j, _ := open(t, dir, Options{SyncEvery: time.Millisecond})
	j.Write([]byte(`{"id":1}`))
	j.Close(time.Second)
	st, _ := os.Stat(dir)
	names, _ := filepath.Glob(filepath.Join(dir, "*.seg"))
	if st.Mode().Perm() != 0o700 || len(names) != 1 {
		t.Fatalf("dir %v, %v", st.Mode().Perm(), names)
	}
	if fs, _ := os.Stat(names[0]); fs.Mode().Perm() != 0o600 {
		t.Fatalf("segment %v", fs.Mode().Perm())
	}
}

// BUG-91: New with Now==nil must return an error (not panic); prune must ignore non-timestamp journal-*.seg
// files; Read must reject corrupt frame lengths in the middle of a segment and non-32-byte keys.
func TestBUG91JournalSafetyAndCorruption(t *testing.T) {
	if _, err := New(Options{Dir: t.TempDir(), Key: testKey}); err == nil {
		t.Fatal("New accepted nil Now without error")
	}

	dir := t.TempDir()
	keep := filepath.Join(dir, "journal-manual-1.seg")
	old := filepath.Join(dir, "journal-gw-1-"+t0.Add(-40*24*time.Hour).Format("2006010215")+".seg")
	os.WriteFile(keep, []byte("keep"), 0o600)
	os.WriteFile(old, nil, 0o600)
	j, _ := open(t, dir, Options{KeepDays: 30, SyncEvery: time.Millisecond})
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(old); os.IsNotExist(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old segment not pruned")
		}
		time.Sleep(5 * time.Millisecond)
	}
	j.Close(time.Second)
	if _, err := os.Stat(keep); err != nil {
		t.Fatalf("non-timestamp file was deleted by prune: %v", err)
	}

	a, _ := seal(j.aead, []byte("{\"id\":\"a\"}\n"))
	b, _ := seal(j.aead, []byte("{\"id\":\"b\"}\n"))
	// Corrupt length of frame 1 to 0 while frame 2 follows: must be an error, not silent torn=true.
	badZero := append([]byte{0, 0, 0, 0, 0, 0, 0, 0}, b...)
	if torn, err := Read(bytes.NewReader(badZero), testKey, func([]byte) error { return nil }); err == nil {
		t.Fatalf("zero-length frame followed by data returned torn=%v err=nil", torn)
	}
	badHuge := append([]byte{0xff, 0xff, 0xff, 0xff, 0, 0, 0, 0}, b...)
	if torn, err := Read(bytes.NewReader(badHuge), testKey, func([]byte) error { return nil }); err == nil {
		t.Fatalf("oversized frame length followed by data returned torn=%v err=nil", torn)
	}
	// Non-32-byte key (16-byte AES-128) must be rejected by Read, matching New.
	if _, err := Read(bytes.NewReader(a), bytes.Repeat([]byte{7}, 16), func([]byte) error { return nil }); err == nil {
		t.Fatal("Read accepted 16-byte key")
	}
}
