package telemetry

import (
	"bufio"
	"io"
	"net/http"
	"strconv"
)

// WriteText renders every metric in the Prometheus text exposition format (version 0.0.4).
func (r *Registry) WriteText(w io.Writer) error {
	bw := bufio.NewWriter(w)
	r.mu.Lock()
	families := append([]*family(nil), r.families...)
	r.mu.Unlock()
	for _, f := range families {
		f.mu.RLock()
		ss := append([]*series(nil), f.series...)
		f.mu.RUnlock()
		if len(ss) == 0 {
			continue
		}
		bw.WriteString("# HELP " + f.name + " " + f.help + "\n")
		bw.WriteString("# TYPE " + f.name + " " + f.kind.String() + "\n")
		for _, s := range ss {
			switch {
			case s.c != nil:
				bw.WriteString(f.name + s.labels + " " + strconv.FormatUint(s.c.Value(), 10) + "\n")
			case s.g != nil:
				bw.WriteString(f.name + s.labels + " " + strconv.FormatInt(s.g.Value(), 10) + "\n")
			case s.gf != nil:
				bw.WriteString(f.name + s.labels + " " + formatFloat(s.gf()) + "\n")
			case s.h != nil:
				writeHistogram(bw, f, s)
			}
		}
	}
	return bw.Flush()
}

func writeHistogram(bw *bufio.Writer, f *family, s *series) {
	cum, sum, count := s.h.Snapshot()
	values := s.values
	for i, b := range s.h.bounds {
		bw.WriteString(f.name + "_bucket" + renderLabels(f.labelNames, values, "le", formatFloat(b)) + " " + strconv.FormatUint(cum[i], 10) + "\n")
	}
	bw.WriteString(f.name + "_bucket" + renderLabels(f.labelNames, values, "le", "+Inf") + " " + strconv.FormatUint(cum[len(cum)-1], 10) + "\n")
	bw.WriteString(f.name + "_sum" + s.labels + " " + trimFloat(sum.Seconds()) + "\n")
	bw.WriteString(f.name + "_count" + s.labels + " " + strconv.FormatUint(count, 10) + "\n")
}

// Handler serves the registry at /metrics.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_ = r.WriteText(w)
	})
}

func formatInt(v int64) string { return strconv.FormatInt(v, 10) }

func trimFloat(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
