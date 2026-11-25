package report

import (
	"strings"
	"testing"
	"time"

	"loadgen/load"
)

func TestPercentileIsNearestRank(t *testing.T) {
	v := []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}
	for p, want := range map[float64]float64{0.5: 5, 0.9: 9, 0.99: 10, 1: 10, 0: 1} {
		if got := Percentile(v, p); got != want {
			t.Errorf("p%v = %v, want %v", p, got, want)
		}
	}
	if Percentile([]float64{7}, 0.99) != 7 || Percentile(nil, 0.5) != 0 {
		t.Error("small inputs")
	}
}

func TestFailuresCountAgainstGoodput(t *testing.T) {
	rs := []load.Result{
		{AtUS: 0, Class: load.OK, TTFTUS: 1, GotOut: 1}, // warm-up: not counted
		{AtUS: 2e6, Class: load.OK, TTFTUS: 1e6, TPOTUS: 20e3, GotOut: 10, GotIn: 100, Cached: 50},
		{AtUS: 3e6, Class: load.OK, TTFTUS: 3e6, TPOTUS: 20e3, GotOut: 10, GotIn: 100},
		{AtUS: 4e6, Class: load.OK, TTFTUS: 1e6, TPOTUS: 50e3, GotOut: 10},
		{AtUS: 4e6, Class: load.OK, TTFTUS: 1e6, GotOut: 1}, // one token has no TPOT
		{AtUS: 5e6, Class: load.Refused},
	}
	s := Summarize(rs, Options{Warmup: time.Second, Duration: 6 * time.Second})
	if s.Counted != 5 || s.Good != 2 || s.Goodput != 0.4 || s.Offered != 1 || s.TTFT.N != 4 || s.TPOT.N != 3 || s.Cached != 0.25 || !s.Valid || s.Classes[load.Refused] != 1 {
		t.Fatalf("%+v", s)
	}
}

func TestLateGeneratorIsInvalid(t *testing.T) {
	s := Summarize([]load.Result{{Class: load.OK, LagUS: 50_000}}, Options{Duration: time.Second})
	if s.Valid || !strings.Contains(s.Text(), "INVALID RUN") {
		t.Fatalf("%+v", s)
	}
	if s := Summarize(nil, Options{}); s.Valid {
		t.Fatal("an empty run is not valid")
	}
}

func TestOneTargetGivenKeepsTheDefaultOfTheOther(t *testing.T) {
	rs := []load.Result{{Class: load.OK, TTFTUS: 1_000_000, TotalUS: 2_000_000, GotOut: 10, TPOTUS: 35_000}}
	s := Summarize(rs, Options{Targets: Targets{TPOT: 40 * time.Millisecond}, Duration: time.Second})
	if s.Good != 1 {
		t.Fatalf("good %d: the missing target was read as zero", s.Good)
	}
}
