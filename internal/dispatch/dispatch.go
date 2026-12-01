// Package dispatch is the stage that places a request: it builds the table of places that serve the model,
// lets the policy order it, and tries them one after another until one answers or nothing may be tried. It
// joins capacity (who can take it), provider (how it is spelled and what a failure means), route (the
// order) and the sender (the wire); none of those know each other.
//
// Invariants:
//   - at most MaxAttempts sends per request, and none after the client received anything;
//   - every lease is given back exactly once, also on panic, cancel and reload;
//   - a request uses one table from start to end; a reload affects later requests only;
//   - the received body is never copied (pieces), however many attempts there are.
package dispatch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Vist233/tracer/internal/capacity"
	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/provider"
	"github.com/Vist233/tracer/internal/proxy"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/route"
	"github.com/Vist233/tracer/internal/telemetry"
)

// MaxAttempts is the most sends of one request; budget sizes a concurrency slot by it.
const MaxAttempts = 3

// Overload failures and broken answers with no time named rest a place after overloadStrikes in a row over at
// least overloadOver without a sign of life: one can be a dead pooled connection (BUG-22), many can be one
// moment or a provider that fails now and then (BUG-27). One request that itself waited overloadSilent without
// any sign of life is enough (BUG-29), kept well above normal TTFT (R7) and below the header timeout (30 s plus
// the prompt's reading time, timeouts.prefill_tokens_per_second).
const (
	overloadStrikes = 3
	overloadOver    = 5 * time.Second
	overloadSilent  = 12 * time.Second
)

// Spec describes one channel of a configuration.
type Spec struct {
	ID, BaseURL, APIKey string
	Profile             *provider.Profile
	Models              map[string]string // public → the channel's id
	GrantedOnly         bool              // only keys that were granted it (a plan channel, D-48)
}

// Send is the sender's method (proxy.Sender.Send), a field so tests can replace the wire.
type Send func(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext, up *proxy.Upstream, body protocol.Pieces) (proxy.Failure, error)

type channel struct {
	Spec
	up  *proxy.Upstream
	cap *capacity.Channel
}

// table is an immutable configuration.
type table struct {
	channels map[string]*channel
	order    map[string][]*channel // public model → places in the owner's order
	models   []string
}

// Metrics are the stage's numbers.
type Metrics struct {
	Attempts  telemetry.CounterVec
	Decide    *telemetry.Histogram
	Fallback  *telemetry.Counter
	Refused   *telemetry.Counter
	Queued    *telemetry.Counter
	QueueFull *telemetry.Counter
	// CacheCredit counts prompt tokens billed as cached because the gateway lost their cache (D-70): what the
	// gateway's routing cost its owner.
	CacheCredit *telemetry.Counter
	waiting     atomic.Int64 // requests in a queue now
}

// NewMetrics registers them.
func NewMetrics(r *telemetry.Registry) *Metrics {
	m := &Metrics{
		Attempts:    r.CounterVec("tracer_attempts_total", "Sends to a channel by what came of them.", "channel", "verdict"),
		Decide:      r.Histogram("tracer_decide_seconds", "Time to build and order the placement table.", telemetry.BucketsOverhead),
		Fallback:    r.Counter("tracer_policy_fallback_total", "Decisions where the policy misbehaved and the plain order was used."),
		Refused:     r.Counter("tracer_no_place_total", "Requests refused because no place could take them."),
		Queued:      r.Counter("tracer_queued_total", "Requests that waited in the queue for a place."),
		QueueFull:   r.Counter("tracer_queue_full_total", "Requests refused because their key or model had as many waiting as allowed."),
		CacheCredit: r.Counter("tracer_cache_credit_tokens_total", "Prompt tokens billed as cached because the gateway served a conversation away from the channel holding its cache."),
	}
	r.GaugeFunc("tracer_queue_waiting", "Requests waiting in a queue now.", func() float64 { return float64(m.waiting.Load()) })
	return m
}

// Stage places requests.
type Stage struct {
	send   Send
	policy route.Policy
	clock  clock.Clock
	rnd    func() float64
	m      *Metrics
	tab    atomic.Pointer[table]

	queue  queueConfig
	qmu    sync.Mutex
	queues map[string]*turns // per public model
	book   *cacheBook        // where each conversation was last served: whose a cache miss is
}

