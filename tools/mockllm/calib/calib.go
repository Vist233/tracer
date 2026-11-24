// Package calib replays the A100 benchmark matrix against the engine in virtual time and compares
// the result with the measured values (inference-serving/docs/results.md, 2026-11-22).
//
// The load pattern copies `vllm bench serve` with --max-concurrency C and infinite request rate:
// C requests start at once; whenever one finishes, the next starts, until N have been sent.
package calib

import (
	"math"
	"math/rand/v2"
	"slices"
	"time"

	"mockllm/engine"
)

// Scenario is one row of the benchmark matrix.
type Scenario struct {
	Name        string
	Concurrency int
	Requests    int
	// Lengths returns input and output tokens for request i.
	Lengths func(i int, rnd *rand.Rand) (in, out int)
}

// Result holds the latency statistics of one run, in milliseconds.
type Result struct {
	TTFTp50, TTFTp99, TPOTp50, TPOTp99 float64
	OutputTokPerS                      float64
	Duration                           time.Duration
}

// Measured is one row of the A100 table.
type Measured struct {
	Scenario    string
	Concurrency int
	Requests    int
	OutTokPerS  float64
	TTFTp50     float64
	TTFTp99     float64
	TPOTp50     float64
	TPOTp99     float64
}

// A100 is the measured table for Qwen3.6-35B-A3B on the Colab A100 40 GB.
var A100 = []Measured{
	{"short", 1, 32, 126.5, 124, 128, 7.4, 7.5},
	{"short", 8, 32, 657.6, 301, 351, 11.0, 11.3},
	{"short", 32, 96, 1514.0, 652, 909, 18.6, 20.0},
	{"short", 64, 192, 2131.8, 930, 1599, 26.5, 28.8},
	{"short", 128, 384, 2603.1, 1042, 9753, 40.9, 43.6},
	{"short", 256, 768, 2663.8, 12339, 21596, 42.1, 44.1},
	{"long", 1, 16, 106.5, 483, 542, 7.5, 7.5},
	{"long", 8, 16, 528.7, 872, 985, 11.6, 13.8},
	{"long", 32, 64, 532.8, 4570, 8207, 43.5, 63.5},
	{"long", 64, 128, 524.9, 8558, 19117, 99.0, 129.1},
	{"long", 128, 256, 451.7, 39463, 62833, 138.6, 161.2},
	{"long", 256, 512, 444.5, 104658, 137209, 139.2, 165.1},
	{"sharegpt", 1, 32, 128.3, 65, 128, 7.4, 7.5},
	{"sharegpt", 8, 32, 527.6, 139, 191, 12.9, 60.4},
	{"sharegpt", 32, 96, 1064.7, 156, 517, 27.5, 48.4},
	{"sharegpt", 64, 192, 1503.1, 240, 961, 36.8, 145.0},
	{"sharegpt", 128, 384, 2055.8, 703, 1667, 53.2, 152.7},
	{"sharegpt", 256, 768, 1952.4, 12688, 15745, 59.8, 136.3},
}

// LengthsFor returns the length generator of a named scenario.
//
// short and long are fixed (random dataset 512/256 and 8192/256). sharegpt is a synthetic
// stand-in for the ShareGPT dataset: mostly short prompts with a long tail, outputs lognormal.
// It reproduces the shape (rare long prompts among short ones), not the exact dataset.
func LengthsFor(name string) func(int, *rand.Rand) (int, int) {
	switch name {
	case "short":
		return func(int, *rand.Rand) (int, int) { return 512, 256 }
	case "long":
		return func(int, *rand.Rand) (int, int) { return 8192, 256 }
	default:
		return func(_ int, r *rand.Rand) (int, int) {
			in := int(math.Exp(math.Log(150) + 1.1*r.NormFloat64()))
			if r.Float64() < 0.08 {
				in = 1000 + r.IntN(3000)
			}
			out := int(math.Exp(math.Log(180) + 0.9*r.NormFloat64()))
			return clamp(in, 4, 8000), clamp(out, 4, 1500)
		}
	}
}

