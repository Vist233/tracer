// Package report turns results into numbers: percentiles, goodput, error classes, and whether the
// run is valid at all.
package report

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"loadgen/load"
)

// Targets decide whether a request counts as good (goodput).
type Targets struct {
	TTFT, TPOT time.Duration
}

// Default targets: first-principles.md §2 (30 tokens/s floor).
var Default = Targets{TTFT: 2 * time.Second, TPOT: 33 * time.Millisecond}

// Options select what is counted.
type Options struct {
	Targets  Targets
	Warmup   time.Duration // requests planned before this are sent but not counted
	Duration time.Duration // the trace's duration
	MaxLag   time.Duration // validity limit on the p99 send lag (default 10 ms)
}

// Dist is a latency distribution in milliseconds.
type Dist struct {
	N                  int     `json:"n"`
	Mean               float64 `json:"mean"`
	P50, P90, P99, Max float64
}

// Summary is the result of one run.
type Summary struct {
	Counted   int            `json:"counted"`
	Offered   float64        `json:"offered_rps"`
	Good      int            `json:"good"`
	GoodRatio float64        `json:"good_ratio"`
	Goodput   float64        `json:"goodput_rps"`
	OutTokS   float64        `json:"output_tokens_per_s"`
	Cached    float64        `json:"cached_ratio"`
	Classes   map[string]int `json:"classes"`
	TTFT      Dist           `json:"ttft_ms"`
	Service   Dist           `json:"service_ttft_ms"` // TTFT from the actual send: for comparing tiny differences in a valid run
	TPOT      Dist           `json:"tpot_ms"`
	MaxGap    Dist           `json:"max_gap_ms"`
	Lag       Dist           `json:"lag_ms"`
	Valid     bool           `json:"valid"`
	Why       string         `json:"why,omitempty"`
}

// Summarize computes the summary. Failed requests have no latency but still count against goodput:
// dropping them would make an overloaded server look fast.
func Summarize(rs []load.Result, o Options) Summary {
	if o.Targets.TTFT == 0 {
		o.Targets.TTFT = Default.TTFT
	}
	if o.Targets.TPOT == 0 {
		o.Targets.TPOT = Default.TPOT
	}
	if o.MaxLag == 0 {
		o.MaxLag = 10 * time.Millisecond
	}
	s := Summary{Classes: map[string]int{}}
	window := (o.Duration - o.Warmup).Seconds()
	var ttft, service, tpot, gap, lag []float64
	tokens, in, cached := 0, 0, 0
	for _, r := range rs {
		if r.AtUS < o.Warmup.Microseconds() {
			continue
		}
		s.Counted++
		s.Classes[r.Class]++
		lag = append(lag, ms(r.LagUS))
		if r.Class != load.OK {
			continue
		}
		ttft = append(ttft, ms(r.TTFTUS))
		service = append(service, ms(r.TTFTUS-r.LagUS))
		tokens += r.GotOut
		in += r.GotIn
		cached += r.Cached
		fast := r.TTFTUS <= o.Targets.TTFT.Microseconds()
		if r.GotOut > 1 {
			tpot = append(tpot, ms(r.TPOTUS))
			gap = append(gap, ms(r.MaxGapUS))
			fast = fast && r.TPOTUS <= o.Targets.TPOT.Microseconds()
		}
		if fast {
			s.Good++
		}
	}
	s.TTFT, s.Service, s.TPOT, s.MaxGap, s.Lag = dist(ttft), dist(service), dist(tpot), dist(gap), dist(lag)
	if s.Counted > 0 {
		s.GoodRatio = float64(s.Good) / float64(s.Counted)
	}
	if window > 0 {
		s.Offered = float64(s.Counted) / window
		s.Goodput = float64(s.Good) / window
		s.OutTokS = float64(tokens) / window
	}
	if in > 0 {
		s.Cached = float64(cached) / float64(in)
	}
	switch {
	case s.Counted == 0:
		s.Why = "no requests after the warm-up"
	case s.Lag.P99 > ms(o.MaxLag.Microseconds()):
		s.Why = fmt.Sprintf("the load generator itself was late (p99 %.1f ms): these numbers measure the client", s.Lag.P99)
	default:
		s.Valid = true
	}
	return s
}

func ms(us int64) float64 { return float64(us) / 1000 }

func dist(v []float64) Dist {
	if len(v) == 0 {
		return Dist{}
	}
	slices.Sort(v)
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	return Dist{N: len(v), Mean: sum / float64(len(v)), P50: Percentile(v, 0.50), P90: Percentile(v, 0.90), P99: Percentile(v, 0.99), Max: v[len(v)-1]}
}

// Percentile is the nearest-rank percentile of sorted values (always an observed value).
func Percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	i := int(p*float64(len(sorted))+0.9999999) - 1
	return sorted[min(max(i, 0), len(sorted)-1)]
}

// Text renders the summary.
func (s Summary) Text() string {
	var b strings.Builder
	row := func(name string, d Dist) {
		fmt.Fprintf(&b, "  %-8s n %-7d p50 %9.2f  p90 %9.2f  p99 %9.2f  max %9.2f ms\n", name, d.N, d.P50, d.P90, d.P99, d.Max)
	}
	fmt.Fprintf(&b, "requests %d, offered %.2f/s, good %.1f%%, goodput %.2f/s, output %.0f tok/s, cached %.1f%%\n",
		s.Counted, s.Offered, 100*s.GoodRatio, s.Goodput, s.OutTokS, 100*s.Cached)
	row("TTFT", s.TTFT)
	row("service", s.Service)
	row("TPOT", s.TPOT)
	row("max gap", s.MaxGap)
	row("send lag", s.Lag)
	var keys []string
	for k := range s.Classes {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "  %s %d\n", k, s.Classes[k])
	}
	if !s.Valid {
		fmt.Fprintf(&b, "  INVALID RUN: %s\n", s.Why)
	}
	return b.String()
}

// WriteResults writes raw results as JSON lines.
func WriteResults(w io.Writer, rs []load.Result) error {
	enc := json.NewEncoder(w)
	for i := range rs {
		if err := enc.Encode(&rs[i]); err != nil {
			return err
		}
	}
	return nil
}
