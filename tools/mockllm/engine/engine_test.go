package engine

import (
	"testing"
	"time"
)

func testProfile() Profile {
	return Profile{
		Name:             "test",
		StepBase:         10 * time.Millisecond,
		PerDecodeSeq:     1 * time.Millisecond,
		PerPrefillToken:  10 * time.Microsecond,
		MaxNumSeqs:       4,
		MaxBatchedTokens: 1000,
		KVTokens:         100_000,
		BlockSize:        100,
	}
}

// run steps until idle and returns the time of every event per id.
func run(t *testing.T, e *Engine, start time.Duration) (map[uint64][]time.Duration, time.Duration) {
	t.Helper()
	times := map[uint64][]time.Duration{}
	now := start
	for i := 0; i < 1_000_000; i++ {
		evs, dur, ok := e.Step(now)
		if !ok {
			next, has := e.NextWake()
			if !has {
				return times, now
			}
			now = next
			continue
		}
		now += dur
		for _, ev := range evs {
			times[ev.ID] = append(times[ev.ID], now)
		}
	}
	t.Fatal("engine did not become idle")
	return nil, 0
}

func TestSingleRequestTiming(t *testing.T) {
	e := New(testProfile())
	if err := e.Submit(Request{ID: 1, InputTokens: 500, OutputTokens: 3}, 0); err != nil {
		t.Fatal(err)
	}
	times, _ := run(t, e, 0)
	got := times[1]
	// Step 1: prefill 500 tokens = 10ms + 5ms = 15ms → first token.
	// Steps 2, 3: one decoding sequence = 11ms each.
	want := []time.Duration{15 * time.Millisecond, 26 * time.Millisecond, 37 * time.Millisecond}
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("event %d at %v, want %v (all %v)", i, got[i], want[i], got)
		}
	}
	if st := e.Stats(); st.Running != 0 || st.KVUsedTokens != 0 || st.Finished != 1 {
		t.Fatalf("stats after finish = %+v", st)
	}
}

func TestChunkedPrefillSplitsLongPrompt(t *testing.T) {
	e := New(testProfile())
	_ = e.Submit(Request{ID: 1, InputTokens: 2500, OutputTokens: 1}, 0)
	times, _ := run(t, e, 0)
	// 1000 + 1000 + 500 tokens: 20 + 20 + 15 ms.
	if got, want := times[1][0], 55*time.Millisecond; got != want {
		t.Fatalf("first token at %v, want %v", got, want)
	}
}

func TestPrefillStallsDecoders(t *testing.T) {
	e := New(testProfile())
	_ = e.Submit(Request{ID: 1, InputTokens: 10, OutputTokens: 100}, 0)
	// Let request 1 start decoding.
	now := time.Duration(0)
	for range 3 {
		_, d, _ := e.Step(now)
		now += d
	}
	before := stepLen(t, e, now)
	_ = e.Submit(Request{ID: 2, InputTokens: 900, OutputTokens: 1}, now)
	during := stepLen(t, e, now)
	if during <= before {
		t.Fatalf("decode step with a prefill chunk (%v) should be longer than without (%v)", during, before)
	}
	// One decoding sequence + 900 prefill tokens: 10 + 1 + 9 = 20ms.
	if during != 20*time.Millisecond {
		t.Fatalf("stall step = %v, want 20ms", during)
	}
}

func stepLen(t *testing.T, e *Engine, now time.Duration) time.Duration {
	t.Helper()
	_, d, ok := e.Step(now)
	if !ok {
		t.Fatal("expected work")
	}
	return d
}

func TestSlotLimit(t *testing.T) {
	e := New(testProfile()) // MaxNumSeqs 4
	for i := range 6 {
		_ = e.Submit(Request{ID: uint64(i + 1), InputTokens: 10, OutputTokens: 50}, 0)
	}
	e.Step(0)
	if st := e.Stats(); st.Running != 4 || st.Waiting != 2 {
		t.Fatalf("running %d waiting %d, want 4 and 2", st.Running, st.Waiting)
	}
}

