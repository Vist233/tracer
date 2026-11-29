package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// stream handles a streaming request: wait for headers, then relay events one by one.
func (s *call) stream(ctx, upCtx context.Context, cancel context.CancelCauseFunc, w http.ResponseWriter,
	rc *reqctx.RequestContext, req *http.Request, bodyLen int, total time.Duration) error {

	extra := s.T.prefill(bodyLen)
	header, first := s.T.UpstreamHeader+extra, s.T.FirstContent+extra
	timer := &phaseTimer{cancel: cancel}
	timer.set(phaseHeader, header)
	defer timer.stop()

	// Before the first event nothing is sent (a retry is still possible). If the wait is long, SSE
	// comment lines keep Cloudflare's 100 s idle cut away (BUG-11; clients ignore comments).
	r := relay{s: s, w: w, rc: rc, rcw: http.NewResponseController(w), timer: timer, cancel: cancel,
		ka: startKeepAlive(w, s.T, true, false)}
	defer r.stopKeepAlive()
	defer func() { s.fail.Started = s.fail.Started || r.started }()

	resp, err := s.up.client.Do(req)
	if err != nil {
		pe, ok := connectError(ctx, upCtx, err, header, total)
		if !ok {
			return ctx.Err()
		}
		return r.failEarly(pe)
	}
	defer resp.Body.Close()
	rc.Marks.Set(reqctx.UpFirst, s.Clock.Now())
	if resp.StatusCode != http.StatusOK {
		timer.stop()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxFailureBody))
		s.fail = Failure{Status: resp.StatusCode, Header: resp.Header, Body: b}
		return r.failEarly(statusError(resp.StatusCode, b, s.up))
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		// Status 200 but not a stream (some providers answer errors this way): report the
		// upstream's message instead of a vague "closed early" (BUG-13).
		timer.stop()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxFailureBody))
		s.fail = Failure{Status: resp.StatusCode, Header: resp.Header, Body: b}
		return r.failEarly(notStreamError(b, s.up))
	}
	timer.set(phaseFirstContent, first)

	s.M.OpenStreams.Add(1)
	defer s.M.OpenStreams.Add(-1)

	r.clientWantsUsage = rc.Req.IncludeUsage
	err = r.loop(resp.Body)
	r.stopKeepAlive() // before deciding how to report: keep-alive may already have sent status 200
	if err != nil && rc.Outcome.FinishReason == "" && rc.Outcome.UsageSource == UsageUpstream {
		rc.Outcome.UsageSource = UsagePartial // running counts on every event (Command Code)
	}
	estimateUsage(rc, bodyLen, r.contentEvents, s.SettleBytesPerToken)
	if err == nil {
		return nil
	}
	var pe *protocol.Error
	if errors.Is(err, protocol.ErrClientGone) {
		return err // net/http may cancel ctx only a moment later
	}
	isPE := errors.As(err, &pe)
	if isPE && pe.Code == protocol.CodeClientTimeout {
		return pe // the client is not reading (net/http then also cancels ctx): no error event
	}
	if ctx.Err() != nil {
		return ctx.Err() // the client left: nobody to tell
	}
	if !isPE {
		pe = streamError(upCtx, s.T.IdleGap, first, total)
	}
	if !r.started {
		return pe // nothing sent yet: the pipeline answers with a normal error response
	}
	_ = r.write(func() error { return protocol.StreamError(w, pe) }) // P1-5: error event, then close
	return pe
}

// relay is the state of one stream's event loop.
type relay struct {
	s                *call
	w                http.ResponseWriter
	rc               *reqctx.RequestContext
	rcw              *http.ResponseController
	timer            *phaseTimer
	cancel           context.CancelCauseFunc
	clientWantsUsage bool
	ka               *keepAlive // nil once stopped

	started       bool // response headers sent (by the first event or by keep-alive)
	wroteEvent    bool // at least one upstream event forwarded
	gotContent    bool
	contentEvents int
	last          time.Time
}

