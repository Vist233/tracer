package proxy

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"llmgateway/internal/clock"
	"llmgateway/internal/protocol"
	"llmgateway/internal/reqctx"
	"llmgateway/internal/telemetry"
)

// Timeouts are the per-phase limits of hops 9–10 (P1-2, D-44).
type Timeouts struct {
	UpstreamHeader time.Duration // streams only
	FirstContent   time.Duration
	IdleGap        time.Duration
	ClientWrite    time.Duration
	StreamTotal    time.Duration
	NonStreamTotal time.Duration
	KeepAliveAfter time.Duration
	KeepAliveEvery time.Duration
}

// Metrics are the proxy's own numbers.
type Metrics struct {
	OpenStreams     *telemetry.Gauge
	EventGap        *telemetry.Histogram
	ConnNew         *telemetry.Counter
	ConnReused      *telemetry.Counter
	KeepAlive       *telemetry.Counter
	KeepAliveSpaces *telemetry.Counter
	LateErrors      *telemetry.Counter
	InvalidEvents   *telemetry.Counter
}

// NewMetrics registers the proxy metrics.
func NewMetrics(r *telemetry.Registry) *Metrics {
	conns := r.CounterVec("llmgw_upstream_connections_total", "Upstream connections used, new or reused from the pool.", "reused")
	return &Metrics{
		OpenStreams:     r.Gauge("llmgw_open_streams", "Streams currently being relayed."),
		EventGap:        r.Histogram("llmgw_event_gap_seconds", "Time between consecutive upstream stream events.", telemetry.BucketsGap),
		ConnNew:         conns.With("false"),
		ConnReused:      conns.With("true"),
		KeepAlive:       r.Counter("llmgw_keepalive_requests_total", "Non-stream requests that needed keep-alive spaces (D-44)."),
		KeepAliveSpaces: r.Counter("llmgw_keepalive_spaces_total", "Keep-alive spaces sent."),
		LateErrors:      r.Counter("llmgw_keepalive_late_errors_total", "Errors reported with status 200 after keep-alive started."),
		InvalidEvents:   r.Counter("llmgw_invalid_events_total", "Stream events whose data was not valid JSON (forwarded anyway)."),
	}
}

// Stage is the last pipeline stage: it writes the response itself.
type Stage struct {
	Up                  *Upstream
	Clock               clock.Clock
	T                   Timeouts
	MaxResponseBytes    int64
	SettleBytesPerToken float64
	M                   *Metrics
}

func (*Stage) Name() string { return "proxy" }

var bufPool = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// Run sends the request and relays the answer.
func (s *Stage) Run(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) error {
	chat := rc.Req
	body := chat.Apply(protocol.Rewrite{IncludeUsage: true}) // forced usage (P1-7); no copy if unchanged
	rc.Upstream = s.Up.Name

	total := s.T.NonStreamTotal
	if chat.Stream {
		total = s.T.StreamTotal
	}
	// The cancellation tree (step-1.6-proxy.md §3): every cause cancels upCtx.
	tctx, cancelTotal := context.WithTimeoutCause(ctx, total, errTotal)
	defer cancelTotal()
	upCtx, cancel := context.WithCancelCause(tctx)
	defer cancel(nil)

	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(upCtx, s.trace(rc)),
		http.MethodPost, s.Up.BaseURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return protocol.Internal()
	}
	setUpstreamHeaders(req.Header, rc.ID, s.Up.APIKey, chat.Stream, len(body))

	if chat.Stream {
		return s.stream(ctx, upCtx, cancel, w, rc, req, len(rc.Body), total)
	}
	return s.nonStream(ctx, upCtx, w, rc, req, len(rc.Body), total)
}

// trace records when the connection was obtained and whether it came from the pool.
func (s *Stage) trace(rc *reqctx.RequestContext) *httptrace.ClientTrace {
	return &httptrace.ClientTrace{GetConn: func(string) {
		rc.Marks.Set(reqctx.UpGetConn, s.Clock.Now())
	}, GotConn: func(info httptrace.GotConnInfo) {
		rc.Marks.Set(reqctx.UpConn, s.Clock.Now())
		if info.Reused {
			s.M.ConnReused.Inc()
		} else {
			s.M.ConnNew.Inc()
		}
	}}
}

// phaseTimer is one runtime timer that moves through the phases of a stream: response headers,
// first content, then idle gaps. When it fires it cancels the upstream context with the cause of the
// current phase. It needs no goroutine; Reset only moves the deadline.
type phaseTimer struct {
	t      *time.Timer
	phase  atomic.Int32
	cancel context.CancelCauseFunc
}

const (
	phaseHeader int32 = iota
	phaseFirstContent
	phaseIdle
)

func (p *phaseTimer) set(phase int32, d time.Duration) {
	p.phase.Store(phase)
	if p.t == nil {
		p.t = time.AfterFunc(d, p.fire)
		return
	}
	p.t.Reset(d)
}

func (p *phaseTimer) fire() {
	switch p.phase.Load() {
	case phaseHeader:
		p.cancel(errHeaderTimeout)
	case phaseFirstContent:
		p.cancel(errFirstContent)
	default:
		p.cancel(errIdle)
	}
}

func (p *phaseTimer) stop() {
	if p.t != nil {
		p.t.Stop()
	}
}
