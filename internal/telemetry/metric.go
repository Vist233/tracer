// Package telemetry holds the gateway's numbers: counters, gauges and fixed-bucket histograms on
// atomics, the Prometheus text exposition (written by hand, D-32), and the JSON-lines request log.
//
// Hides: storage of metrics, the exposition format, log files, rotation and retention.
// Invariants: observing a value never blocks and never allocates; label values are a small fixed
// set chosen by the caller (never API keys or other unbounded values); writing a log line never
// waits for a disk (a full queue drops the line and counts it).
package telemetry

import (
	"math"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// Counter only goes up.
type Counter struct{ v atomic.Uint64 }

func (c *Counter) Inc()          { c.v.Add(1) }
func (c *Counter) Add(n uint64)  { c.v.Add(n) }
func (c *Counter) Value() uint64 { return c.v.Load() }

// Gauge goes up and down.
type Gauge struct{ v atomic.Int64 }

func (g *Gauge) Add(n int64)  { g.v.Add(n) }
func (g *Gauge) Set(n int64)  { g.v.Store(n) }
func (g *Gauge) Value() int64 { return g.v.Load() }

type kind uint8

const (
	kindCounter kind = iota
	kindGauge
	kindHistogram
)

func (k kind) String() string { return [...]string{"counter", "gauge", "histogram"}[k] }

type series struct {
	labels string   // rendered `{a="b",c="d"}` or ""
	values []string // label values, for histogram bucket lines
	c      *Counter
	g      *Gauge
	gf     func() float64
	h      *Histogram
}

type family struct {
	name, help string
	kind       kind
	labelNames []string
	mu         sync.RWMutex
	series     []*series
	byKey      map[string]*series
}

// Registry owns every metric and renders them in a stable order (registration order).
type Registry struct {
	mu       sync.Mutex
	families []*family
	byName   map[string]*family
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{byName: map[string]*family{}} }

func (r *Registry) family(name, help string, k kind, labelNames []string) *family {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.byName[name]; ok {
		if f.kind != k {
			panic("telemetry: " + name + " registered with two kinds")
		}
		return f
	}
	f := &family{name: name, help: help, kind: k, labelNames: labelNames, byKey: map[string]*series{}}
	r.families = append(r.families, f)
	r.byName[name] = f
	return f
}

func (f *family) get(values []string, mk func() *series) *series {
	if len(values) != len(f.labelNames) {
		panic("telemetry: " + f.name + ": wrong number of label values")
	}
	key := strings.Join(values, "\xff")
	f.mu.RLock()
	s := f.byKey[key]
	f.mu.RUnlock()
	if s != nil {
		return s
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if s = f.byKey[key]; s != nil {
		return s
	}
	s = mk()
	s.values = append([]string(nil), values...)
	s.labels = renderLabels(f.labelNames, s.values, "", "")
	f.byKey[key] = s
	f.series = append(f.series, s)
	return s
}

// Counter registers (or returns) an unlabelled counter.
func (r *Registry) Counter(name, help string) *Counter {
	return r.CounterVec(name, help).With()
}

// Gauge registers (or returns) an unlabelled gauge.
func (r *Registry) Gauge(name, help string) *Gauge {
	f := r.family(name, help, kindGauge, nil)
	return f.get(nil, func() *series { return &series{g: &Gauge{}} }).g
}

// GaugeFunc registers a gauge read from f at exposition time (e.g. goroutines, open requests).
func (r *Registry) GaugeFunc(name, help string, fn func() float64) {
	f := r.family(name, help, kindGauge, nil)
	f.get(nil, func() *series { return &series{gf: fn} })
}

// CounterVec is a counter family with labels. With is cheap after the first call for a label set
// (one read lock and a map lookup); callers on hot paths keep the returned *Counter.
type CounterVec struct{ f *family }

func (r *Registry) CounterVec(name, help string, labelNames ...string) CounterVec {
	return CounterVec{r.family(name, help, kindCounter, labelNames)}
}

func (v CounterVec) With(values ...string) *Counter {
	return v.f.get(values, func() *series { return &series{c: &Counter{}} }).c
}

// Histogram registers (or returns) a histogram with the given upper bounds, in seconds.
func (r *Registry) Histogram(name, help string, bounds []float64) *Histogram {
	return r.HistogramVec(name, help, bounds).With()
}

// HistogramVec is a histogram family with labels.
type HistogramVec struct {
	f      *family
	bounds []float64
}

func (r *Registry) HistogramVec(name, help string, bounds []float64, labelNames ...string) HistogramVec {
	if !sort.Float64sAreSorted(bounds) {
		panic("telemetry: " + name + ": bounds not sorted")
	}
	return HistogramVec{r.family(name, help, kindHistogram, labelNames), bounds}
}

func (v HistogramVec) With(values ...string) *Histogram {
	return v.f.get(values, func() *series { return &series{h: newHistogram(v.bounds)} }).h
}

func renderLabels(names, values []string, extraName, extraValue string) string {
	if len(names) == 0 && extraName == "" {
		return ""
	}
	var b strings.Builder
	b.WriteByte('{')
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(n)
		b.WriteString(`="`)
		b.WriteString(escapeLabel(values[i]))
		b.WriteByte('"')
	}
	if extraName != "" {
		if len(names) > 0 {
			b.WriteByte(',')
		}
		b.WriteString(extraName)
		b.WriteString(`="`)
		b.WriteString(extraValue)
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

func escapeLabel(s string) string {
	if !strings.ContainsAny(s, "\\\"\n") {
		return s
	}
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return r.Replace(s)
}

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case v == math.Trunc(v) && math.Abs(v) < 1e15:
		return formatInt(int64(v))
	}
	return trimFloat(v)
}
