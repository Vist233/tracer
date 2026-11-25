package capacity

import (
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var t0 = time.Unix(1_800_000_000, 0)

func take(t *testing.T, b *Book, now time.Time) *Lease {
	t.Helper()
	l, until := b.Reserve("c", "m", now)
	if l == nil {
		t.Fatalf("refused until %v", until)
	}
	return l
}

func TestRestAndProbe(t *testing.T) {
	b := New()
	l := take(t, b, t0)
	other := take(t, b, t0) // was already out when the first one failed
	l.Fail(Rest{Until: t0.Add(time.Minute)})
	if l, until := b.Reserve("c", "m", t0.Add(59*time.Second)); l != nil || !until.Equal(t0.Add(time.Minute)) {
		t.Fatalf("resting model gave a lease, until %v", until)
	}
	if l, _ := b.Reserve("c", "other", t0); l == nil {
		t.Fatal("another model rests too")
	}
	other.Success(5) // a late success from before the rest proves nothing about now
	if ok, _ := b.Ready("c", "m", t0.Add(30*time.Second)); ok {
		t.Fatal("a success that started before the rest ended it")
	}
	probe := take(t, b, t0.Add(time.Minute))
	if l, until := b.Reserve("c", "m", t0.Add(time.Minute)); l != nil || until.IsZero() {
		t.Fatal("two probes")
	}
	probe.Success(0)
	a, c := take(t, b, t0.Add(time.Minute)), take(t, b, t0.Add(time.Minute))
	a.Cancel()
	c.Cancel()
}

func TestProbeFailureRestsAgain(t *testing.T) {
	b := New()
	take(t, b, t0).Fail(Rest{Channel: true, Until: t0.Add(time.Minute)})
	p := take(t, b, t0.Add(time.Minute))
	if p.Fails(true) != 1 {
		t.Fatalf("fails %d", p.Fails(true))
	}
	p.Fail(Rest{Channel: true, Until: t0.Add(time.Hour)})
	if ok, until := b.Ready("c", "any", t0.Add(30*time.Minute)); ok || !until.Equal(t0.Add(time.Hour)) {
		t.Fatalf("%v %v", ok, until)
	}
}

func TestCancelledProbeLetsTheNextOneProbe(t *testing.T) {
	b := New()
	take(t, b, t0).Fail(Rest{Until: t0.Add(time.Minute)})
	take(t, b, t0.Add(time.Minute)).Cancel()
	p := take(t, b, t0.Add(time.Minute))
	p.Success(0)
	if ok, _ := b.Ready("c", "m", t0.Add(time.Minute)); !ok {
		t.Fatal("not ready after the probe")
	}
}

func TestRestsNeverGetShorter(t *testing.T) {
	for range 200 {
		b := New()
		l1, l2 := take(t, b, t0), take(t, b, t0)
		var wg sync.WaitGroup
		wg.Go(func() { l1.Fail(Rest{Until: t0.Add(time.Hour)}) })
		wg.Go(func() { l2.Fail(Rest{Until: t0.Add(time.Minute)}) })
		wg.Wait()
		if _, until := b.Ready("c", "m", t0); !until.Equal(t0.Add(time.Hour)) {
			t.Fatalf("rest until %v", until)
		}
	}
}

func TestDoneOnlyOnce(t *testing.T) {
	b := New()
	l := take(t, b, t0)
	l.Success(7)
	l.Fail(Rest{Until: t0.Add(time.Hour)})
	l.Cancel()
	for _, s := range b.Stats() {
		if s.Inflight != 0 || s.SpentMicroUSD != 7 || !s.RestUntil.IsZero() {
			t.Fatalf("%+v", s)
		}
	}
}

func TestChannelAndModelProbeTogether(t *testing.T) {
	b := New()
	a, c := take(t, b, t0), take(t, b, t0)
	a.Fail(Rest{Channel: true, Until: t0.Add(time.Minute)})
	c.Fail(Rest{Until: t0.Add(time.Hour)})
	if l, until := b.Reserve("c", "m", t0.Add(time.Minute)); l != nil || !until.Equal(t0.Add(time.Hour)) {
		t.Fatal("the model still rests")
	}
	// The refused attempt must not have kept the channel's probe.
	if l, _ := b.Reserve("c", "other", t0.Add(time.Minute)); l == nil {
		t.Fatal("the channel's probe was lost")
	}
}

func TestClear(t *testing.T) {
	b := New()
	take(t, b, t0).Fail(Rest{Channel: true, Until: t0.Add(time.Hour)})
	b.Clear("c")
	take(t, b, t0).Cancel()
}

// The reset instant: 1,000 requests arrive together, exactly one goes out.
func TestOneProbeAtTheResetInstant(t *testing.T) {
	for range 50 {
		b := New()
		take(t, b, t0).Fail(Rest{Channel: true, Until: t0.Add(time.Minute)})
		var out atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 1000 {
			wg.Go(func() {
				<-start
				if l, _ := b.Reserve("c", "m", t0.Add(time.Minute)); l != nil {
					out.Add(1)
				}
			})
		}
		close(start)
		wg.Wait()
		if out.Load() != 1 {
			t.Fatalf("%d probes", out.Load())
		}
	}
}

// User-level race: many clients reserve, succeed, fail, cancel and double-end in every order while rests
// come and go and the configuration is reloaded. Never two probes of one place at once, nothing left over.
func TestChaosLeavesNothing(t *testing.T) {
	b := New()
	var clock atomic.Int64
	var probes [2]atomic.Int64
	var wg sync.WaitGroup
	for w := range 64 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(1, uint64(w)))
			for range 2000 {
				now := t0.Add(time.Duration(clock.Add(int64(r.IntN(50)))) * time.Millisecond)
				l, until := b.Reserve("c", []string{"m", "n"}[w%2], now)
				if l == nil {
					if !until.After(now) {
						t.Error("refused without a later time")
					}
					continue
				}
				if l.model.probe && probes[w%2].Add(1) != 1 {
					t.Error("two probes of one model at once")
				}
				end := func() {
					switch r.IntN(4) {
					case 0:
						l.Fail(Rest{Channel: r.IntN(2) == 0, Until: now.Add(time.Duration(r.IntN(200)) * time.Millisecond)})
					case 1:
						l.Cancel()
					default:
						l.Success(1)
					}
				}
				if l.model.probe {
					probes[w%2].Add(-1) // before ending: afterwards another probe may start
				}
				if r.IntN(3) == 0 {
					l.Answered()
				}
				end()
				if r.IntN(3) == 0 {
					end() // a second end must change nothing
				}
				if r.IntN(200) == 0 {
					b.Clear("c")
				}
			}
		})
	}
	wg.Wait()
	for _, s := range b.Stats() {
		if s.Inflight != 0 {
			t.Fatalf("left over: %+v", s)
		}
	}
	for k, p := range b.places {
		if p.probing {
			t.Fatalf("%v: a probe was never given back", k)
		}
	}
}

