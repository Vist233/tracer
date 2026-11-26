package proxy

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// nonStream handles a request without stream: wait for the whole answer (bounded), read its usage,
// write it once. If the answer takes longer than KeepAliveAfter, spaces keep the connection alive
// (D-44).
func (s *call) nonStream(ctx, upCtx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext,
	req *http.Request, bodyLen int, total time.Duration) error {

	ka := startKeepAlive(w, s.T, false, false)
	started, stopped := false, false
	// stop ends keep-alive; after it, only this goroutine writes. Some upstreams send headers at once
	// and the answer minutes later, so it runs until the body is complete (BUG-18).
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		var spaces int
		started, spaces = ka.stop()
		if started {
			rc.Outcome.KeepAlive = true
			s.M.KeepAlive.Inc()
			s.M.KeepAliveSpaces.Add(uint64(spaces))
		}
	}
	defer stop()
	resp, err := s.up.client.Do(req)

	fail := func(pe *protocol.Error) error {
		stop()
		s.fail.Started = started
		if started { // status 200 is already out: report inside the body
			s.M.LateErrors.Inc()
			_, _ = w.Write(pe.JSON())
		}
		return pe
	}

	if err != nil {
		pe, ok := connectError(ctx, upCtx, err, s.T.UpstreamHeader, total)
		if !ok {
			return ctx.Err()
		}
		return fail(pe)
	}
	defer resp.Body.Close()
	rc.Marks.Set(reqctx.UpFirst, s.Clock.Now())
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxFailureBody))
		s.fail = Failure{Status: resp.StatusCode, Header: resp.Header, Body: b}
		return fail(statusError(resp.StatusCode, b, s.up))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, s.MaxResponseBytes+1))
	stop()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fail(streamError(upCtx, s.T.IdleGap, s.T.FirstContent, total))
	}
	if int64(len(data)) > s.MaxResponseBytes {
		return fail(&protocol.Error{Status: http.StatusBadGateway, Code: protocol.CodeUpstream,
			Message: "upstream response exceeds " + strconv.FormatInt(s.MaxResponseBytes, 10) + " bytes"})
	}
	now := s.Clock.Now()
	rc.Marks.Set(reqctx.UpLast, now)
	rc.Marks.Set(reqctx.UpEvent, now)

	chunk, cerr := protocol.ClassifyChunk(data)
	if cerr == nil && chunk.Err != nil {
		// A 200 reply that is an error object: report it in our format, sanitized (BUG-14), instead
		// of forwarding the upstream's text byte for byte.
		s.fail = Failure{Status: http.StatusOK, Header: resp.Header, Body: data[:min(len(data), maxFailureBody)]}
		chunk.Err.Message = sanitize(chunk.Err.Message, s.up)
		return fail(chunk.Err)
	}
	if cerr == nil {
		rc.Outcome.FinishReason = chunk.FinishReason
		if chunk.HasUsage {
			recordUsage(rc, chunk.Usage)
		}
		if chunk.HasContent {
			rc.Marks.Set(reqctx.UpContent, now)
			rc.Content()
		}
	}
	estimateUsage(rc, bodyLen, 0, s.SettleBytesPerToken)

	if !started {
		h := w.Header()
		h.Set("Content-Type", "application/json")
		h.Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
	}
	rcw := http.NewResponseController(w)
	_ = rcw.SetWriteDeadline(time.Now().Add(s.T.ClientWrite))
	if _, err := w.Write(data); err != nil {
		s.fail.Started = true
		return clientWriteError(err)
	}
	rc.Keep(data)
	now = s.Clock.Now()
	rc.Marks.Set(reqctx.ClFirst, now)
	rc.Marks.Set(reqctx.ClContent, now)
	rc.Marks.Set(reqctx.ClLast, now)
	rc.ReleaseBody()
	return nil
}

// keepAlive sends status 200 and then a filler every interval while an answer is pending: one
// space for a non-stream JSON answer (JSON allows leading whitespace, D-44), an SSE comment line for
// a stream (clients ignore comments, BUG-11). It runs on the runtime timer (no goroutine of its own);
// a mutex makes stop() a barrier after which the handler goroutine is the only writer.
type keepAlive struct {
	mu      sync.Mutex
	timer   *time.Timer
	w       http.ResponseWriter
	rcw     *http.ResponseController
	stream  bool
	every   time.Duration
	write   time.Duration
	headers bool // response headers were already sent by the relay
	stopped bool
	started bool
	spaces  int
}

var (
	fillerJSON = []byte(" ")
	fillerSSE  = []byte(": keep-alive\n\n")
)

func startKeepAlive(w http.ResponseWriter, t Timeouts, stream, headers bool) *keepAlive {
	k := &keepAlive{headers: headers, w: w, rcw: http.NewResponseController(w), stream: stream, every: t.KeepAliveEvery, write: t.ClientWrite}
	k.mu.Lock() // fire() takes the lock, so it cannot run before timer is assigned (BUG-1)
	k.timer = time.AfterFunc(t.KeepAliveAfter, k.fire)
	k.mu.Unlock()
	return k
}

func (k *keepAlive) fire() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.stopped {
		return
	}
	filler := fillerJSON
	if k.stream {
		filler = fillerSSE
	}
	if !k.started {
		if !k.headers {
			if k.stream {
				setStreamHeaders(k.w.Header())
			} else {
				k.w.Header().Set("Content-Type", "application/json")
			}
			k.w.WriteHeader(http.StatusOK)
		}
		k.started = true
	}
	_ = k.rcw.SetWriteDeadline(time.Now().Add(k.write))
	if _, err := k.w.Write(filler); err == nil && k.rcw.Flush() == nil {
		k.spaces++
	}
	k.timer.Reset(k.every)
}

func (k *keepAlive) stop() (started bool, spaces int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.stopped = true
	k.timer.Stop()
	return k.started, k.spaces
}
