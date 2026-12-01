// Package observe turns a finished RequestContext into numbers: metrics and one request-log line
// (hop 12, basic form). It is the single place that decides what is recorded about a request, so
// metrics, the log and (later) the journal never disagree.
//
// Hides: metric names and labels, derived durations, the log line format.
// Invariants: no message text is ever recorded (D-43); label values come from small fixed sets
// (status class, error code, token kind), never from keys or models typed by clients.
package observe

import (
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/telemetry"
)

// Recorder records finished requests.
type Recorder struct {
	clock      clock.Clock
	log        *telemetry.RequestLog
	failures   *telemetry.RequestLog
	stageNames []string

	requests telemetry.CounterVec
	tokens   telemetry.CounterVec
	channel  telemetry.CounterVec // prompt and cached tokens per channel: the cache hit rate of each
	placed   telemetry.CounterVec // answered requests by where their conversation was served
	ttft     *telemetry.Histogram
	ttfb     *telemetry.Histogram
	tpot     *telemetry.Histogram
	overhead *telemetry.Histogram
	connect  *telemetry.Histogram
	duration *telemetry.Histogram
	stages   []*telemetry.Histogram

	journal Journal
}

// Journal is where full records go (internal/journal): Write never blocks, false means dropped.
type Journal interface{ Write(rec []byte) bool }

// UseJournal sends full records to j: Body writes the request part when the body is released, Done the answer
// part. Both carry the request id; a reader joins them.
func (r *Recorder) UseJournal(j Journal) { r.journal = j }

// UseFailures writes every upstream failure with the provider's words to l (the failure log).
func (r *Recorder) UseFailures(l *telemetry.RequestLog) { r.failures = l }

// failureLine is one upstream failure: what the provider said, so a refusal the gateway did not understand
// can be read and taught to the profile (OP-6). Kept telemetry.FailureKeepDays.
type failureLine struct {
	Time    string `json:"time"`
	ID      string `json:"id"`
	Channel string `json:"channel"`
	Status  int    `json:"status"`
	Verdict string `json:"verdict"`
	Said    string `json:"said"`
}

type journalRequest struct {
	Type      string `json:"type"` // "request"
	ID        string `json:"id"`
	Time      string `json:"time"`
	ClientIP  string `json:"client_ip,omitempty"`
	UserAgent string `json:"user_agent,omitempty"`
	KeyID     int64  `json:"key_id,omitempty"`
	AccountID int64  `json:"account_id,omitempty"`
	Body      string `json:"body"`
}

type journalAnswer struct {
	Type      string          `json:"type"` // "answer"
	ID        string          `json:"id"`
	Line      json.RawMessage `json:"line"`   // the request log line: decision, attempts, usage, timings, outcome
	Answer    string          `json:"answer"` // what was sent to the client: SSE events, or the JSON body
	AnswerCut bool            `json:"answer_cut,omitempty"`
}

// Body writes the request part of a journal record. It is the request's OnBody hook (reqctx).
func (r *Recorder) Body(rc *reqctx.RequestContext, body []byte) {
	if r.journal == nil {
		return
	}
	jr := journalRequest{Type: "request", ID: rc.ID, Time: rc.Marks.Start.UTC().Format(time.RFC3339Nano), UserAgent: rc.UserAgent, Body: string(body)}
	if rc.ClientIP.IsValid() {
		jr.ClientIP = rc.ClientIP.String()
	}
	if rc.Who != nil {
		jr.KeyID, jr.AccountID = rc.Who.KeyID, rc.Who.AccountID
	}
	b, err := json.Marshal(jr)
	if err == nil {
		r.journal.Write(b)
	}
}

// New registers the request metrics. stageNames are the pipeline's stages in order.
func New(reg *telemetry.Registry, log *telemetry.RequestLog, c clock.Clock, stageNames []string) *Recorder {
	r := &Recorder{
		clock: c, log: log, stageNames: stageNames,
		requests: reg.CounterVec("tracer_requests_total", "Finished requests by status class and error code.", "class", "code"),
		tokens:   reg.CounterVec("tracer_tokens_total", "Tokens by kind and source (upstream = exact, estimated = no usage reported).", "kind", "source"),
		channel:  reg.CounterVec("tracer_channel_tokens_total", "Prompt and cached prompt tokens by channel, as the upstream reported them; cached / prompt is the channel's prompt-cache hit rate.", "channel", "kind"),
		placed:   reg.CounterVec("tracer_session_requests_total", "Answered requests by where their conversation was served: home (its preferred channel), moved (another channel) or none (no conversation key).", "placed"),
		ttft:     reg.Histogram("tracer_ttft_seconds", "Client-view time to first content (promise: 2 s).", telemetry.BucketsTTFT),
		ttfb:     reg.Histogram("tracer_ttfb_seconds", "Time to the first byte sent to the client.", telemetry.BucketsTTFT),
		tpot:     reg.Histogram("tracer_tpot_seconds", "Mean time per output token after the first (promise: 33 ms).", telemetry.BucketsTPOT),
		overhead: reg.Histogram("tracer_overhead_seconds", "Gateway's own time: body read to asking for an upstream connection, plus first upstream event in hand to first byte to the client.", telemetry.BucketsOverhead),
		connect:  reg.Histogram("tracer_upstream_connect_seconds", "Waiting for an upstream connection (near zero when pooled; dial and TLS when new).", telemetry.BucketsTTFT),
		duration: reg.Histogram("tracer_request_duration_seconds", "Whole request, headers received to last byte.", telemetry.BucketsDuration),
	}
	stage := reg.HistogramVec("tracer_stage_seconds", "Time spent in each pipeline stage.", telemetry.BucketsOverhead, "stage")
	for _, n := range stageNames {
		r.stages = append(r.stages, stage.With(n))
	}
	return r
}