func BenchmarkReserveSuccess(b *testing.B) {
	k := New()
	b.ReportAllocs()
	for b.Loop() {
		l, _ := k.Reserve("c", "m", t0)
		l.Success(1)
	}
}

func BenchmarkReserveParallel(b *testing.B) {
	k := New()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			l, _ := k.Reserve("c", "m", t0)
			l.Success(1)
		}
	})
}

// BUG-22: one dead connection must not close a channel; three in a row do; a success in between starts over;
// a failed probe needs no second opinion.
func TestBUG22ItTakesSeveralFailuresInARow(t *testing.T) {
	b := New()
	fail := func(now time.Time) bool {
		return take(t, b, now).Fail(Rest{Channel: true, Until: now.Add(time.Minute), After: 3})
	}
	if fail(t0) || fail(t0) {
		t.Fatal("rested too early")
	}
	take(t, b, t0).Success(0)
	if fail(t0) || fail(t0) || !fail(t0) {
		t.Fatal("three in a row after a success")
	}
	if !fail(t0.Add(time.Minute)) {
		t.Fatal("a failed probe must rest again")
	}
}

// BUG-23: requests that were out together and failed together are one failure. Without that, a burst that meets
// an empty account climbs the whole ladder (30 minutes to 7 days) at once.
func TestBUG23ABurstOfFailuresCountsOnce(t *testing.T) {
	for range 100 {
		b := New()
		ls := make([]*Lease, 50)
		for i := range ls {
			ls[i] = take(t, b, t0)
		}
		var wg sync.WaitGroup
		for _, l := range ls {
			wg.Go(func() {
				if n := l.Fails(true); n != 0 {
					t.Errorf("rung %d for a request sent before the first rest", n)
				}
				l.Fail(Rest{Channel: true, Until: t0.Add(time.Minute)})
			})
		}
		wg.Wait()
		if n := take(t, b, t0.Add(time.Minute)).Fails(true); n != 1 {
			t.Fatalf("%d failures counted", n)
		}
	}
}

// BUG-24: a request sent with the old key must not rest the channel after a reload brought a new one.
func TestBUG24AFailureFromBeforeClearSaysNothing(t *testing.T) {
	b := New()
	old := take(t, b, t0)
	b.Clear("c")
	if old.Fail(Rest{Channel: true, Until: t0.Add(time.Hour)}) {
		t.Fatal("rested by a request of the old configuration")
	}
	if ok, _ := b.Ready("c", "m", t0); !ok {
		t.Fatal("resting")
	}
	for _, s := range b.Stats() {
		if s.Inflight != 0 {
			t.Fatalf("left over: %+v", s)
		}
	}
}

// BUG-26: the first content of a probe opens the place for everybody; the probe itself may still fail later.
func TestBUG26AnAnsweringProbeOpensThePlace(t *testing.T) {
	b := New()
	take(t, b, t0).Fail(Rest{Channel: true, Until: t0.Add(time.Minute)})
	now := t0.Add(time.Minute)
	probe := take(t, b, now)
	if l, _ := b.Reserve("c", "m", now); l != nil {
		t.Fatal("two probes")
	}
	probe.Answered()
	probe.Answered()
	take(t, b, now).Success(0)
	if n := probe.Fails(true); n != 0 {
		t.Fatalf("rung %d after recovery", n)
	}
	probe.Fail(Rest{Channel: true, Until: now.Add(time.Minute), After: 3}) // one strike, no longer a probe
	take(t, b, now).Cancel()
	probe.Answered() // after the end: nothing
	idleBook(t, b)
}

func idleBook(t *testing.T, b *Book) {
	t.Helper()
	for _, s := range b.Stats() {
		if s.Inflight != 0 {
			t.Fatalf("left over: %+v", s)
		}
	}
}
