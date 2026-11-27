// Package experiment runs variants of the system on the same traces with fresh processes each time,
// and compares them. Each result folder holds the spec, the commit, every summary and one table.
package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"loadgen/load"
	"loadgen/report"
	"loadgen/workload"
)

// Spec describes one experiment.
type Spec struct {
	Name     string        `json:"name"`
	Mock     Mock          `json:"mock"`
	Workload workload.Spec `json:"workload"`
	Rates    []float64     `json:"rates"` // requests per second; with closed, the number of virtual users
	// Closed runs a closed loop (virtual users, as k6 or Locust) instead of the open loop: for numbers that
	// compare with other gateways' published benchmarks.
	Closed bool `json:"closed,omitempty"`
	// NonStream sends non-stream requests.
	NonStream bool      `json:"non_stream,omitempty"`
	Repeats   int       `json:"repeats"`
	WarmupS   float64   `json:"warmup_s"`
	TTFTms    float64   `json:"target_ttft_ms"` // 0: default targets
	TPOTms    float64   `json:"target_tpot_ms"`
	MaxLagMS  float64   `json:"max_lag_ms"`
	Variants  []Variant `json:"variants"`
	Capacity  *Capacity `json:"capacity,omitempty"` // search instead of fixed rates
	KeepRaw   bool      `json:"keep_raw,omitempty"`
	// Expect makes the experiment a test: per variant, over all its runs.
	Expect    map[string]Expect `json:"expect,omitempty"`
	CooldownS float64           `json:"cooldown_s,omitempty"` // pause between runs (default 1)
}

// Mock is the simulated backend.
type Mock struct {
	Profile  string  `json:"profile"`
	Step     string  `json:"step,omitempty"`
	Backends int     `json:"backends,omitempty"` // ports 18301 and up; default 1
	Faults   []Fault `json:"faults,omitempty"`
}

// Fault replaces a backend's faults at a moment of every run (an empty set heals it).
type Fault struct {
	AtS     float64        `json:"at_s"`
	Backend int            `json:"backend"`
	Set     map[string]any `json:"set"`
}

// Variant is one system under test. Direct skips the gateway; Config is merged over the base config.
type Variant struct {
	Name   string         `json:"name"`
	Direct bool           `json:"direct,omitempty"`
	Config map[string]any `json:"config,omitempty"`
}

// Expect is what must hold for a variant.
type Expect struct {
	MinOK       float64 `json:"min_ok"`                 // share of counted requests that complete
	MaxUpstream float64 `json:"max_upstream,omitempty"` // requests sent upstream per counted request, all backends (0: any)
}

// check reports every expectation that does not hold.
func (s Spec) check(runs []Run) error {
	var errs []error
	for name, e := range s.Expect {
		ok, all, sent := 0, 0, uint64(0)
		for _, r := range runs {
			if r.Variant != name {
				continue
			}
			if !r.Summary.Valid {
				errs = append(errs, fmt.Errorf("%s at %g/s: invalid run: %s", name, r.Rate, r.Summary.Why))
			}
			ok, all = ok+r.Summary.Classes[load.OK], all+r.Summary.Counted
			for _, n := range r.Sent {
				sent += n
			}
		}
		if got := float64(ok) / float64(max(all, 1)); got < e.MinOK {
			errs = append(errs, fmt.Errorf("%s: %.1f%% ok, want %.1f%%", name, 100*got, 100*e.MinOK))
		}
		if got := float64(sent) / float64(max(all, 1)); e.MaxUpstream > 0 && got > e.MaxUpstream {
			errs = append(errs, fmt.Errorf("%s: %.3f upstream requests per request, want at most %g", name, got, e.MaxUpstream))
		}
	}
	return errors.Join(errs...)
}

// Capacity searches the highest rate at which at least Good of the requests meet the targets.
type Capacity struct {
	Lo, Hi float64
	Good   float64
	Steps  int
}

// ReadSpec parses a spec; unknown fields are errors.
func ReadSpec(b []byte) (Spec, error) {
	var s Spec
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&s); err != nil {
		return s, err
	}
	return s, s.Validate()
}