type queueConfig struct {
	maxWait          time.Duration
	perKey, perModel int
}

// SetQueue turns the queue on (maxWait > 0) or off; call before serving.
func (s *Stage) SetQueue(maxWait time.Duration, perKey, perModel int) {
	s.queue = queueConfig{maxWait, perKey, perModel}
}

func (s *Stage) queueFor(model string) *turns {
	s.qmu.Lock()
	defer s.qmu.Unlock()
	if s.queues == nil {
		s.queues = map[string]*turns{}
	}
	q := s.queues[model]
	if q == nil {
		q = newTurns(s.queue.perKey, s.queue.perModel)
		s.queues[model] = q
	}
	return q
}

// New returns a stage without channels; call Load.
func New(send Send, policy route.Policy, clk clock.Clock, rnd func() float64, m *Metrics) *Stage {
	s := &Stage{send: send, policy: policy, clock: clk, rnd: rnd, m: m, book: newCacheBook()}
	s.tab.Store(&table{})
	return s
}

func (*Stage) Name() string { return "proxy" } // the name metrics and logs have used since phase 1

// Load builds a table and swaps it in. A failure changes nothing. Channels that did not change keep their
// connections and their state; those that did start with a clean one, because a new key or address deserves a
// try and what the old one earned says nothing about it.
func (s *Stage) Load(specs []Spec, routing map[string][]string, o proxy.UpstreamOptions) error {
	old := s.tab.Load()
	t := &table{channels: map[string]*channel{}, order: map[string][]*channel{}}
	for _, sp := range specs {
		if prev := old.channels[sp.ID]; prev != nil && prev.BaseURL == sp.BaseURL && prev.APIKey == sp.APIKey {
			ch := &channel{Spec: sp, up: prev.up, cap: prev.cap}
			// A changed profile is a new configuration of the whole channel (BUG-41). A changed mapping needs
			// nothing: places are named by the upstream model, so a new mapping is a new place (BUG-46).
			if !sameProfile(prev.Profile, sp.Profile) {
				ch.cap = &capacity.Channel{}
			}
			t.channels[sp.ID] = ch
			continue
		}
		up, err := proxy.NewUpstream(sp.ID, sp.BaseURL, sp.APIKey, o)
		if err != nil {
			return fmt.Errorf("channel %s: %w", sp.ID, err)
		}
		t.channels[sp.ID] = &channel{Spec: sp, up: up, cap: &capacity.Channel{}}
	}
	for model, ids := range routing {
		for _, id := range ids {
			ch := t.channels[id]
			if ch == nil || ch.Models[model] == "" {
				return fmt.Errorf("routing %s: channel %q does not serve it", model, id)
			}
			t.order[model] = append(t.order[model], ch)
		}
	}
	t.models = slices.Sorted(maps.Keys(t.order))
	s.tab.Store(t)
	for id, ch := range old.channels {
		if now := t.channels[id]; now == nil || now.up != ch.up {
			ch.up.CloseIdle() // connections in use finish on their own
		}
	}
	return nil
}

func sameProfile(a, b *provider.Profile) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// Models lists the public models.
func (s *Stage) Models() []string { return s.tab.Load().models }

// ModelsFor lists the models a key may use: its own models, each with a channel it may use (nil: every model).
func (s *Stage) ModelsFor(who *reqctx.Principal) []string {
	t := s.tab.Load()
	if who == nil {
		return t.models
	}
	var out []string
	for _, m := range t.models {
		if len(who.Models) > 0 && !slices.Contains(who.Models, m) {
			continue
		}
		if slices.ContainsFunc(t.order[m], func(ch *channel) bool { return !ch.GrantedOnly || slices.Contains(who.Channels, ch.ID) }) {
			out = append(out, m)
		}
	}
	return out
}

// ChannelStat is one channel's configuration that may be shown (never its address or key) and the state of
// its places: the whole channel first, then its models by name.
type ChannelStat struct {
	ID          string
	GrantedOnly bool
	Models      map[string]string
	Places      []capacity.Stat
}

