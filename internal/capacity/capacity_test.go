package capacity

import (
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

var t0 = time.Unix(1_800_000_000, 0)

func take(t *testing.T, b *Channel, now time.Time) *Lease {
	t.Helper()
	l, until := b.Reserve("m", now)
	if l == nil {
		t.Fatalf("refused until %v", until)
	}
	return l
}

func TestRestAndProbe(t *testing.T) {
	b := &Channel{}
	l := take(t, b, t0)
	other := take(t, b, t0) // was already out when the first one failed
	l.Fail(Rest{Until: t0.Add(time.Minute)})
	if l, until := b.Reserve("m", t0.Add(59*time.Second)); l != nil || !until.Equal(t0.Add(time.Minute)) {
		t.Fatalf("resting model gave a lease, until %v", until)
	}
	if l, _ := b.Reserve("other", t0); l == nil {
		t.Fatal("another model rests too")
	}
	other.Success(5) // a late success from before the rest proves nothing about now
	if ok, _ := b.Ready("m", t0.Add(30*time.Second)); ok {
		t.Fatal("a success that started before the rest ended it")
	}
	probe := take(t, b, t0.Add(time.Minute))
	if l, until := b.Reserve("m", t0.Add(time.Minute)); l != nil || until.IsZero() {
		t.Fatal("two probes")
	}
	probe.Success(0)
	a, c := take(t, b, t0.Add(time.Minute)), take(t, b, t0.Add(time.Minute))
	a.Cancel()
	c.Cancel()
}

func TestProbeFailureRestsAgain(t *testing.T) {
	b := &Channel{}
	take(t, b, t0).Fail(Rest{Channel: true, Until: t0.Add(time.Minute)})
	p := take(t, b, t0.Add(time.Minute))
	if p.Fails(true) != 1 {
		t.Fatalf("fails %d", p.Fails(true))
	}
	p.Fail(Rest{Channel: true, Until: t0.Add(time.Hour)})
	if ok, until := b.Ready("any", t0.Add(30*time.Minute)); ok || !until.Equal(t0.Add(time.Hour)) {
		t.Fatalf("%v %v", ok, until)
	}
}

func TestCancelledProbeLetsTheNextOneProbe(t *testing.T) {
	b := &Channel{}
	take(t, b, t0).Fail(Rest{Until: t0.Add(time.Minute)})
	take(t, b, t0.Add(time.Minute)).Cancel()
	p := take(t, b, t0.Add(time.Minute))
	p.Success(0)
	if ok, _ := b.Ready("m", t0.Add(time.Minute)); !ok {
		t.Fatal("not ready after the probe")
	}
}

// A probe the place judged bad keeps the rest, frees the probe for the next request, and ends failures in a
// row; only an answered probe ends the rest (formal/Failover.tla).
func TestAJudgedProbeKeepsTheRestAndFreesTheProbe(t *testing.T) {
	b := &Channel{}
	take(t, b, t0).Fail(Rest{Channel: true, Until: t0.Add(time.Minute), Reason: "money"})
	j := take(t, b, t0.Add(time.Minute))
	j.Judged()
	j.Judged() // only the first ending counts
	if st := b.Stats()[0]; st.RestReason != "money" || st.Inflight != 0 {
		t.Fatalf("after a judged probe: %+v, want the money rest kept and nothing in flight", st)
	}
	p := take(t, b, t0.Add(time.Minute)) // the next request probes at once
	p.Success(0)
	if ok, _ := b.Ready("m", t0.Add(time.Minute)); !ok {
		t.Fatal("an answered probe did not end the rest")
	}
}

func TestRestsNeverGetShorter(t *testing.T) {
	// Both orders, one after the other: which goroutine runs first is the scheduler's choice, and on Linux it
	// chose the order that hides a shortened rest every time (the mutant survived the release run, 2026-11-27).
	for _, longFirst := range []bool{true, false} {
		b := &Channel{}
		l1, l2 := take(t, b, t0), take(t, b, t0)
		long, short := func() { l1.Fail(Rest{Until: t0.Add(time.Hour)}) }, func() { l2.Fail(Rest{Until: t0.Add(time.Minute)}) }
		if longFirst {
			long()
			short()
		} else {
			short()
			long()
		}
		if _, until := b.Ready("m", t0); !until.Equal(t0.Add(time.Hour)) {
			t.Fatalf("long first %v: rest until %v", longFirst, until)
		}
	}
	// And at the same time, for the race detector.
	for range 200 {
		b := &Channel{}
		l1, l2 := take(t, b, t0), take(t, b, t0)
		var wg sync.WaitGroup
		wg.Go(func() { l1.Fail(Rest{Until: t0.Add(time.Hour)}) })
		wg.Go(func() { l2.Fail(Rest{Until: t0.Add(time.Minute)}) })
		wg.Wait()
		if _, until := b.Ready("m", t0); !until.Equal(t0.Add(time.Hour)) {
			t.Fatalf("rest until %v", until)
		}
	}
}

func TestDoneOnlyOnce(t *testing.T) {
	b := &Channel{}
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
	b := &Channel{}
	a, c := take(t, b, t0), take(t, b, t0)
	a.Fail(Rest{Channel: true, Until: t0.Add(time.Minute)})
	c.Fail(Rest{Until: t0.Add(time.Hour)})
	if l, until := b.Reserve("m", t0.Add(time.Minute)); l != nil || !until.Equal(t0.Add(time.Hour)) {
		t.Fatal("the model still rests")
	}
	// The refused attempt must not have kept the channel's probe.
	if l, _ := b.Reserve("other", t0.Add(time.Minute)); l == nil {
		t.Fatal("the channel's probe was lost")
	}
}

// The reset instant: 1,000 requests arrive together, exactly one goes out.
func TestOneProbeAtTheResetInstant(t *testing.T) {
	for range 50 {
		b := &Channel{}
		take(t, b, t0).Fail(Rest{Channel: true, Until: t0.Add(time.Minute)})
		var out atomic.Int64
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 1000 {
			wg.Go(func() {
				<-start
				if l, _ := b.Reserve("m", t0.Add(time.Minute)); l != nil {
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
	b := &Channel{}
	var clock atomic.Int64
	var probes [2]atomic.Int64
	var wg sync.WaitGroup
	for w := range 64 {
		wg.Go(func() {
			r := rand.New(rand.NewPCG(1, uint64(w)))
			for range 2000 {
				now := t0.Add(time.Duration(clock.Add(int64(r.IntN(50)))) * time.Millisecond)
				l, until := b.Reserve([]string{"m", "n"}[w%2], now)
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
			}
		})
	}
	wg.Wait()
	for _, s := range b.Stats() {
		if s.Inflight != 0 {
			t.Fatalf("left over: %+v", s)
		}
	}
	for _, p := range []*place{&b.whole, b.model("m"), b.model("n")} {
		if p.probing {
			t.Fatal("a probe was never given back")
		}
	}
}

func BenchmarkReserveSuccess(b *testing.B) {
	k := &Channel{}
	b.ReportAllocs()
	for b.Loop() {
		l, _ := k.Reserve("m", t0)
		l.Success(1)
	}
}

func BenchmarkReserveParallel(b *testing.B) {
	k := &Channel{}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			l, _ := k.Reserve("m", t0)
			l.Success(1)
		}
	})
}

// BUG-22: one dead connection must not close a channel; three in a row do; a success in between starts over;
// a failed probe needs no second opinion.
func TestBUG22ItTakesSeveralFailuresInARow(t *testing.T) {
	b := &Channel{}
	fail := func(now time.Time) bool {
		return take(t, b, now).Fail(Rest{Channel: true, Until: now.Add(time.Minute), After: 3})
	}
	if a, b := fail(t0), fail(t0); a || b {
		t.Fatal("rested too early")
	}
	take(t, b, t0).Success(0)
	if a, b, c := fail(t0), fail(t0), fail(t0); a || b || !c {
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
		b := &Channel{}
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

// BUG-26: the first content of a probe opens the place for everybody; the probe itself may still fail later.
func TestBUG26AnAnsweringProbeOpensThePlace(t *testing.T) {
	b := &Channel{}
	take(t, b, t0).Fail(Rest{Channel: true, Until: t0.Add(time.Minute)})
	now := t0.Add(time.Minute)
	probe := take(t, b, now)
	if l, _ := b.Reserve("m", now); l != nil {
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

func idleBook(t *testing.T, b *Channel) {
	t.Helper()
	for _, s := range b.Stats() {
		if s.Inflight != 0 {
			t.Fatalf("left over: %+v", s)
		}
	}
}

// BUG-27: three failures that were out together are not "three in a row", and an answer that has begun ends a row.
func TestBUG27TogetherIsNotInARow(t *testing.T) {
	b := &Channel{}
	fail := func(l *Lease) bool { return l.Fail(Rest{Channel: true, Until: t0.Add(time.Minute), After: 3}) }
	var ls []*Lease
	for range 50 {
		ls = append(ls, take(t, b, t0))
	}
	for _, l := range ls {
		if fail(l) {
			t.Fatal("one moment rested the channel")
		}
	}
	if fail(take(t, b, t0)) {
		t.Fatal("two")
	}
	long := take(t, b, t0)
	long.Answered() // still streaming
	if x, y, z := fail(take(t, b, t0)), fail(take(t, b, t0)), fail(take(t, b, t0)); x || y || !z {
		t.Fatal("three in a row, each sent after the last was known")
	}
	long.Success(0)
	idleBook(t, b)
}

// TestEveryInterleaving runs every order of what three requests, a reload and the clock can do (1.5 million
// histories) and checks rules that are written without looking at the implementation.
func TestEveryInterleaving(t *testing.T) {
	const n = 3
	type req struct {
		l         *Lease
		state     int // 0 not sent, 1 out, 2 answered, 3 over
		probe     bool
		sentAfter int // longest chain of failures this request knew about when it was sent
		epoch     int
	}
	var histories int
	// A history is a list of moves: r*8+m (request r: 0 send, 1 answered, 2 success, 3 fail, 4 cancel, 5 judged), 100 reload, 101 the rest passes.
	replay := func(h []int) (next []int) {
		b := &Channel{}
		now := t0
		var rs [n]req
		epoch, chain, reloads, waits := 0, 0, 0, 0
		var rest time.Time
		fatal := func(f string, a ...any) { t.Fatalf("history %v: "+f, append([]any{h}, a...)...) }
		until := func() time.Time { _, u := b.Ready("m", now); return u }
		for _, m := range h {
			if m == 100 {
				b = &Channel{} // a reload: requests that are out keep the old one
				epoch++
				reloads++
				chain, rest = 0, time.Time{}
				if !until().IsZero() {
					fatal("resting after a reload")
				}
				continue
			}
			if m == 101 {
				now = now.Add(time.Hour)
				waits++
				continue
			}
			r := &rs[m/8]
			switch m % 8 {
			case 0:
				l, u := b.Reserve("m", now)
				if l == nil {
					if !u.After(now) {
						fatal("refused without a later time")
					}
					r.state = 3
					continue
				}
				if !rest.IsZero() && now.Before(rest) {
					fatal("sent to a resting place")
				}
				r.l, r.state, r.probe, r.sentAfter, r.epoch = l, 1, !rest.IsZero(), chain, epoch
				if r.probe {
					for i := range rs {
						if o := &rs[i]; o != r && o.state == 1 && o.probe && o.epoch == epoch {
							fatal("two probes out")
						}
					}
				}
			case 1, 2:
				if m%8 == 1 {
					r.l.Answered()
				} else {
					r.l.Success(0)
				}
				if r.epoch == epoch && r.probe {
					rest, chain, r.probe = time.Time{}, 0, false
					if !until().IsZero() {
						fatal("still resting after the probe was answered")
					}
					for i := range rs { // what others knew is of before the proof
						rs[i].sentAfter = 0
					}
				}
				r.state = m%8 + 1
			case 3:
				before := until()
				r.l.Fail(Rest{Channel: true, Until: now.Add(30 * time.Minute)})
				r.state = 3
				if r.epoch != epoch {
					if !until().Equal(before) {
						fatal("an old configuration's failure rested the new one")
					}
					continue
				}
				if u := now.Add(30 * time.Minute); u.After(rest) {
					rest = u
				}
				chain = max(chain, r.sentAfter+1)
				if !until().Equal(rest) {
					fatal("rests until %v, want %v", until(), rest)
				}
			case 4:
				r.l.Cancel()
				r.state = 3
			case 5: // judged: alive, but a probe judged bad ends no rest
				r.l.Judged()
				r.state = 3
				if r.epoch == epoch && !rest.IsZero() && !b.Stats()[0].RestUntil.Equal(rest) {
					fatal("a judged request changed the rest to %v, want %v", b.Stats()[0].RestUntil, rest)
				}
			}
			if r.state == 3 {
				r.l = nil
			}
		}
		// Nothing left over; never stuck: after the rest, with nobody out, somebody gets through and knows the chain.
		out := int64(0)
		idle := true
		for i := range rs {
			if (rs[i].state == 1 || rs[i].state == 2) && rs[i].epoch == epoch {
				out++
				idle = false
			}
		}
		if got := b.Inflight(); got != out {
			fatal("in flight %d, want %d", got, out)
		}
		if idle {
			l, _ := b.Reserve("m", now.Add(24*time.Hour))
			if l == nil {
				fatal("stuck")
			}
			if l.Fails(true) != chain {
				fatal("rung %d, want %d", l.Fails(true), chain)
			}
			l.Cancel()
		}
		for i := range rs {
			switch rs[i].state {
			case 0:
				if i == 0 || rs[i-1].state != 0 { // requests are alike: send them in order
					next = append(next, i*8)
				}
			case 1:
				next = append(next, i*8+1, i*8+2, i*8+3, i*8+4, i*8+5)
			case 2:
				next = append(next, i*8+2, i*8+3, i*8+4)
			}
		}
		if reloads < 1 {
			next = append(next, 100)
		}
		if waits < 2 {
			next = append(next, 101)
		}
		return next
	}
	depth := 9
	if testing.Short() {
		depth = 7
	}
	if d, err := strconv.Atoi(os.Getenv("TRACER_DEPTH")); err == nil { // the release process goes deeper
		depth = d
	}
	var walk func(h []int)
	walk = func(h []int) {
		histories++
		next := replay(h)
		if len(h) == depth {
			return
		}
		for _, m := range next {
			walk(append(h[:len(h):len(h)], m))
		}
	}
	walk(nil)
	t.Logf("%d histories", histories)
}

// BUG-27, second half: how many in a row depends on the traffic, how long nothing has worked does not.
func TestBUG27ManyInARowInAMomentIsAMoment(t *testing.T) {
	b := &Channel{}
	fail := func(at time.Duration) bool {
		now := t0.Add(at)
		return take(t, b, now).Fail(Rest{Channel: true, Until: now.Add(time.Minute), After: 3, Over: 5 * time.Second, At: now})
	}
	for i := range 1000 {
		if fail(time.Duration(i) * 4 * time.Millisecond) {
			t.Fatalf("rested after %d ms", 4*i)
		}
	}
	take(t, b, t0).Success(0) // a sign of life starts over
	if fail(4*time.Second) || fail(6*time.Second) || fail(8900*time.Millisecond) {
		t.Fatal("rested although it worked less than five seconds ago")
	}
	if !fail(9 * time.Second) {
		t.Fatal("five seconds of nothing but failures")
	}
}

// BUG-28: a beginning answer ends a row of failures, but not a row of answers that broke after they began; only
// a whole answer does.
func TestBUG28OnlyAWholeAnswerEndsARowOfBrokenOnes(t *testing.T) {
	b := &Channel{}
	cut := func(at time.Duration) bool {
		now := t0.Add(at)
		l := take(t, b, now)
		l.Answered()
		return l.Fail(Rest{Until: now.Add(time.Minute), After: 3, Over: 5 * time.Second, At: now, Broken: true})
	}
	if cut(0) || cut(time.Second) || cut(4*time.Second) {
		t.Fatal("rested within five seconds")
	}
	other := take(t, b, t0.Add(4*time.Second))
	other.Answered() // began, did not finish: proves nothing about breaking
	if !cut(5 * time.Second) {
		t.Fatal("five seconds of broken answers")
	}
	other.Cancel()

	b = &Channel{}
	cut(0)
	cut(time.Second)
	take(t, b, t0.Add(2*time.Second)).Success(0) // a whole answer starts over
	if cut(5*time.Second) || cut(6*time.Second) {
		t.Fatal("a whole answer did not end the row")
	}
	idleBook(t, b)
}

// BUG-29 / R7: a request that itself waited Silent without any sign of life from the place rests it at once;
// if the place answered anybody while it waited, it does not, and a slow failure shorter than Silent (even
// longer than Over) never rests alone.
func TestBUG29ALongSilenceIsEnough(t *testing.T) {
	r := func(at time.Duration) Rest {
		now := t0.Add(at)
		return Rest{Until: now.Add(time.Minute), After: 3, Over: 5 * time.Second, Silent: 12 * time.Second, At: now}
	}
	b := &Channel{}
	if !take(t, b, t0).Fail(r(15 * time.Second)) {
		t.Fatal("fifteen seconds of silence")
	}

	b = &Channel{}
	hung := take(t, b, t0)
	alive := take(t, b, t0.Add(3*time.Second))
	alive.Answered() // the place answered somebody while the first one waited
	if hung.Fail(r(15 * time.Second)) {
		t.Fatal("rested although it answered in the meantime")
	}
	alive.Success(0)
	if take(t, b, t0.Add(16*time.Second)).Fail(r(16*time.Second + 11900*time.Millisecond)) {
		t.Fatal("a failure after less than Silent (even > Over) rested alone")
	}
	if take(t, b, t0.Add(30*time.Second)).Fail(Rest{Until: t0.Add(time.Hour), At: t0.Add(time.Hour)}) == false {
		t.Fatal("a rest without After rests at once, as before")
	}
	idleBook(t, b)
}

// SEC-4: a rest keeps the reason of its longest failure until a successful probe ends it.
func TestARestKeepsItsReasonUntilAProbeSucceeds(t *testing.T) {
	b := &Channel{}
	reason := func() string { return b.Stats()[0].RestReason }
	take(t, b, t0).Fail(Rest{Channel: true, Until: t0.Add(10 * time.Minute), Reason: "auth"})
	if r := reason(); r != "auth" {
		t.Fatalf("reason %q, want auth", r)
	}
	probe := take(t, b, t0.Add(10*time.Minute))
	probe.Success(0)
	if r := reason(); r != "" {
		t.Fatalf("a successful probe kept the reason %q", r)
	}
}