func clamp(v, lo, hi int) int { return max(lo, min(hi, v)) }

// Run replays one scenario in virtual time.
func Run(p engine.Profile, sc Scenario, seed uint64) Result {
	e := engine.New(p)
	rnd := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))

	type rec struct {
		submit, first, last time.Duration
		out                 int
	}
	recs := make([]rec, sc.Requests)
	next := 0
	submit := func(now time.Duration) {
		in, out := sc.Lengths(next, rnd)
		recs[next] = rec{submit: now, out: out}
		_ = e.Submit(engine.Request{ID: uint64(next), InputTokens: in, OutputTokens: out}, now)
		next++
	}
	now := time.Duration(0)
	for next < min(sc.Concurrency, sc.Requests) {
		submit(now)
	}
	var totalOut int
	for {
		evs, dur, ok := e.Step(now)
		if !ok {
			w, has := e.NextWake()
			if !has {
				break
			}
			now = w
			continue
		}
		now += dur
		for _, ev := range evs {
			r := &recs[ev.ID]
			if ev.Generated == 1 {
				r.first = now
			}
			r.last = now
			totalOut++
			if ev.Kind == engine.Finished && next < sc.Requests {
				submit(now)
			}
		}
	}

	ttft := make([]float64, 0, len(recs))
	tpot := make([]float64, 0, len(recs))
	for _, r := range recs {
		ttft = append(ttft, ms(r.first-r.submit))
		if r.out > 1 {
			tpot = append(tpot, ms(r.last-r.first)/float64(r.out-1))
		}
	}
	return Result{
		TTFTp50:       Percentile(ttft, 50),
		TTFTp99:       Percentile(ttft, 99),
		TPOTp50:       Percentile(tpot, 50),
		TPOTp99:       Percentile(tpot, 99),
		OutputTokPerS: float64(totalOut) / now.Seconds(),
		Duration:      now,
	}
}

// RunMeasured runs the scenario that matches one measured row.
func RunMeasured(p engine.Profile, m Measured, seed uint64) Result {
	return Run(p, Scenario{
		Name:        m.Scenario,
		Concurrency: m.Concurrency,
		Requests:    m.Requests,
		Lengths:     LengthsFor(m.Scenario),
	}, seed)
}

func ms(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// Percentile uses linear interpolation between closest ranks (like numpy's default).
func Percentile(v []float64, p float64) float64 {
	if len(v) == 0 {
		return math.NaN()
	}
	s := slices.Clone(v)
	slices.Sort(s)
	pos := p / 100 * float64(len(s)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	return s[lo] + (s[hi]-s[lo])*(pos-float64(lo))
}

// InTolerance is the acceptance set of the calibration (D-38, P0-2): short and long scenarios,
// concurrency 1–64.
func InTolerance(m Measured) bool {
	return m.Scenario != "sharegpt" && m.Concurrency <= 64
}

// Error returns the fit objective over the acceptance set: absolute log error of TTFT p50 and
// TPOT p50, plus half-weighted errors of the p99s and throughput, averaged per p50 value; and the
// largest relative p50 error (the tolerance check).
func Error(p engine.Profile, seed uint64) (meanLog, worstRel float64) {
	n := 0
	for _, m := range A100 {
		if !InTolerance(m) {
			continue
		}
		r := RunMeasured(p, m, seed)
		for _, pair := range [][2]float64{{r.TTFTp50, m.TTFTp50}, {r.TPOTp50, m.TPOTp50}} {
			meanLog += math.Abs(math.Log(pair[0] / pair[1]))
			worstRel = max(worstRel, math.Abs(pair[0]/pair[1]-1))
			n++
		}
		// p99 and throughput also shape the fit (half weight), but not the tolerance check.
		for _, pair := range [][2]float64{{r.TTFTp99, m.TTFTp99}, {r.TPOTp99, m.TPOTp99}, {r.OutputTokPerS, m.OutTokPerS}} {
			meanLog += 0.5 * math.Abs(math.Log(pair[0]/pair[1]))
		}
	}
	return meanLog / float64(n), worstRel
}