// Channels returns the channels of the current table, by id.
func (s *Stage) Channels() []ChannelStat {
	t := s.tab.Load()
	out := make([]ChannelStat, 0, len(t.channels))
	for _, id := range slices.Sorted(maps.Keys(t.channels)) {
		ch := t.channels[id]
		places := ch.cap.Stats()
		slices.SortFunc(places[1:], func(a, b capacity.Stat) int { return strings.Compare(a.Model, b.Model) })
		out = append(out, ChannelStat{ID: id, GrantedOnly: ch.GrantedOnly, Models: maps.Clone(ch.Models), Places: places})
	}
	return out
}

// Close closes idle upstream connections.
func (s *Stage) Close() {
	for _, ch := range s.tab.Load().channels {
		ch.up.CloseIdle()
	}
}

// Run implements the pipeline stage.
func (s *Stage) Run(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) error {
	t0 := s.clock.Now()
	model := rc.Req.Model
	granted := func(ch *channel) bool {
		return !ch.GrantedOnly || rc.Who == nil || slices.Contains(rc.Who.Channels, ch.ID)
	}
	// places reads the current table. A request that waits in the queue reads it again before each try, so a
	// reload during the wait is seen (the old table may name channels that are gone).
	current := func() ([]*channel, error) {
		p := s.tab.Load().order[model]
		// A model or channel the key was not given looks like one that does not exist (BUG-39).
		if len(p) == 0 || rc.Who != nil && len(rc.Who.Models) > 0 && !slices.Contains(rc.Who.Models, model) || !slices.ContainsFunc(p, granted) {
			return nil, &protocol.Error{Status: http.StatusNotFound, Code: protocol.CodeModelNotFound, Message: "model " + quote(model) + " does not exist", Param: "model"}
		}
		return p, nil
	}
	// The queue (D-60): while every place rests and the earliest is free again within the queue's wait and the
	// client's own deadline, the request waits and tries again in its turn, instead of 503.
	var q *turns
	var holding, queued bool
	key := int64(0)
	if rc.Who != nil {
		key = rc.Who.KeyID
	}
	defer func() {
		if holding {
			q.give()
		}
		if queued {
			q.leave(key)
			s.m.waiting.Add(-1)
		}
	}()
	rc.Decision.Session, rc.Decision.SessionFrom = sessionOf(rc)
	tag := "" // the session value for a channel that asks for one, made at most once (D-73)
	if key := rc.Decision.Session; key != 0 {
		// Runs before the budget's settle (finalizers run in reverse order), so the bill sees the credit.
		rc.OnFinish(func(rc *reqctx.RequestContext) {
			o := &rc.Outcome
			if o.Status == http.StatusOK && o.UsageSource != "" {
				o.CacheCredit = s.book.served(key, rc.Upstream, o.Usage.PromptTokens, o.Usage.CachedTokens, s.clock.Now())
				s.m.CacheCredit.Add(uint64(o.CacheCredit))
			}
		})
	}
	sends := 0
	for {
		places, err := current()
		if err != nil {
			return err
		}
		rows := make([]route.Row, len(places))
		rc.Decision.Rows = make([]reqctx.DecisionRow, len(places))
		for i, ch := range places {
			ok, until := ch.cap.Ready(ch.Models[model], s.clock.Now())
			rows[i] = route.Row{Channel: ch.ID, Feasible: ok, Until: until, Inflight: ch.cap.Inflight()}
			switch {
			case !granted(ch):
				rows[i] = route.Row{Channel: ch.ID, Why: "not granted"}
			case !ok:
				rows[i].Why = "resting"
			}
			rc.Decision.Rows[i] = reqctx.DecisionRow{Channel: ch.ID, Feasible: rows[i].Feasible, Why: rows[i].Why, Inflight: rows[i].Inflight}
		}
		order, sane := route.Apply(s.policy, rc.Decision.Session, rows)
		if key := rc.Decision.Session; key != 0 {
			best := uint64(0)
			rc.Decision.Home = ""
			for _, ch := range places {
				if sc := route.Score(key, ch.ID); granted(ch) && (rc.Decision.Home == "" || sc > best) {
					rc.Decision.Home, best = ch.ID, sc
				}
			}
		}
		if !sane {
			rc.Decision.Fallback = true
			s.m.Fallback.Inc()
		}
		rc.Decision.DecideTime = s.clock.Since(t0)
		s.m.Decide.Observe(rc.Decision.DecideTime)
		rc.Marks.Set(reqctx.Routed, s.clock.Now())

		var last error // why the last place that was tried did not answer
		for _, i := range order {
			if sends == MaxAttempts {
				break
			}
			ch := places[i]
			lease, until := ch.cap.Reserve(ch.Models[model], s.clock.Now())
			if lease == nil { // taken by someone else since the table was built
				rows[i].Until, rows[i].Feasible = until, false
				continue
			}
			rc.OnFinish(func(*reqctx.RequestContext) { lease.Cancel() }) // panic, cancel: give it back
			if holding {                                                 // this request has a place: the next waiting key may try
				q.give()
				holding = false
			}
			body, perr := ch.Profile.Translate(rc.Req, ch.Models[model])
			if perr != nil { // this place cannot take the request as it is; another may
				lease.Cancel()
				last, rows[i].Feasible = perr, false
				continue
			}
			sends++
			rc.Forward = ch.Profile.Forward // the client headers this channel needs (D-43: a profile names them)
			rc.SessionHeader, rc.SessionValue = "", ""
			if name := ch.Profile.SessionHeader; name != "" && rc.Decision.Session != 0 {
				if tag == "" {
					tag = sessionTag(rc)
				}
				rc.SessionHeader, rc.SessionValue = name, tag
			}
			// Could another place still take it? Then this one may rest longer. A place that failed in this
			// request is no longer open (R5): the last place standing is alone.
			alone := true
			for j := range rows {
				alone = alone && (j == i || !rows[j].Feasible)
			}
			again, until, err := s.attempt(ctx, w, rc, ch, lease, body, alone)
			if !again { // answered, or nothing more may be tried
				return err
			}
			last = err // nil when the place only said "later": refuse then answers with the time
			rows[i].Until, rows[i].Feasible = until, false
		}
		if last != nil {
			return last
		}
		until, wait := route.Earliest(rows), s.queue.maxWait
		limit := t0.Add(wait)
		if dl, ok := ctx.Deadline(); ok && dl.Before(limit) {
			limit = dl
		}
		if wait <= 0 || sends == MaxAttempts || until.IsZero() || until.After(limit) {
			return s.refuse(rows, nil)
		}
		if holding {
			q.give()
			holding = false
		}
		if !queued {
			q = s.queueFor(model)
			if !q.admit(key) {
				s.m.QueueFull.Inc()
				return s.refuse(rows, nil)
			}
			queued = true
			s.m.Queued.Inc()
			s.m.waiting.Add(1)
		}
		waitFrom := s.clock.Now()
		timer := s.clock.NewTimer(until.Sub(waitFrom))
		select {
		case <-timer.C():
		case <-ctx.Done():
			timer.Stop()
			rc.Queued += s.clock.Since(waitFrom)
			return s.refuse(rows, nil)
		}
		got := q.take(ctx, key)
		rc.Queued += s.clock.Since(waitFrom)
		if !got {
			return s.refuse(rows, nil)
		}
		holding = true
	}
}

