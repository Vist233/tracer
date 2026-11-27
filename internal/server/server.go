// Package server is the front door (hop 1): it accepts HTTP safely and hands each request, as a
// fresh RequestContext with the body already read, to the pipeline.
//
// Hides: listener setup, per-phase client timeouts, size limits, the open-request and body-memory
// caps, request ids, Cloudflare trust, panic recovery and the shutdown order.
//
// Concurrency: net/http runs each request in its own goroutine, which owns its RequestContext;
// the only shared state is atomics (open requests, body budget, draining). No locks.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sync/atomic"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/config"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// Handler serves one request whose context and body are ready. *pipeline.Pipeline satisfies it.
type Handler interface {
	Serve(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext)
}

// Options are the server's collaborators, built by cmd/tracer.
type Options struct {
	Config config.Config
	Clock  clock.Clock
	Chat   Handler // POST /v1/chat/completions
	// Auth, when set, decides whose request it is from the headers alone, before a byte of the body is read
	// (P4-3): a stranger without a key costs no body memory. nil: no keys, every request is served.
	Auth    func(h http.Header, now time.Time) (*reqctx.Principal, *protocol.Error)
	Models  http.Handler // GET /v1/models (nil: 404 until step 1.6)
	Admin   http.Handler // admin listener (nil: 404 until phase 6)
	Metrics http.Handler // ops /metrics (nil: 404 until step 1.4)
	OnDone  func(*reqctx.RequestContext)
	OnStart func(*reqctx.RequestContext) // optional: called when a request's record is made (the journal's hooks)
	Logger  *slog.Logger
}

// Server owns the three listeners.
type Server struct {
	opt     Options
	cfg     config.Config
	trusted []netip.Prefix
	budget  budget

	open     atomic.Int64
	draining atomic.Bool
	guard    *guard // nil: off
	stop     chan struct{}

	baseCtx    context.Context
	cancelBase context.CancelFunc

	public, admin, ops *http.Server
	lnPublic           net.Listener
	lnAdmin            net.Listener
	lnOps              net.Listener
	serveErr           chan error
}

// New builds the server; it does not listen yet.
func New(opt Options) (*Server, error) {
	if opt.Chat == nil {
		return nil, errors.New("server: Chat handler is required")
	}
	if opt.Clock == nil {
		opt.Clock = clock.Real{}
	}
	if opt.Logger == nil {
		opt.Logger = slog.New(slog.DiscardHandler)
	}
	if opt.OnDone == nil {
		opt.OnDone = func(*reqctx.RequestContext) {}
	}
	cfg := opt.Config
	s := &Server{opt: opt, cfg: cfg, serveErr: make(chan error, 3), stop: make(chan struct{})}
	if d := cfg.Limits.MaxSchedDelay.Std(); d > 0 {
		s.guard = &guard{limit: d}
	}
	s.budget.limit = cfg.Limits.BodyBudgetBytes
	for _, c := range cfg.TrustedProxies {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, fmt.Errorf("server: trusted proxy %q: %w", c, err)
		}
		s.trusted = append(s.trusted, p)
	}
	s.baseCtx, s.cancelBase = context.WithCancel(context.Background())

	errLog := slog.NewLogLogger(opt.Logger.Handler(), slog.LevelWarn)
	http1 := new(http.Protocols)
	http1.SetHTTP1(true) // HTTP/1.1 only (hop 1 D4): what Cloudflare uses to reach the origin
	mk := func(h http.Handler) *http.Server {
		return &http.Server{
			Handler:           h,
			ReadHeaderTimeout: cfg.Timeouts.ClientHeader.Std(),
			IdleTimeout:       cfg.Timeouts.ClientIdle.Std(),
			MaxHeaderBytes:    cfg.Limits.MaxHeaderBytes,
			Protocols:         http1,
			ErrorLog:          errLog,
			BaseContext:       func(net.Listener) context.Context { return s.baseCtx },
			// No ReadTimeout or WriteTimeout: the body deadline is set per request after the
			// headers, and the proxy sets a deadline per write, because a stream may last 30 min.
		}
	}
	s.public = mk(http.HandlerFunc(s.servePublic))
	s.admin = mk(orNotFound(opt.Admin))
	s.ops = mk(s.opsMux())
	return s, nil
}