// Validate reports a spec that cannot run.
func (s Spec) Validate() error {
	names := map[string]bool{}
	for _, v := range s.Variants {
		if v.Name == "" || names[v.Name] || strings.ContainsAny(v.Name, "/ ") {
			return fmt.Errorf("variant name %q must be unique, without spaces or slashes", v.Name)
		}
		names[v.Name] = true
		if v.Direct && v.Config != nil {
			return fmt.Errorf("variant %q: direct has no gateway config", v.Name)
		}
	}
	for name := range s.Expect {
		if !names[name] {
			return fmt.Errorf("expect names an unknown variant %q", name)
		}
	}
	switch {
	case s.Name == "" || len(s.Variants) == 0 || s.Mock.Profile == "":
		return errors.New("name, mock.profile and at least one variant are required")
	case s.Mock.Backends < 0 || s.Mock.Backends > 8:
		return errors.New("mock.backends must be at most 8")
	case slices.ContainsFunc(s.Mock.Faults, func(f Fault) bool {
		return f.AtS < 0 || f.AtS >= s.Workload.DurationS || f.Backend < 0 || f.Backend >= max(s.Mock.Backends, 1) || f.Set == nil
	}):
		return errors.New("mock.faults: at_s must be inside the workload, backend must exist, set is required")
	case s.Closed && s.Capacity != nil:
		return errors.New("closed takes a list of virtual users in rates, not a capacity search")
	case s.Capacity == nil && len(s.Rates) == 0:
		return errors.New("rates or capacity is required")
	case s.Capacity != nil && (len(s.Variants) != 1 || !(s.Capacity.Lo > 0) || !(s.Capacity.Hi > s.Capacity.Lo) || s.Capacity.Steps < 1 || !(s.Capacity.Good > 0)):
		return errors.New("capacity needs one variant, 0 < lo < hi, good > 0 and steps >= 1")
	case s.Repeats < 1:
		return errors.New("repeats must be at least 1")
	case s.WarmupS < 0 || s.WarmupS >= s.Workload.DurationS:
		return errors.New("warmup_s must be shorter than the workload")
	}
	return nil
}

// Run is one measured run.
type Run struct {
	Variant string         `json:"variant"`
	Rate    float64        `json:"rate"`
	Repeat  int            `json:"repeat"`
	Summary report.Summary `json:"summary"`
	Usage   Usage          `json:"gateway"`
	Sent    []uint64       `json:"upstream_requests"` // received by each backend
}

// Exec runs one variant on one trace. The default starts real processes; tests replace it.
type Exec func(ctx context.Context, s Spec, v Variant, rate float64, repeat int) (Run, []load.Result, error)

// Do runs the experiment and writes its result folder.
func Do(ctx context.Context, s Spec, dir, commit string, exec Exec, progress func(string)) ([]Run, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := writeJSON(filepath.Join(dir, "spec.json"), s); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "commit.txt"), []byte(commit+"\n"), 0o644); err != nil {
		return nil, err
	}
	var runs []Run
	one := func(v Variant, rate float64, rep int) (Run, error) {
		r, raw, err := exec(ctx, s, v, rate, rep)
		if err != nil {
			return r, fmt.Errorf("%s at %g/s, repeat %d: %w", v.Name, rate, rep, err)
		}
		runs = append(runs, r)
		if s.KeepRaw {
			var b bytes.Buffer
			_ = report.WriteResults(&b, raw)
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("raw-%s-%g-%d.jsonl", v.Name, rate, rep)), b.Bytes(), 0o644); err != nil {
				return r, err
			}
		}
		progress(fmt.Sprintf("%s rate %g repeat %d\n%s", v.Name, rate, rep, r.Summary.Text()))
		return r, writeJSON(filepath.Join(dir, "runs.json"), runs) // after every run: a crash loses nothing
	}
	var err error
	extra := ""
	if c := s.Capacity; c != nil {
		extra, err = search(*c, func(rate float64) (Run, error) { return one(s.Variants[0], rate, 0) })
	} else {
		err = sweep(s, one)
	}
	if err != nil {
		return runs, err
	}
	if err := os.WriteFile(filepath.Join(dir, "table.md"), []byte(Table(s, runs)+extra), 0o644); err != nil {
		return runs, err
	}
	return runs, s.check(runs)
}

