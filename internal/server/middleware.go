package server

import (
	"errors"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

const (
	pathChat   = "/v1/chat/completions"
	pathModels = "/v1/models"
)

// servePublic is hop 1 for every public request, in this order:
//
//	route → open-request cap → id, client IP → key (headers only) → body (size, deadline, budget) → handler → done
//
// Cheap refusals come first so overload costs as little as possible.
func (s *Server) servePublic(w http.ResponseWriter, r *http.Request) {
	now := s.opt.Clock.Now()

	switch r.URL.Path {
	case pathChat:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			protocol.WriteError(w, protocol.MethodNotAllowed(r.Method))
			return
		}
	case pathModels:
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			protocol.WriteError(w, protocol.MethodNotAllowed(r.Method))
			return
		}
		if s.opt.Auth != nil { // the list is per key, and nobody without one may read it (BUG-40)
			who, pe := s.opt.Auth(r.Header, now)
			if pe != nil {
				protocol.WriteError(w, pe)
				return
			}
			r = r.WithContext(reqctx.WithWho(r.Context(), who))
		}
		orNotFound(s.opt.Models).ServeHTTP(w, r)
		return
	default:
		protocol.WriteError(w, protocol.NotFound(r.URL.Path))
		return
	}

	if s.draining.Load() {
		w.Header().Set("Connection", "close")
		protocol.WriteError(w, protocol.Overloaded("server is shutting down", 1))
		return
	}
	if s.guard != nil && s.guard.shedding.Load() { // out of CPU: refuse before any work (BUG-87)
		s.guard.shed.Add(1)
		protocol.WriteError(w, protocol.Overloaded("server is out of CPU", 1))
		return
	}
	if !casAdd(&s.open, 1, s.cfg.Limits.MaxOpenRequests) { // CAS: no false refusals at the cap (BUG-10)
		protocol.WriteError(w, protocol.Overloaded("too many open requests", 1))
		return
	}
	defer s.open.Add(-1)

	rc := reqctx.New(newID(now), now)
	rc.Marks.Set(reqctx.Recv, now)
	rc.ClientIP = clientIP(r, s.trusted)
	rc.UserAgent = r.UserAgent()
	rc.Header = r.Header
	if s.opt.OnStart != nil {
		s.opt.OnStart(rc)
	}
	h := w.Header()
	h.Set("x-request-id", rc.ID)
	if id := sanitizeClientID(r.Header.Get("x-request-id")); id != "" {
		rc.ClientID = id
		h.Set("x-client-request-id", id)
	}
	tw := &trackingWriter{ResponseWriter: w, rc: rc}

	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			s.opt.Logger.Error("panic serving request", "request_id", rc.ID, "panic", p, "stack", string(debug.Stack()))
			rc.Finish() // no-op if the pipeline already ran them
			rc.Outcome.ErrorClass = "internal"
			rc.Outcome.ErrorCode = protocol.CodeInternal
			if !rc.Response.Started() {
				protocol.WriteError(tw, protocol.Internal())
			}
			rc.Outcome.Status = rc.Response.Status
		}
		s.opt.OnDone(rc)
	}()

	if s.opt.Auth != nil {
		who, pe := s.opt.Auth(r.Header, now)
		if pe != nil {
			w.Header().Set("Connection", "close") // the body is not read, so the connection cannot be reused
			s.reject(tw, rc, pe)
			return
		}
		rc.Who = who
		rc.Marks.Set(reqctx.Authed, s.opt.Clock.Now())
	}

	// Deadlines are wall-clock instants for the socket, so they come from real time, not the
	// injectable clock (which only stamps marks).
	deadline := time.Now().Add(s.cfg.Timeouts.ClientBody.Std())
	body, taken, err := readBody(w, r, s.cfg.Limits.MaxBodyBytes, deadline, &s.budget)
	if err != nil {
		s.reject(tw, rc, err)
		return
	}
	rc.SetBody(body, func() { s.budget.give(taken) })
	rc.Marks.Set(reqctx.BodyRead, s.opt.Clock.Now())

	s.opt.Chat.Serve(r.Context(), tw, rc)
}

func (s *Server) reject(w http.ResponseWriter, rc *reqctx.RequestContext, err error) {
	var pe *protocol.Error
	switch {
	case errors.Is(err, errBudget):
		pe = protocol.Overloaded("too much request data in flight", 1)
	case errors.As(err, &pe):
	default: // client gone
		rc.Outcome.ErrorClass = "client_gone"
		rc.Outcome.ErrorCode = "client_gone"
		return
	}
	if pe.Status == http.StatusRequestEntityTooLarge || pe.Status == http.StatusRequestTimeout {
		w.Header().Set("Connection", "close") // the rest of the body is not worth reading
	}
	rc.Outcome.Stage = "server"
	rc.Outcome.ErrorClass = "rejected"
	rc.Outcome.ErrorCode = pe.Code
	protocol.WriteError(w, pe)
	rc.Outcome.Status = pe.Status
}

// trackingWriter records what has been sent, so later errors know whether the status line is
// already out. It forwards Flush and exposes the original writer to http.ResponseController.
type trackingWriter struct {
	http.ResponseWriter
	rc *reqctx.RequestContext
}

func (t *trackingWriter) WriteHeader(code int) {
	if t.rc.Response.Status == 0 && code >= 200 {
		t.rc.Response.Status = code
	}
	t.ResponseWriter.WriteHeader(code)
}

func (t *trackingWriter) Write(b []byte) (int, error) {
	if t.rc.Response.Status == 0 {
		t.rc.Response.Status = http.StatusOK
	}
	n, err := t.ResponseWriter.Write(b)
	t.rc.Response.Bytes += int64(n)
	return n, err
}

func (t *trackingWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (t *trackingWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }
