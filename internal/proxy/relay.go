package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"llmgateway/internal/protocol"
	"llmgateway/internal/reqctx"
)

// stream handles a streaming request: wait for headers, then relay events one by one.
func (s *Stage) stream(ctx, upCtx context.Context, cancel context.CancelCauseFunc, w http.ResponseWriter,
	rc *reqctx.RequestContext, req *http.Request, bodyLen int, total time.Duration) error {

	timer := &phaseTimer{cancel: cancel}
	timer.set(phaseHeader, s.T.UpstreamHeader)
	defer timer.stop()

	resp, err := s.Up.client.Do(req)
	if err != nil {
		pe, ok := connectError(ctx, upCtx, err, s.T.UpstreamHeader, total)
		if !ok {
			return ctx.Err()
		}
		return pe
	}
	defer resp.Body.Close()
	rc.Marks.Set(reqctx.UpFirst, s.Clock.Now())
	if resp.StatusCode != http.StatusOK {
		timer.stop()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return statusError(resp.StatusCode, b, s.Up)
	}
	timer.set(phaseFirstContent, s.T.FirstContent)

	s.M.OpenStreams.Add(1)
	defer s.M.OpenStreams.Add(-1)

	r := relay{s: s, w: w, rc: rc, rcw: http.NewResponseController(w), timer: timer, cancel: cancel,
		clientWantsUsage: rc.Req.IncludeUsage}
	err = r.loop(resp.Body)
	estimateUsage(rc, bodyLen, r.contentEvents, s.SettleBytesPerToken)
	if err == nil {
		return nil
	}
	var pe *protocol.Error
	isPE := errors.As(err, &pe)
	if isPE && pe.Code == protocol.CodeClientTimeout {
		return pe // the client is not reading (net/http then also cancels ctx): no error event
	}
	if ctx.Err() != nil {
		return ctx.Err() // the client left: nobody to tell
	}
	if !isPE {
		pe = streamError(upCtx, s.T.IdleGap, s.T.FirstContent, total)
	}
	if !r.started {
		return pe // nothing sent yet: the pipeline answers with a normal error response
	}
	_ = r.write(func() error { return protocol.StreamError(w, pe) }) // P1-5: error event, then close
	return pe
}

// relay is the state of one stream's event loop.
type relay struct {
	s                *Stage
	w                http.ResponseWriter
	rc               *reqctx.RequestContext
	rcw              *http.ResponseController
	timer            *phaseTimer
	cancel           context.CancelCauseFunc
	clientWantsUsage bool

	started       bool // response headers and at least one event sent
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
			return streamCut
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
			return chunk.Err // the upstream reported an error mid-stream
		}
		if chunk.FinishReason != "" {
			r.rc.Outcome.FinishReason = chunk.FinishReason
		}
		if chunk.HasContent {
			r.contentEvents++
			if !r.gotContent {
				r.gotContent = true
				r.rc.Marks.Set(reqctx.UpContent, now)
			}
		}
		// The first-content timer runs until content arrives; from then on, every event pushes
		// the idle deadline out.
		if r.gotContent {
			r.timer.set(phaseIdle, r.s.T.IdleGap)
		}
		if chunk.HasUsage {
			recordUsage(r.rc, chunk.Usage)
			if !r.clientWantsUsage {
				continue // forced by the gateway (P1-7): not the client's to see
			}
		}
		if err := r.forward(ev.Raw, chunk.HasContent); err != nil {
			return err
		}
		r.rc.Marks.Set(reqctx.ClLast, r.s.Clock.Now())
	}
}

var streamCut = errors.New("stream ended without [DONE]")

// forward writes one event and flushes it.
func (r *relay) forward(raw []byte, content bool) error {
	first := !r.started
	if first {
		setStreamHeaders(r.w.Header())
		r.w.WriteHeader(http.StatusOK)
		r.started = true
	}
	if err := r.write(func() error { _, err := r.w.Write(raw); return err }); err != nil {
		return err
	}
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
		return &protocol.Error{Status: http.StatusRequestTimeout, Code: protocol.CodeClientTimeout, Message: "client stopped reading"}
	}
	return nil
}
