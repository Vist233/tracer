package server

import (
	"math"
	"runtime/metrics"
	"sync/atomic"
	"time"
)

// guard sheds load when the process is out of CPU (BUG-87).
//
// The open-request cap counts requests inside the handler, but when the CPU is saturated the work queues before
// the handler: in the goroutines the HTTP server starts for each connection, waiting to run. There the cap sees
// nothing (52 open requests at 8,000/s on 2 cores, with 47,604 goroutines and 755 MB queued, latency in seconds).
// What rises first is the time a runnable goroutine waits for a CPU, which the runtime measures
// (/sched/latencies:seconds). So: every sample period, the 99th percentile of that wait over the period; above
// the limit for two periods in a row, new requests are refused at the first line of the handler (cheap: no key, no
// body, no upstream) until it falls below half the limit (hysteresis, so it does not flap).
type guard struct {
	limit    time.Duration
	shedding atomic.Bool
	p99      atomic.Int64 // nanoseconds, the last sample's
	shed     atomic.Int64 // requests refused
	prev     []uint64     // the histogram's counts at the last sample (owned by the sampling goroutine)
	over     int          // periods in a row above the limit (owned by the sampling goroutine)
}

const guardMetric = "/sched/latencies:seconds"

// guardPeriod is how often the wait is sampled: short enough to react before the queue grows far, long enough
// to hold some thousands of scheduling events at the rates where it matters.
const guardPeriod = 100 * time.Millisecond

// sample reads the histogram and updates the decision.
func (g *guard) sample() {
	s := []metrics.Sample{{Name: guardMetric}}
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindFloat64Histogram {
		return
	}
	h := s[0].Value.Float64Histogram()
	if g.prev != nil { // the first reading is only the baseline: the counts since the process started say nothing about now
		g.decide(p99Since(g.prev, h.Counts, h.Buckets))
	}
	g.prev = append(g.prev[:0], h.Counts...)
}

// decide applies the limit: shedding starts after two periods in a row above it (one garbage collection or
// one burst is not an overload) and stops below half of it (hysteresis, so it does not flap).
func (g *guard) decide(p99 time.Duration) {
	g.p99.Store(int64(p99))
	switch {
	case p99 > g.limit:
		if g.over++; g.over >= 2 {
			g.shedding.Store(true)
		}
	case p99 < g.limit/2:
		g.over = 0
		g.shedding.Store(false)
	default:
		g.over = 0
	}
}

// p99Since is the 99th percentile of the events counted between two readings of a cumulative histogram, as
// the upper bound of its bucket (buckets[i] to buckets[i+1] holds counts[i]). 0 when nothing was counted.
func p99Since(prev, counts []uint64, buckets []float64) time.Duration {
	var total uint64
	delta := make([]uint64, len(counts))
	for i, c := range counts {
		if i < len(prev) && prev[i] <= c {
			c -= prev[i]
		}
		delta[i] = c
		total += c
	}
	if total == 0 {
		return 0
	}
	want := total - total/100 // the event at the 99th percentile
	var seen uint64
	for i, c := range delta {
		if seen += c; seen >= want {
			up := buckets[i+1]
			if math.IsInf(up, 1) {
				up = buckets[i]
			}
			return time.Duration(up * float64(time.Second))
		}
	}
	return 0
}