// Start binds the three listeners and serves in the background.
func (s *Server) Start() error {
	var err error
	if s.lnPublic, err = net.Listen("tcp", s.cfg.Listen.Public); err != nil {
		return fmt.Errorf("server: public listener: %w", err)
	}
	if s.lnAdmin, err = net.Listen("tcp", s.cfg.Listen.Admin); err != nil {
		s.lnPublic.Close()
		return fmt.Errorf("server: admin listener: %w", err)
	}
	if s.lnOps, err = net.Listen("tcp", s.cfg.Listen.Ops); err != nil {
		s.lnPublic.Close()
		s.lnAdmin.Close()
		return fmt.Errorf("server: ops listener: %w", err)
	}
	for _, p := range []struct {
		srv *http.Server
		ln  net.Listener
	}{{s.public, s.lnPublic}, {s.admin, s.lnAdmin}, {s.ops, s.lnOps}} {
		go func() {
			if err := p.srv.Serve(p.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.serveErr <- err
			}
		}()
	}
	if s.guard != nil {
		go func() { // the overload guard (BUG-87), stopped by Shutdown
			t := time.NewTicker(guardPeriod)
			defer t.Stop()
			s.guard.sample() // the baseline
			for {
				select {
				case <-t.C:
					s.guard.sample()
				case <-s.stop:
					return
				}
			}
		}()
	}
	s.opt.Logger.Info("listening", "public", s.lnPublic.Addr().String(),
		"admin", s.lnAdmin.Addr().String(), "ops", s.lnOps.Addr().String())
	return nil
}

// Addrs returns the bound addresses (useful when the config asked for port 0).
func (s *Server) Addrs() (public, admin, ops string) {
	return s.lnPublic.Addr().String(), s.lnAdmin.Addr().String(), s.lnOps.Addr().String()
}

// Err reports a listener that stopped serving on its own (not by Shutdown). The composition root
// watches it, so a dead listener stops the process instead of leaving it up and deaf.
func (s *Server) Err() <-chan error { return s.serveErr }

// cancelGrace is how long cancelled handlers get to return after the drain deadline.
const cancelGrace = 2 * time.Second

// Shutdown drains in order: report not-ready, stop accepting and close idle connections, let open
// streams finish until the drain deadline, then cancel the rest (which cancels their upstream
// requests, so GPUs stop working for them), then close the private listeners.
func (s *Server) Shutdown() error {
	if s.draining.Swap(true) == false {
		close(s.stop)
	}
	drain := s.cfg.Timeouts.Drain.Std()
	s.opt.Logger.Info("draining", "open_requests", s.open.Load(), "deadline", drain)

	ctx, cancel := context.WithTimeout(context.Background(), drain)
	err := s.public.Shutdown(ctx)
	cancel()
	if errors.Is(err, context.DeadlineExceeded) {
		s.opt.Logger.Warn("drain deadline reached, cancelling open requests", "open_requests", s.open.Load())
		s.cancelBase()
		ctx, cancel := context.WithTimeout(context.Background(), cancelGrace)
		err = s.public.Shutdown(ctx)
		cancel()
		if err != nil {
			err = s.public.Close()
		}
	}
	s.cancelBase()
	ctx, cancel = context.WithTimeout(context.Background(), cancelGrace)
	defer cancel()
	return errors.Join(err, s.admin.Shutdown(ctx), s.ops.Shutdown(ctx))
}

// OpenRequests returns the number of requests in progress.
func (s *Server) OpenRequests() int64 { return s.open.Load() }

// Overload reports the overload guard's state: refusing now, the last sampled 99th-percentile CPU wait, and the
// requests it refused (all zero when the guard is off).
func (s *Server) Overload() (shedding bool, schedP99 time.Duration, shed int64) {
	if s.guard == nil {
		return false, 0, 0
	}
	return s.guard.shedding.Load(), time.Duration(s.guard.p99.Load()), s.guard.shed.Load()
}

// BodyBytes returns the request-body bytes currently held in memory.
func (s *Server) BodyBytes() int64 { return s.budget.used.Load() }

func orNotFound(h http.Handler) http.Handler {
	if h != nil {
		return h
	}
	return http.NotFoundHandler()
}
