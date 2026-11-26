package trace

import (
	"bytes"
	"math"
	"strings"
	"testing"
)

func spec(a string, rate, dur float64) Spec {
	return Spec{Name: "t", Arrivals: a, Rate: rate, DurationS: dur, Seed: 7, Keys: 20, IPs: 5}
}

func TestSameSeedSameBytes(t *testing.T) {
	write := func(seed uint64) string {
		s := spec(Poisson, 50, 20)
		s.Seed = seed
		tr, err := Generate(s, &Recorded{Block: 4, Shapes: []Shape{{In: 20, Out: 2, Blocks: []int64{1, 2}}, {In: 30, Out: 3}}})
		if err != nil {
			t.Fatal(err)
		}
		var b bytes.Buffer
		if err := tr.Write(&b); err != nil {
			t.Fatal(err)
		}
		back, err := Read(bytes.NewReader(b.Bytes()))
		if err != nil {
			t.Fatal(err)
		}
		var b2 bytes.Buffer
		_ = back.Write(&b2)
		if b2.String() != b.String() {
			t.Fatal("read + write changes the trace")
		}
		return b.String()
	}
	if first, again := write(1), write(1); first != again {
		t.Fatal("same seed, different trace")
	}
	if write(1) == write(2) {
		t.Fatal("different seeds, same trace")
	}
}

func TestChangingTheSourceKeepsArrivals(t *testing.T) {
	a, _ := Generate(spec(Poisson, 20, 30), Fixed{In: 10, Out: 1})
	b, _ := Generate(spec(Poisson, 20, 30), Pairs{{10, 1}, {500, 9}})
	if len(a.Requests) != len(b.Requests) {
		t.Fatal("different counts")
	}
	for i := range a.Requests {
		if a.Requests[i].AtUS != b.Requests[i].AtUS || a.Requests[i].Key != b.Requests[i].Key {
			t.Fatal("arrivals or keys moved")
		}
	}
}

// Mean rate, and the variance that separates the processes: count per second has variance/mean 1
// for Poisson, 0 for uniform, much more for bursty.
func TestArrivalProcesses(t *testing.T) {
	const rate, dur = 50.0, 2000.0
	for _, c := range []struct {
		name     string
		lo, hi   float64
		burstMul float64
	}{{Uniform, 0, 0.1, 0}, {Poisson, 0.85, 1.15, 0}, {Bursty, 10, 100, 4}} {
		tr, err := Generate(spec(c.name, rate, dur), Fixed{In: 10, Out: 1})
		if err != nil {
			t.Fatal(err)
		}
		per := make([]float64, int(dur))
		burst := 0.0
		for _, r := range tr.Requests {
			s := r.At().Seconds()
			per[int(s)]++
			if math.Mod(s, 20) < 2 {
				burst++
			}
		}
		mean, v := float64(len(tr.Requests))/dur, 0.0
		for _, n := range per {
			v += (n - mean) * (n - mean) / dur
		}
		if math.Abs(mean-rate)/rate > 0.02 {
			t.Errorf("%s: mean rate %.2f", c.name, mean)
		}
		if d := v / mean; d < c.lo || d > c.hi {
			t.Errorf("%s: dispersion %.2f outside [%v, %v]", c.name, d, c.lo, c.hi)
		}
		if c.burstMul > 0 {
			if m := burst / (dur / 10) / rate; math.Abs(m-c.burstMul) > 0.2 {
				t.Errorf("burst rate is %.2f × the mean", m)
			}
		}
	}
}