// loop reads, classifies, forwards and flushes until [DONE], an error, or the end of the stream.
func (r *relay) loop(body io.Reader) error {
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	sr := protocol.NewSSEReader(body, *bp)
	finished := false
	for {
		ev, err := sr.Next()
		if err == io.EOF {
			if finished || r.rc.Outcome.FinishReason != "" {
				return nil // some upstreams end without [DONE] after a finish reason
			}
			return errStreamCut
		}
		if errors.Is(err, protocol.ErrEventTooLarge) {
			return &protocol.Error{Status: http.StatusBadGateway, Code: protocol.CodeUpstream, Message: "upstream sent an event larger than 1 MB"}
		}
		if err != nil {
			return err
		}
		now := r.s.Clock.Now()
		if !r.last.IsZero() {
			r.s.M.EventGap.Observe(now.Sub(r.last))
		}
		r.last = now
		r.rc.Outcome.Events++

		if ev.Done {
			r.rc.Marks.Set(reqctx.UpLast, now)
			if err := r.forward(ev.Raw, false); err != nil {
				return err
			}
			r.rc.Marks.Set(reqctx.ClLast, r.s.Clock.Now())
			finished = true
			continue
		}

		chunk, cerr := protocol.ClassifyChunk(ev.Data)
		if cerr != nil {
			r.s.M.InvalidEvents.Inc() // not ours to judge: forward as received
		}
		if chunk.Err != nil {
			// The upstream reported an error mid-stream; its text may name the upstream's address or
			// key, so it is sanitized like every other upstream message (BUG-14).
			r.s.fail = Failure{Status: http.StatusOK, Body: append([]byte(nil), ev.Data[:min(len(ev.Data), maxFailureBody)]...)}
			chunk.Err.Message = sanitize(chunk.Err.Message, r.s.up)
			return chunk.Err
		}
		if chunk.FinishReason != "" {
			r.rc.Outcome.FinishReason = chunk.FinishReason
		}
		if chunk.HasContent {
			r.contentEvents++
			if !r.gotContent {
				r.gotContent = true
				r.rc.Marks.Set(reqctx.UpContent, now)
				r.rc.Content()
			}
		}
		// The first-content timer runs until content arrives; from then on, every event pushes
		// the idle deadline out.
		if r.gotContent {
			r.timer.set(phaseIdle, r.s.T.IdleGap)
		}
		if chunk.HasUsage {
			recordUsage(r.rc, chunk.Usage)
			if !r.clientWantsUsage && chunk.Choices == 0 {
				// A usage-only event forced by the gateway (P1-7): not the client's to see. An event
				// that also carries choices (some providers put usage on the last content event) is
				// forwarded, or the finish reason and final text would be lost (BUG-12).
				continue
			}
		}
		if err := r.forward(ev.Raw, chunk.HasContent); err != nil {
			return err
		}
		r.rc.Marks.Set(reqctx.ClLast, r.s.Clock.Now())
		if !r.gotContent {
			// A role-only event is out and the prefill may still be running for longer than
			// Cloudflare's idle cut (BUG-17). A few events at most, so a timer per event is cheap.
			r.ka = startKeepAlive(r.w, r.s.T, true, true)
		}
	}
}

var errStreamCut = errors.New("stream ended without [DONE]")

// stopKeepAlive stops the keep-alive timer; afterwards only the relay writes. Idempotent.
func (r *relay) stopKeepAlive() {
	if r.ka == nil {
		return
	}
	started, spaces := r.ka.stop()
	r.ka = nil
	if started {
		r.started = true
		if !r.rc.Outcome.KeepAlive {
			r.rc.Outcome.KeepAlive = true
			r.s.M.KeepAlive.Inc()
		}
		r.s.M.KeepAliveSpaces.Add(uint64(spaces))
	}
}

// failEarly reports an error that happened before the first event: as a normal error response if
// nothing was sent, as an SSE error event if keep-alive already sent status 200.
func (r *relay) failEarly(pe *protocol.Error) error {
	r.stopKeepAlive()
	if r.started {
		r.s.M.LateErrors.Inc()
		_ = r.write(func() error { return protocol.StreamError(r.w, pe) })
	}
	return pe
}

// forward writes one event and flushes it.
func (r *relay) forward(raw []byte, content bool) error {
	first := !r.wroteEvent
	r.stopKeepAlive()
	if first {
		r.rc.Marks.Set(reqctx.UpEvent, r.last)
	}
	if !r.started {
		setStreamHeaders(r.w.Header())
		r.w.WriteHeader(http.StatusOK)
		r.started = true
	}
	if err := r.write(func() error { _, err := r.w.Write(raw); return err }); err != nil {
		return err
	}
	r.rc.Keep(raw)
	r.wroteEvent = true
	now := r.s.Clock.Now()
	if first {
		r.rc.Marks.Set(reqctx.ClFirst, now)
		r.rc.ReleaseBody() // no retry is possible after the first byte
	}
	if content {
		if _, ok := r.rc.Marks.Get(reqctx.ClContent); !ok {
			r.rc.Marks.Set(reqctx.ClContent, now) // client-view TTFT (D-43)
		}
	}
	return nil
}

// write performs one write and flush under the per-write deadline. A failure means the client is
// gone or not reading; the upstream is cancelled either way.
func (r *relay) write(f func() error) error {
	_ = r.rcw.SetWriteDeadline(time.Now().Add(r.s.T.ClientWrite))
	err := f()
	if err == nil {
		err = r.rcw.Flush()
	}
	if err != nil {
		r.cancel(errClientWrite)
		return clientWriteError(err)
	}
	return nil
}
