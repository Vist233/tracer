// Package reqctx defines the one record a request carries through the gateway: ids, timestamps,
// and the facts each stage adds. Stages communicate only through it, so they never import each
// other.
//
// Invariants:
//   - a RequestContext is owned by its request's goroutine and never shared, so it has no locks;
//   - every finalizer registered with OnFinish runs exactly once, in reverse order of
//     registration, however the request ends (error, panic, client gone);
//   - metrics, the request log, the journal and the ledger are all built from this record,
//     so no fact is computed twice.
//
// Fact types for later stages (principal, estimate, limits, credit, route) are added with the
// step that introduces each stage.
package reqctx

import (
	"context"
	"net/http"
	"net/netip"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
)

// MaxStages bounds the pipeline length so stage timings fit in a fixed array (no allocation).
const MaxStages = 12

// Principal is what a key may do. It is shared by every request with that key and never changed: a new
// snapshot makes new ones.
type Principal struct {
	KeyID, AccountID int64
	Owner            bool     // the owner's account
	Models           []string // empty: every model
	Channels         []string // granted plan channels
	Limits           Limits   // parsed when the snapshot is loaded
}

// RequestContext is everything known about one request.
type RequestContext struct {
	ID       string     // gateway-generated, time-ordered 128-bit hex: trace, idempotency and ledger key
	ClientID string     // the client's x-request-id, echoed as x-client-request-id
	ClientIP netip.Addr // CF-Connecting-IP when the peer is a trusted proxy, else the peer
	Variant  string     // experiment variant id
	Who      *Principal // the key's owner, set before the body is read; nil when the gateway has no keys

	Marks     Marks
	StageTime [MaxStages]time.Duration

	Body     []byte         // the request body as received; released at the first byte to the client
	Req      *protocol.Chat // what the parse stage learned from Body
	Upstream string         // name of the upstream that served the request
	Decision Decision       // where it could have run, and what was tried
	Response Response       // what has been sent to the client so far
	Outcome  Outcome        // how the request ended

	OnContent func() // set by the stage that chose the upstream; the sender calls it at the first content

	// The journal (nil and 0 when it is off): OnBody receives the body when it is released; the proxy keeps what
	// it sends in Answer, up to Capture bytes (AnswerCut when more was sent).
	UserAgent string
	// Header is the client's request headers, read only. Nothing from it goes upstream except the names in
	// Forward, which dispatch sets for each attempt from the channel's profile.
	Header  http.Header
	Forward []string
	// SessionHeader and SessionValue: a header the gateway sets itself for this attempt's channel (D-73); both ""
	// when the channel's profile names none or the request has no conversation.
	SessionHeader, SessionValue string
	// Queued is the time the request waited in the fair queue (dispatch adds each wait). It is not the
	// gateway's own work: the overhead leaves it out and the log shows it as ms.queue.
	Queued    time.Duration
	OnBody    func(rc *RequestContext, body []byte)
	Capture   int
	Answer    []byte
	AnswerCut bool

	finalizers  []func(*RequestContext)
	finished    bool
	bodyRelease func()
}

// SetBody stores the body and the function that returns its memory to the body budget.
func (rc *RequestContext) SetBody(b []byte, release func()) {
	rc.Body = b
	rc.bodyRelease = release
}

// ReleaseBody drops the body and returns its memory to the budget. Idempotent. The proxy calls it
// at the upstream's first byte (no retry is possible after that); Finish calls it at the latest.
func (rc *RequestContext) ReleaseBody() {
	if f := rc.OnBody; f != nil && rc.Body != nil {
		rc.OnBody = nil
		f(rc, rc.Body)
	}
	rc.Body = nil
	if f := rc.bodyRelease; f != nil {
		rc.bodyRelease = nil
		f()
	}
}

// Decision is the record of one placement: every place in the table and every attempt. No text.
type Decision struct {
	Rows       []DecisionRow
	Attempts   []Attempt
	Fallback   bool          // the policy misbehaved and the plain order was used
	DecideTime time.Duration // building the table and ordering it
	// Session is the conversation's key (route.SessionKey), 0 when unknown; SessionFrom says where it came
	// from ("key": prompt_cache_key, "header", "opening"). Home is the channel the key prefers.
	Session     uint64
	SessionFrom string
	Home        string
}