// sweep runs every rate, repeat and variant; the variant order rotates, so slow drift of the
// machine does not favour one variant.
func sweep(s Spec, one func(Variant, float64, int) (Run, error)) error {
	for _, rate := range s.Rates {
		for rep := range s.Repeats {
			for k := range s.Variants {
				if _, err := one(s.Variants[(k+rep)%len(s.Variants)], rate, rep); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// search is a bisection on the rate, geometric because capacities span orders of magnitude.
func search(c Capacity, at func(float64) (Run, error)) (string, error) {
	lo, hi := c.Lo, c.Hi
	found := 0.0
	for i := range c.Steps {
		rate := round3(math.Sqrt(lo * hi))
		if i == 0 {
			rate = c.Lo // the bracket must hold at its lower end
		}
		r, err := at(rate)
		if err != nil {
			return "", err
		}
		if !r.Summary.Valid {
			return "", fmt.Errorf("at %g/s: %s", rate, r.Summary.Why)
		}
		if r.Summary.GoodRatio >= c.Good {
			lo, found = rate, rate
		} else if i == 0 {
			return "", fmt.Errorf("even %g/s misses the targets (good %.1f%%)", rate, 100*r.Summary.GoodRatio)
		} else {
			hi = rate
		}
	}
	return fmt.Sprintf("\nCapacity (at least %.0f%% of requests meet the targets): %g requests/s; first failing rate tried: %g.\n", 100*c.Good, found, hi), nil
}

// Table compares variants: the median over repeats, and the spread (max − min) ÷ median of the
// two latencies, so a difference smaller than the spread is not read as a result.
func Table(s Spec, runs []Run) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\nMedian of %d repeat(s); ± is (max − min) ÷ median. Times in ms.\n\n", s.Name, s.Repeats)
	b.WriteString("| rate | variant | good | goodput/s | TTFT p50 | TTFT p99 | service TTFT p50 | service TTFT p99 | TPOT p50 | TPOT p99 | lag p99 | gateway overhead mean | peak open | heap KB/stream | RSS KB/stream | CPU s/1000 req | outcomes | upstream requests | invalid |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
	type key struct {
		rate float64
		v    string
	}
	var order []key
	by := map[key][]Run{}
	for _, r := range runs {
		k := key{r.Rate, r.Variant}
		if by[k] == nil {
			order = append(order, k)
		}
		by[k] = append(by[k], r)
	}
	slices.SortStableFunc(order, func(a, b key) int {
		switch {
		case a.rate < b.rate:
			return -1
		case a.rate > b.rate:
			return 1
		}
		return strings.Compare(a.v, b.v)
	})
	for _, k := range order {
		rs := by[k]
		med := func(f func(Run) float64) (m, spread float64) {
			var v []float64
			for _, r := range rs {
				v = append(v, f(r))
			}
			slices.Sort(v)
			m = v[len(v)/2]
			if m != 0 {
				spread = (v[len(v)-1] - v[0]) / m
			}
			return m, spread
		}
		m := func(f func(Run) float64) float64 { v, _ := med(f); return v }
		ms := func(f func(Run) float64) string {
			v, sp := med(f)
			return fmt.Sprintf("%.2f ±%.0f%%", v, 100*sp)
		}
		invalid := 0
		classes, sent := map[string]int{}, make([]uint64, len(rs[0].Sent))
		for _, r := range rs {
			for c, n := range r.Summary.Classes {
				classes[c] += n
			}
			for i, n := range r.Sent {
				sent[i] += n
			}
			if !r.Summary.Valid {
				invalid++
			}
		}
		u := func(f func(Usage) float64) string {
			if v := m(func(r Run) float64 { return f(r.Usage) }); v > 0 {
				return fmt.Sprintf("%.3g", v)
			}
			return "–"
		}
		fmt.Fprintf(&b, "| %g | %s | %.1f%% | %.2f | %s | %s | %s | %s | %s | %s | %.2f | %s | %s | %s | %s | %s | %s | %v | %d |\n", k.rate, k.v,
			100*m(func(r Run) float64 { return r.Summary.GoodRatio }), m(func(r Run) float64 { return r.Summary.Goodput }),
			ms(func(r Run) float64 { return r.Summary.TTFT.P50 }), ms(func(r Run) float64 { return r.Summary.TTFT.P99 }),
			ms(func(r Run) float64 { return r.Summary.Service.P50 }), ms(func(r Run) float64 { return r.Summary.Service.P99 }),
			ms(func(r Run) float64 { return r.Summary.TPOT.P50 }), ms(func(r Run) float64 { return r.Summary.TPOT.P99 }),
			m(func(r Run) float64 { return r.Summary.Lag.P99 }),
			u(func(g Usage) float64 { return g.OverheadMS }), u(func(g Usage) float64 { return g.PeakOpen }),
			u(func(g Usage) float64 { return g.HeapPerStreamKB }), u(func(g Usage) float64 { return g.RSSPerStreamKB }),
			u(func(g Usage) float64 { return g.CPUPer1000 }), strings.TrimPrefix(fmt.Sprint(classes), "map"), sent, invalid)
	}
	return b.String()
}

// Options for the report of one run.
func (s Spec) reportOptions() report.Options {
	o := report.Options{Warmup: secs(s.WarmupS), Duration: secs(s.Workload.DurationS), MaxLag: secs(s.MaxLagMS / 1000)}
	if s.TTFTms > 0 || s.TPOTms > 0 {
		o.Targets = report.Targets{TTFT: secs(s.TTFTms / 1000), TPOT: secs(s.TPOTms / 1000)}
	}
	return o
}

func secs(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}