// Done records one finished request. It runs after the response is complete, so its cost is never
// on the client's critical path.
func (r *Recorder) Done(rc *reqctx.RequestContext) {
	rc.Marks.Set(reqctx.Done, r.clock.Now())
	o := rc.Outcome
	code := o.ErrorCode
	if code == "" {
		code = "ok"
	}
	r.requests.With(statusClass(o.Status), code).Inc()

	if o.UsageSource != "" {
		u := o.Usage
		r.tokens.With("prompt", o.UsageSource).Add(uint64(max(u.PromptTokens, 0)))
		r.tokens.With("completion", o.UsageSource).Add(uint64(max(u.CompletionTokens, 0)))
		r.tokens.With("cached", o.UsageSource).Add(uint64(max(u.CachedTokens, 0)))
		if rc.Upstream != "" && o.UsageSource != "estimated" {
			r.channel.With(rc.Upstream, "prompt").Add(uint64(max(u.PromptTokens, 0)))
			r.channel.With(rc.Upstream, "cached").Add(uint64(max(u.CachedTokens, 0)))
		}
	}
	if rc.Upstream != "" && o.Status == 200 {
		r.placed.With(placed(rc)).Inc()
	}

	m := &rc.Marks
	if d, ok := m.TTFT(); ok {
		r.ttft.Observe(d)
	}
	if d, ok := m.TTFB(); ok {
		r.ttfb.Observe(d)
	}
	if d, ok := m.TPOT(int(o.Usage.CompletionTokens)); ok {
		r.tpot.Observe(d)
	}
	if d, ok := overhead(m, rc.Queued); ok {
		r.overhead.Observe(d)
	}
	if d, ok := m.Between(reqctx.UpGetConn, reqctx.UpConn); ok {
		r.connect.Observe(d)
	}
	if d, ok := m.Between(reqctx.Recv, reqctx.ClLast); ok {
		r.duration.Observe(d)
	}
	for i, h := range r.stages {
		if rc.StageTime[i] > 0 {
			h.Observe(rc.StageTime[i])
		}
	}
	var line []byte
	if r.log != nil || r.journal != nil {
		line = r.line(rc)
	}
	if r.log != nil {
		r.log.Write(line)
	}
	if r.failures != nil {
		for _, a := range rc.Decision.Attempts {
			if a.Said == "" {
				continue
			}
			b, err := json.Marshal(failureLine{Time: r.clock.Now().UTC().Format(time.RFC3339Nano), ID: rc.ID, Channel: a.Channel, Status: a.Status, Verdict: a.Verdict, Said: a.Said})
			if err == nil {
				r.failures.Write(b)
			}
		}
	}
	if r.journal != nil && rc.Capture > 0 {
		rc.ReleaseBody() // a request that never reached the proxy still writes its request part (OnBody)
		b, err := json.Marshal(journalAnswer{Type: "answer", ID: rc.ID, Line: line, Answer: string(rc.Answer), AnswerCut: rc.AnswerCut})
		if err == nil {
			r.journal.Write(b)
		}
	}
}

// overhead is the gateway's own time on the way in (body read → asking for an upstream connection) and
// on the way out (first event in hand → first byte to the client). Connecting and waiting for the
// upstream are not in it (BUG-19): connecting has its own histogram.
// overhead is the gateway's own time: from the body read to the first send upstream, less the time waiting in
// the queue, plus from the upstream's first event to the client's first byte. Time spent on upstream attempts
// that failed (a 429 failed over) and in the queue is the providers' and the queue's, not the gateway's.
func overhead(m *reqctx.Marks, queued time.Duration) (time.Duration, bool) {
	in, ok1 := m.Between(reqctx.BodyRead, reqctx.UpSend)
	out, ok2 := m.Between(reqctx.UpEvent, reqctx.ClFirst)
	if !ok1 || !ok2 {
		return 0, false
	}
	return max(in-queued, 0) + out, true
}

// logOverhead always returns a non-negative duration for the request log's ms.overhead field (OP-3 / BUG-99):
// full round-trip overhead when available, ingress-only overhead if the request left before upstream headers,
// or recorded stage time (0 when stopped before any stage ran). Prometheus continues to observe full round-trips only.
func logOverhead(m *reqctx.Marks, rc *reqctx.RequestContext, stages int) time.Duration {
	if d, ok := overhead(m, rc.Queued); ok {
		return d
	}
	if in, ok1 := m.Between(reqctx.BodyRead, reqctx.UpSend); ok1 {
		return max(in-rc.Queued, 0)
	}
	var sum time.Duration
	for i := range min(stages, len(rc.StageTime)) {
		sum += rc.StageTime[i]
	}
	return sum
}