func TestKVLimit(t *testing.T) {
	p := testProfile()
	p.KVTokens = 250
	e := New(p)
	for i := range 3 {
		_ = e.Submit(Request{ID: uint64(i + 1), InputTokens: 50, OutputTokens: 50}, 0)
	}
	e.Step(0)
	if st := e.Stats(); st.Running != 2 || st.KVUsedTokens != 200 {
		t.Fatalf("running %d kv %d, want 2 and 200", st.Running, st.KVUsedTokens)
	}
	if err := e.Submit(Request{ID: 9, InputTokens: 200, OutputTokens: 100}, 0); err != ErrTooLarge {
		t.Fatalf("oversized request: err = %v, want ErrTooLarge", err)
	}
}

func TestRequestOverheadDelaysAdmission(t *testing.T) {
	p := testProfile()
	p.RequestOverhead = 50 * time.Millisecond
	e := New(p)
	_ = e.Submit(Request{ID: 1, InputTokens: 100, OutputTokens: 1}, 0)
	if _, _, ok := e.Step(0); ok {
		t.Fatal("request should not run before its overhead has passed")
	}
	times, _ := run(t, e, 0)
	if got, want := times[1][0], 50*time.Millisecond+11*time.Millisecond; got != want {
		t.Fatalf("first token at %v, want %v", got, want)
	}
}

func TestCancelFreesSlotAndKV(t *testing.T) {
	e := New(testProfile())
	_ = e.Submit(Request{ID: 1, InputTokens: 10, OutputTokens: 1000}, 0)
	e.Step(0)
	if !e.Cancel(1) {
		t.Fatal("cancel of running request returned false")
	}
	if e.Cancel(1) {
		t.Fatal("second cancel returned true")
	}
	st := e.Stats()
	if st.Running != 0 || st.KVUsedTokens != 0 || st.Cancelled != 1 {
		t.Fatalf("stats after cancel = %+v", st)
	}
	if _, _, ok := e.Step(time.Second); ok {
		t.Fatal("engine should be idle after cancel")
	}
}

func TestPrefixCacheSkipsCachedBlocks(t *testing.T) {
	p := testProfile()
	p.PrefixCaching = true
	e := New(p)
	hashes := []uint64{11, 12, 13} // three full blocks of 100 tokens
	_ = e.Submit(Request{ID: 1, InputTokens: 350, OutputTokens: 1, BlockHashes: hashes}, 0)
	_, end := run(t, e, 0)

	_ = e.Submit(Request{ID: 2, InputTokens: 350, OutputTokens: 1, BlockHashes: hashes}, end)
	evs, dur, _ := e.Step(end)
	// 300 cached, 50 computed: 10ms + 0.5ms.
	if dur != 10*time.Millisecond+500*time.Microsecond {
		t.Fatalf("step with cached prefix = %v, want 10.5ms", dur)
	}
	if len(evs) != 1 || evs[0].CachedTokens != 300 {
		t.Fatalf("events = %+v, want one with 300 cached tokens", evs)
	}
	st := e.Stats()
	if st.PrefixQueryTokens != 700 || st.PrefixHitTokens != 300 {
		t.Fatalf("prefix stats = %d/%d, want 700/300", st.PrefixHitTokens, st.PrefixQueryTokens)
	}
}

func TestPrefixCacheAlwaysComputesOneToken(t *testing.T) {
	p := testProfile()
	p.PrefixCaching = true
	e := New(p)
	hashes := []uint64{1, 2}
	_ = e.Submit(Request{ID: 1, InputTokens: 200, OutputTokens: 1, BlockHashes: hashes}, 0)
	_, end := run(t, e, 0)
	_ = e.Submit(Request{ID: 2, InputTokens: 200, OutputTokens: 1, BlockHashes: hashes}, end)
	evs, _, _ := e.Step(end)
	if evs[0].CachedTokens != 199 {
		t.Fatalf("cached = %d, want 199", evs[0].CachedTokens)
	}
}

func TestDuplicateID(t *testing.T) {
	e := New(testProfile())
	_ = e.Submit(Request{ID: 1, InputTokens: 1, OutputTokens: 1}, 0)
	if err := e.Submit(Request{ID: 1, InputTokens: 1, OutputTokens: 1}, 0); err != ErrDuplicateID {
		t.Fatalf("err = %v, want ErrDuplicateID", err)
	}
}

func TestProfilesValid(t *testing.T) {
	for _, name := range ProfileNames() {
		p, _ := Lookup(name)
		if err := p.Validate(); err != nil {
			t.Error(err)
		}
	}
}