// attempt sends once and gives the lease back. again reports whether another place may be tried.
func (s *Stage) attempt(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext, ch *channel, lease *capacity.Lease, body protocol.Pieces, alone bool) (again bool, until time.Time, err error) {
	start := s.clock.Now()
	var failed proxy.Failure
	note := func(verdict string) {
		a := reqctx.Attempt{Channel: ch.ID, Verdict: verdict, MS: float64(s.clock.Since(start).Microseconds()) / 1000, Status: failed.Status}
		if len(failed.Body) > 0 {
			a.Said = ch.up.Scrub(failed.Body) // the provider's own words, for the failure log (OP-6)
		}
		if !until.IsZero() {
			a.RestS = math.Round(until.Sub(s.clock.Now()).Seconds()*10) / 10
		}
		rc.Decision.Attempts = append(rc.Decision.Attempts, a)
		s.m.Attempts.With(ch.ID, verdict).Inc()
	}
	rc.OnContent = lease.Answered
	f, err := s.send(ctx, w, rc, ch.up, body)
	var pe *protocol.Error
	switch {
	case err == nil:
		lease.Success(0)
		note(provider.OK.String())
		return false, until, nil
	case ctx.Err() != nil, errors.Is(err, protocol.ErrClientGone), errors.As(err, &pe) && pe.Code == protocol.CodeClientTimeout:
		lease.Cancel() // the client left: says nothing about the place
		note("client_gone")
		return false, until, err
	}
	now := s.clock.Now()
	failed = f
	v := ch.Profile.Classify(provider.Failure{Status: f.Status, Header: f.Header, Body: f.Body, Started: f.Started}, now)
	switch {
	case v.Kind == provider.Client:
		lease.Judged() // the place is alive and judged the request; a probe it judged ends no rest
	case v.Kind.Retryable(), v.Kind == provider.Cut:
		channelWide := v.Scope == provider.ScopeChannel
		until = v.RestUntil(now, lease.Fails(channelWide), s.rnd(), alone)
		rest := capacity.Rest{Channel: channelWide, Until: until, At: now, Broken: v.Kind == provider.Cut, Reason: v.Kind.String()}
		if (v.Kind == provider.Overload || v.Kind == provider.Cut) && v.RetryAt.IsZero() {
			rest.After, rest.Over = overloadStrikes, overloadOver
			if v.Kind == provider.Overload {
				rest.Silent = overloadSilent
			}
		}
		if !lease.Fail(rest) {
			until = time.Time{}
		}
	default:
		lease.Cancel()
	}
	note(v.Kind.String())
	if f.Started || !v.Kind.Retryable() {
		return false, until, err
	}
	// What the failed attempt recorded is not the request's outcome.
	rc.Outcome = reqctx.Outcome{}
	return true, until, clientError(v, err)
}