func TestPromptLengthAndSharedPrefix(t *testing.T) {
	a := Request{In: 40, Out: 1, Blocks: []int64{1, 2}}
	b := Request{In: 60, Out: 1, Blocks: []int64{1, 2, 9}}
	pa, pb := AppendPrompt(nil, a, 16, 100), AppendPrompt(nil, b, 16, 101)
	if len(pa) != 4*(40-overheadTokens) || len(pb) != 4*(60-overheadTokens) {
		t.Fatalf("lengths %d %d", len(pa), len(pb))
	}
	if !bytes.HasPrefix(pb, pa[:4*32]) {
		t.Fatal("equal blocks, different text")
	}
	if bytes.Equal(pa[4*32:], pb[4*32:4*34]) {
		t.Fatal("different tails are equal")
	}
	// A partial last block is a prefix of the full one.
	c := AppendPrompt(nil, Request{In: overheadTokens + 20, Blocks: []int64{1, 2}}, 16, 0)
	if !bytes.HasPrefix(pa, c) {
		t.Fatal("a partial block is not the start of the full block")
	}
	if strings.ContainsAny(string(pa), "\"\\\n") {
		t.Fatal("prompt needs JSON escaping")
	}
	if n := len(AppendPrompt(nil, Request{In: MinInput}, 0, 1)); n != 4 {
		t.Fatalf("minimum prompt %d bytes", n)
	}
}

func TestContextLimitDropsAndCounts(t *testing.T) {
	s := spec(Uniform, 10, 10)
	s.MaxTokens = 100
	tr, err := Generate(s, &Recorded{Shapes: []Shape{{In: 50, Out: 10}, {In: 99, Out: 10}}})
	if err != nil || len(tr.Requests) != 100 || tr.Header.Dropped == 0 {
		t.Fatalf("%v %+v", err, tr)
	}
	for _, r := range tr.Requests {
		if r.In+r.Out > 100 {
			t.Fatal("too long")
		}
	}
	s.MaxTokens = 5
	if _, err := Generate(s, Fixed{In: 50, Out: 10}); err == nil {
		t.Fatal("an impossible limit must fail, not hang")
	}
}

func TestBadInputs(t *testing.T) {
	for _, s := range []Spec{spec("x", 1, 1), spec(Poisson, 0, 1), spec(Poisson, 1, 0), spec(Poisson, -1, 1), spec(Poisson, math.NaN(), 1), spec(Poisson, 1, math.Inf(1))} {
		if _, err := Generate(s, Fixed{In: 10, Out: 1}); err == nil {
			t.Errorf("accepted %+v", s)
		}
	}
	for _, f := range []string{"", "{", `{"version":9}`, `{"version":1,"requests":2}`,
		`{"version":1,"requests":2}` + "\n" + `{"at_us":5,"in":9,"out":1}` + "\n" + `{"at_us":4,"in":9,"out":1}`,
		`{"version":1,"requests":1}` + "\n" + `{"at_us":5,"in":9,"out":0}`,
		`{"version":1,"requests":1}` + "\n" + `{"at_us":5,"in":9,"out":1,"blocks":[1]}`,
		`{"version":1,"requests":1}` + "\n" + `{"at_us":5,"in":9`} {
		if _, err := Read(strings.NewReader(f)); err == nil {
			t.Errorf("accepted %q", f)
		}
	}
	for _, f := range []string{"", "x", `{"input_length":0,"output_length":1}`, `{"input_length":5,"output_length":1,"hash_ids":[1,2]}`} {
		if _, err := ReadMooncake(strings.NewReader(f)); err == nil {
			t.Errorf("mooncake accepted %q", f)
		}
	}
	for _, f := range []string{"", "[]", `[{"conversations":[{"from":"gpt","value":"orphan"}]}]`} {
		if _, err := ShareGPTPairs(strings.NewReader(f), 3.8); err == nil {
			t.Errorf("sharegpt accepted %q", f)
		}
	}
}

func TestShareGPTUsesTheWholeHistory(t *testing.T) {
	in := `[{"id":"a","conversations":[{"from":"human","value":"12345678"},{"from":"gpt","value":"1234"},{"from":"human","value":"1234"},{"from":"gpt","value":"12345678"}]}]`
	p, err := ShareGPTPairs(strings.NewReader(in), 4)
	if err != nil || len(p) != 2 || p[0] != [2]int{2, 1} || p[1] != [2]int{4, 2} {
		t.Fatalf("%v %v", p, err)
	}
}

func FuzzRead(f *testing.F) {
	f.Add([]byte(`{"version":1,"requests":1}` + "\n" + `{"at_us":5,"in":9,"out":1}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		tr, err := Read(bytes.NewReader(b))
		if err == nil && tr.Validate() != nil {
			t.Fatal("Read returned an invalid trace")
		}
	})
}