// placed says where a request's conversation was served: "home", "moved" or "none" (no key).
func placed(rc *reqctx.RequestContext) string {
	switch {
	case rc.Decision.Session == 0 || rc.Decision.Home == "":
		return "none"
	case rc.Upstream == rc.Decision.Home:
		return "home"
	default:
		return "moved"
	}
}

func statusClass(s int) string {
	if s == 0 {
		return "none" // the client left before any response
	}
	return strconv.Itoa(s/100) + "xx"
}

// logLine is the request log record. Field names are a contract with whatever reads the log.
type logLine struct {
	Time         string               `json:"time"`
	ID           string               `json:"id"`
	ClientID     string               `json:"client_id,omitempty"`
	ClientIP     string               `json:"client_ip"`
	Model        string               `json:"model,omitempty"`
	Stream       bool                 `json:"stream"`
	Status       int                  `json:"status"`
	ErrorCode    string               `json:"error_code,omitempty"`
	EndedIn      string               `json:"ended_in,omitempty"`
	Upstream     string               `json:"upstream,omitempty"`
	Prompt       int64                `json:"prompt_tokens"`
	Completion   int64                `json:"completion_tokens"`
	Cached       int64                `json:"cached_tokens"`
	CacheCredit  int64                `json:"cache_credit_tokens,omitempty"` // billed as cached: the gateway lost them (D-70)
	UsageSource  string               `json:"usage_source,omitempty"`
	FinishReason string               `json:"finish_reason,omitempty"`
	Events       int                  `json:"events"`
	KeepAlive    bool                 `json:"keep_alive,omitempty"`
	BytesIn      int                  `json:"bytes_in"`
	BytesOut     int64                `json:"bytes_out"`
	MS           map[string]float64   `json:"ms"`
	Rows         []reqctx.DecisionRow `json:"places,omitempty"`
	Attempts     []reqctx.Attempt     `json:"attempts,omitempty"`
	Fallback     bool                 `json:"policy_fallback,omitempty"`
	// Session is the conversation key (16 hex digits of a hash, never message text), so the cache hit rate can
	// be followed turn by turn; SessionFrom is where it came from, Home the channel it prefers.
	Session     string `json:"session,omitempty"`
	SessionFrom string `json:"session_from,omitempty"`
	Home        string `json:"home,omitempty"`
}

func (r *Recorder) line(rc *reqctx.RequestContext) []byte {
	o := rc.Outcome
	l := logLine{
		Time: rc.Marks.Start.UTC().Format(time.RFC3339Nano), ID: rc.ID, ClientID: rc.ClientID,
		Status: o.Status, ErrorCode: o.ErrorCode, EndedIn: o.Stage, Upstream: rc.Upstream,
		Prompt: o.Usage.PromptTokens, Completion: o.Usage.CompletionTokens, Cached: o.Usage.CachedTokens, CacheCredit: o.CacheCredit,
		UsageSource: o.UsageSource, FinishReason: o.FinishReason, Events: o.Events, KeepAlive: o.KeepAlive,
		BytesOut: rc.Response.Bytes, MS: map[string]float64{},
		Rows: rc.Decision.Rows, Attempts: rc.Decision.Attempts, Fallback: rc.Decision.Fallback,
	}
	if rc.ClientIP.IsValid() {
		l.ClientIP = rc.ClientIP.String() // full address, kept 14 days (D-43)
	}
	if d := rc.Decision; d.Session != 0 {
		l.Session, l.SessionFrom, l.Home = fmt.Sprintf("%016x", d.Session), d.SessionFrom, d.Home
	}
	if rc.Req != nil {
		l.Model, l.Stream, l.BytesIn = rc.Req.Model, rc.Req.Stream, len(rc.Req.Body)
	}
	ms := func(name string, d time.Duration, ok bool) {
		if ok {
			l.MS[name] = float64(d.Microseconds()) / 1000
		}
	}
	m := &rc.Marks
	d, ok := m.TTFT()
	ms("ttft", d, ok)
	d, ok = m.TTFB()
	ms("ttfb", d, ok)
	d, ok = m.TPOT(int(o.Usage.CompletionTokens))
	ms("tpot", d, ok)
	ms("overhead", logOverhead(m, rc, len(r.stageNames)), true)
	ms("queue", rc.Queued, rc.Queued > 0)
	d, ok = m.Between(reqctx.UpGetConn, reqctx.UpConn)
	ms("connect", d, ok)
	d, ok = m.Between(reqctx.Recv, reqctx.Done)
	ms("total", d, ok)
	ms("decide", rc.Decision.DecideTime, rc.Decision.DecideTime > 0)
	for i, n := range r.stageNames {
		if rc.StageTime[i] > 0 {
			l.MS["stage_"+n] = float64(rc.StageTime[i].Microseconds()) / 1000
		}
	}
	b, _ := json.Marshal(l)
	return b
}
