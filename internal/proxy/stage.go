package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/telemetry"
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
	// PrefillBytesPerSecond, when positive, adds one second per this many request bytes to the waits for the
	// upstream's headers and first content: a provider reads a prompt in time proportional to its length.
	PrefillBytesPerSecond float64
}

// prefill is the extra wait a request body of bodyLen bytes is given before the upstream answers.
func (t Timeouts) prefill(bodyLen int) time.Duration {
	if t.PrefillBytesPerSecond <= 0 || bodyLen <= 0 {
		return 0
	}
	return time.Duration(float64(bodyLen) / t.PrefillBytesPerSecond * float64(time.Second))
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
	conns := r.CounterVec("tracer_upstream_connections_total", "Upstream connections used, new or reused from the pool.", "reused")
	return &Metrics{
		OpenStreams:     r.Gauge("tracer_open_streams", "Streams currently being relayed."),
		EventGap:        r.Histogram("tracer_event_gap_seconds", "Time between consecutive upstream stream events.", telemetry.BucketsGap),
		ConnNew:         conns.With("false"),
		ConnReused:      conns.With("true"),
		KeepAlive:       r.Counter("tracer_keepalive_requests_total", "Non-stream requests that needed keep-alive spaces (D-44)."),
		KeepAliveSpaces: r.Counter("tracer_keepalive_spaces_total", "Keep-alive spaces sent."),
		LateErrors:      r.Counter("tracer_keepalive_late_errors_total", "Errors reported with status 200 after keep-alive started."),
		InvalidEvents:   r.Counter("tracer_invalid_events_total", "Stream events whose data was not valid JSON (forwarded anyway)."),
	}
}

// Sender sends one request to one upstream and relays the answer. It decides nothing: which upstream, which
// body and what a failure means are the dispatch stage's.
type Sender struct {
	Clock               clock.Clock
	T                   Timeouts
	MaxResponseBytes    int64
	SettleBytesPerToken float64
	M                   *Metrics
}

// Failure is what the upstream did when Send returns an error, for whoever decides what it means. Status 0
// means no usable response (connect error, timeout, broken answer).
type Failure struct {
	Status  int
	Header  http.Header
	Body    []byte // at most 64 KB
	Started bool   // the client has received a status line: nothing else may be tried
}

const maxFailureBody = 64 << 10

// call is one Send.
type call struct {
	*Sender
	up   *Upstream
	fail Failure
}

var bufPool = sync.Pool{New: func() any { b := make([]byte, 32<<10); return &b }}

// Send sends body to up and relays the answer to w. On success the answer is complete and Failure is empty.
// An error with nothing sent to the client (Started false) has left w untouched, so another upstream may be tried.
func (s *Sender) Send(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext, up *Upstream, body protocol.Pieces) (Failure, error) {
	c := &call{Sender: s, up: up}
	err := c.run(ctx, w, rc, body)
	if err == nil {
		return Failure{}, nil
	}
	return c.fail, err
}

func (s *call) run(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext, body protocol.Pieces) error {
	chat := rc.Req
	rc.Upstream = s.up.Name
	total := s.T.NonStreamTotal
	if chat.Stream {
		total = s.T.StreamTotal
	}
	// The cancellation tree: every cause cancels upCtx.
	tctx, cancelTotal := context.WithTimeoutCause(ctx, total, errTotal)
	defer cancelTotal()
	upCtx, cancel := context.WithCancelCause(tctx)
	defer cancel(nil)

	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(upCtx, s.trace(rc)),
		http.MethodPost, s.up.BaseURL+"/v1/chat/completions", body.Reader())
	if err != nil {
		return protocol.Internal()
	}
	// The pieces can be read again, so the transport can resend on a pooled connection that turned out dead.
	req.ContentLength = int64(body.Len())
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(body.Reader()), nil }
	setUpstreamHeaders(req.Header, rc.ID, s.up.APIKey, chat.Stream, body.Len())
	forwardHeaders(req.Header, rc.Header, rc.Forward)
	if rc.SessionHeader != "" && rc.SessionValue != "" {
		req.Header.Set(rc.SessionHeader, rc.SessionValue) // the gateway's, over any forwarded one (D-73)
	}

	if chat.Stream {
		return s.stream(ctx, upCtx, cancel, w, rc, req, len(rc.Body), total)
	}
	return s.nonStream(ctx, upCtx, w, rc, req, len(rc.Body), total)
}

// trace records when the connection was obtained and whether it came from the pool.
func (s *call) trace(rc *reqctx.RequestContext) *httptrace.ClientTrace {
	return &httptrace.ClientTrace{GetConn: func(string) {
		now := s.Clock.Now()
		rc.Marks.SetOnce(reqctx.UpSend, now)
		rc.Marks.Set(reqctx.UpGetConn, now)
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