// DecisionRow is one place as it was when the decision was made.
type DecisionRow struct {
	Channel  string `json:"channel"`
	Feasible bool   `json:"feasible"`
	Why      string `json:"why,omitempty"`
	Inflight int64  `json:"inflight"`
}

// Attempt is one send.
type Attempt struct {
	Channel string  `json:"channel"`
	Verdict string  `json:"verdict"`
	RestS   float64 `json:"rest_s,omitempty"` // how long the place now rests
	MS      float64 `json:"ms"`
	Status  int     `json:"status,omitempty"` // the upstream's status on a failure
	// Said is the upstream's failure body, scrubbed of its address and key and bounded. It goes only to the
	// failure log (kept 3 days), never to the request log or the client.
	Said string `json:"-"`
}

// Response tracks bytes already sent: once Status is set, an error can no longer change it.
type Response struct {
	Status int
	Bytes  int64
}

// Started reports whether the response status line has been sent.
func (r Response) Started() bool { return r.Status != 0 }

// Outcome is how the request ended.
type Outcome struct {
	Status     int    // final HTTP status (0 if the client left before any response)
	ErrorCode  string // protocol error code, empty on success
	ErrorClass string // coarse class for metrics: client_gone, upstream, internal, rejected
	Stage      string // the stage that ended the request, empty if the pipeline completed

	Usage protocol.Usage
	// CacheCredit is prompt tokens billed as cached beyond Usage.CachedTokens: the cache the gateway lost by
	// serving a conversation's turn away from the channel that held its earlier turns (D-70).
	CacheCredit  int64
	UsageSource  string // "upstream" (exact), "upstream_partial" or "estimated" (D-43), empty if nothing was generated
	FinishReason string
	Events       int  // stream events received from the upstream
	KeepAlive    bool // non-stream keep-alive spaces were sent (D-44)
}

// New returns a record whose marks are measured from start.
func New(id string, start time.Time) *RequestContext {
	rc := &RequestContext{ID: id}
	rc.Marks.Start = start
	return rc
}

// OnFinish registers f to run when the request ends. Stages call it right after they take a
// resource, so the give-back is registered before anything can fail.
func (rc *RequestContext) OnFinish(f func(*RequestContext)) {
	rc.finalizers = append(rc.finalizers, f)
}

// Content reports that the upstream has begun to answer.
func (rc *RequestContext) Content() {
	if rc.OnContent != nil {
		rc.OnContent()
	}
}

// Finish runs the finalizers in reverse order, once. A panicking finalizer does not stop the
// others; the first panic is re-raised after all have run, so it is still reported.
func (rc *RequestContext) Finish() {
	if rc.finished {
		return
	}
	rc.finished = true
	var first any
	for i := len(rc.finalizers) - 1; i >= 0; i-- {
		func() {
			defer func() {
				if p := recover(); p != nil && first == nil {
					first = p
				}
			}()
			rc.finalizers[i](rc)
		}()
	}
	rc.finalizers = nil
	rc.ReleaseBody()
	if first != nil {
		panic(first)
	}
}

type whoKey struct{}

// WithWho carries a principal in a context, for handlers that have no RequestContext (GET /v1/models).
func WithWho(ctx context.Context, who *Principal) context.Context {
	return context.WithValue(ctx, whoKey{}, who)
}

// WhoFrom returns the principal WithWho stored, nil if none.
func WhoFrom(ctx context.Context) *Principal { w, _ := ctx.Value(whoKey{}).(*Principal); return w }

// Keep records bytes sent to the client for the journal, up to Capture. A no-op when the journal is off.
func (rc *RequestContext) Keep(b []byte) {
	if rc.Capture <= 0 {
		return
	}
	if room := rc.Capture - len(rc.Answer); len(b) > room {
		b, rc.AnswerCut = b[:max(room, 0)], true
	}
	rc.Answer = append(rc.Answer, b...)
}
