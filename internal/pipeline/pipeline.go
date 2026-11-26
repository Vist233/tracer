// Package pipeline runs the request-path stages in order over one RequestContext.
//
// Hides: ordering mechanics, per-stage timing, error-to-response mapping, finalizer execution.
// Invariants: stages run in the order fixed by cmd/tracer; the first error ends the request;
// finalizers run in reverse even when a stage panics (the panic then continues to the server's
// recovery); the stage timings sum to the pipeline's time.
package pipeline

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// Stage is one step of the request path. Returning *protocol.Error ends the request with that
// error; any other error ends it with 500. The last stage (proxy) writes the response itself.
type Stage interface {
	Name() string
	Run(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) error
}

// Pipeline is an ordered, immutable list of stages.
type Pipeline struct {
	stages []Stage
	clock  clock.Clock
}

// New builds a pipeline. It fails on too many stages or duplicate names, which would make the
// timings ambiguous.
func New(c clock.Clock, stages ...Stage) (*Pipeline, error) {
	if len(stages) > reqctx.MaxStages {
		return nil, fmt.Errorf("pipeline: %d stages, max %d", len(stages), reqctx.MaxStages)
	}
	seen := map[string]bool{}
	for _, s := range stages {
		if seen[s.Name()] {
			return nil, fmt.Errorf("pipeline: duplicate stage %q", s.Name())
		}
		seen[s.Name()] = true
	}
	return &Pipeline{stages: stages, clock: c}, nil
}

// Names returns the stage names in order (index i matches rc.StageTime[i]).
func (p *Pipeline) Names() []string {
	out := make([]string, len(p.stages))
	for i, s := range p.stages {
		out[i] = s.Name()
	}
	return out
}

// Serve runs the stages, writes an error response if one ends the request and nothing was sent
// yet, and runs the finalizers.
func (p *Pipeline) Serve(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) {
	defer rc.Finish()
	for i, s := range p.stages {
		t0 := p.clock.Now()
		err := s.Run(ctx, w, rc)
		rc.StageTime[i] = p.clock.Since(t0)
		if err != nil {
			rc.Outcome.Stage = s.Name()
			fail(ctx, w, rc, err)
			return
		}
	}
	rc.Outcome.Status = rc.Response.Status
}

func fail(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext, err error) {
	var pe *protocol.Error
	switch {
	case errors.As(err, &pe):
		rc.Outcome.ErrorClass = "rejected"
		if pe.Status >= 500 {
			rc.Outcome.ErrorClass = "upstream"
			if pe.Code == protocol.CodeInternal {
				rc.Outcome.ErrorClass = "internal"
			}
		}
	case ctx.Err() != nil || errors.Is(err, protocol.ErrClientGone):
		// The client left: nobody to answer.
		rc.Outcome.ErrorClass = "client_gone"
		rc.Outcome.ErrorCode = "client_gone"
		rc.Outcome.Status = rc.Response.Status
		return
	default:
		pe = protocol.Internal()
		rc.Outcome.ErrorClass = "internal"
	}
	rc.Outcome.ErrorCode = pe.Code
	if rc.Response.Started() {
		// Status already sent; the stage that started the response reports mid-stream errors.
		rc.Outcome.Status = rc.Response.Status
		return
	}
	protocol.WriteError(w, pe)
	rc.Outcome.Status = pe.Status
}
