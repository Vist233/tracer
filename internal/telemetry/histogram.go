package telemetry

import (
	"sync/atomic"
	"time"
)

// Histogram counts observations into fixed buckets with one atomic per bucket. Bounds are upper
// edges in seconds. Choosing edges at the service promise (TTFT 2 s, TPOT 33 ms) makes "share of
// requests that kept the promise" an exact count instead of an interpolation (D-43).
type Histogram struct {
	bounds []float64       // seconds
	edges  []time.Duration // the same bounds, for comparison without float math
	counts []atomic.Uint64 // len(bounds)+1; the last is +Inf
	sumNs  atomic.Int64
	count  atomic.Uint64
}

func newHistogram(bounds []float64) *Histogram {
	h := &Histogram{bounds: bounds, edges: make([]time.Duration, len(bounds)), counts: make([]atomic.Uint64, len(bounds)+1)}
	for i, b := range bounds {
		h.edges[i] = time.Duration(b * float64(time.Second))
	}
	return h
}

// Observe records one duration. Lock-free, no allocation.
func (h *Histogram) Observe(d time.Duration) {
	// Binary search over the edges: the first edge >= d.
	lo, hi := 0, len(h.edges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if h.edges[mid] < d {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	h.counts[lo].Add(1)
	h.sumNs.Add(int64(d))
	h.count.Add(1)
}

// Snapshot returns cumulative bucket counts (one per bound, then +Inf), the sum and the count.
// Concurrent observations may land between reads; each value is individually exact.
func (h *Histogram) Snapshot() (cumulative []uint64, sum time.Duration, count uint64) {
	cumulative = make([]uint64, len(h.counts))
	var acc uint64
	for i := range h.counts {
		acc += h.counts[i].Load()
		cumulative[i] = acc
	}
	return cumulative, time.Duration(h.sumNs.Load()), h.count.Load()
}

// Within returns how many observations were at most bound seconds; bound must be one of the edges.
func (h *Histogram) Within(bound float64) (uint64, bool) {
	cum, _, _ := h.Snapshot()
	for i, b := range h.bounds {
		if b == bound {
			return cum[i], true
		}
	}
	return 0, false
}

// Bucket sets used by the gateway (seconds).
var (
	// TTFT and TTFB: 2 s is the promise (D-29).
	BucketsTTFT = []float64{0.025, 0.05, 0.1, 0.2, 0.3, 0.5, 0.75, 1, 1.5, 2, 3, 5, 10, 20, 30, 60, 120}
	// TPOT: 0.033 s is the promise (≥ 30 tok/s, D-9).
	BucketsTPOT = []float64{0.005, 0.01, 0.015, 0.02, 0.025, 0.033, 0.04, 0.05, 0.075, 0.1, 0.2, 0.5}
	// Gap between stream events.
	BucketsGap = []float64{0.001, 0.005, 0.01, 0.02, 0.033, 0.05, 0.1, 0.25, 0.5, 1, 5, 30, 60}
	// Gateway's own work: microseconds to milliseconds.
	BucketsOverhead = []float64{0.00001, 0.000025, 0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.1}
	// Whole requests.
	BucketsDuration = []float64{0.1, 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600, 1800}
)