// clientError is what the client is told if this was the last place: our limits and credentials at a
// provider are not the client's business.
func clientError(v provider.Verdict, err error) error {
	switch v.Kind {
	case provider.Rate, provider.Plan:
		return nil // refuse() answers with the time
	case provider.Auth, provider.Money, provider.Config:
		return &protocol.Error{Status: http.StatusBadGateway, Code: protocol.CodeUpstream, Message: "upstream error"}
	}
	return err
}

// refuse ends a request no place answered.
func (s *Stage) refuse(rows []route.Row, last error) error {
	if last != nil {
		return last
	}
	s.m.Refused.Inc()
	e := &protocol.Error{Status: http.StatusServiceUnavailable, Code: protocol.CodeOverloaded, Message: "no capacity for this model right now", RetryAfter: 1}
	if t := route.Earliest(rows); !t.IsZero() {
		e.RetryAfter = int(min(max(math.Ceil(t.Sub(s.clock.Now()).Seconds()), 1), 24*3600))
	}
	return e
}

func quote(s string) string {
	if len(s) > 100 {
		s = s[:100]
	}
	b, _ := json.Marshal(s)
	return string(b)
}

// sessionTag is the value of a profile's session_header: the account and the conversation key hashed together,
// 32 hex digits. Stable across turns, different for every account, and nothing the client wrote (D-73).
func sessionTag(rc *reqctx.RequestContext) string {
	var b [16]byte
	if rc.Who != nil {
		binary.BigEndian.PutUint64(b[:8], uint64(rc.Who.AccountID))
	}
	binary.BigEndian.PutUint64(b[8:], rc.Decision.Session)
	sum := sha256.Sum256(b[:])
	return hex.EncodeToString(sum[:16])
}

// SessionHeaders name a conversation in request headers, in the order they are read.
var SessionHeaders = []string{"X-Session-Id", "X-Opencode-Session"}

// sessionOf finds the conversation a request belongs to (route.SessionKey): the client's prompt_cache_key
// (OpenAI's name for exactly this), a session header, or else the conversation's opening messages.
func sessionOf(rc *reqctx.RequestContext) (uint64, string) {
	if rc.Req == nil {
		return 0, ""
	}
	if i, n := rc.Req.Find("prompt_cache_key"); n == 1 {
		if v := rc.Req.Value(i); len(v) > 2 && v[0] == '"' {
			return route.SessionKey(v, nil), "key"
		}
	}
	for _, h := range SessionHeaders {
		if v := rc.Header.Get(h); v != "" {
			return route.SessionKey([]byte(v), nil), "header"
		}
	}
	if o := rc.Req.Opening; o.Present() {
		return route.SessionKey(nil, rc.Req.Body[o.Start:o.End]), "opening"
	}
	return 0, ""
}
