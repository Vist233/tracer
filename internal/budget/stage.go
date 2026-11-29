package budget

import (
	"context"
	"net/http"

	"github.com/Vist233/tracer/internal/reqctx"
)

// Stage is the admit stage: it estimates the input from the body, takes every budget once and registers the
// settle at once, so it runs however the request ends (reqctx.OnFinish: exactly once). A request without a
// principal (a gateway without keys) passes.
type Stage struct {
	B *Budget
	// ReserveBytesPerToken divides the body size into an input estimate that is high on purpose (D-42).
	ReserveBytesPerToken float64
}

// Name is the stage's name in metrics and logs.
func (*Stage) Name() string { return "budget" }

// Run implements the pipeline stage.
func (s *Stage) Run(ctx context.Context, _ http.ResponseWriter, rc *reqctx.RequestContext) error {
	if rc.Who == nil || rc.Req == nil {
		return nil
	}
	per := s.ReserveBytesPerToken
	if per <= 0 {
		per = 3.8
	}
	t, perr := s.B.Take(ctx, Request{
		ID: rc.ID, Who: rc.Who, Model: rc.Req.Model, Stream: rc.Req.Stream,
		InTokens: int64(float64(len(rc.Body))/per) + 1, MaxTokens: rc.Req.MaxTokens,
	})
	if perr != nil {
		return perr
	}
	rc.Req.CapTokens = t.Cap
	rc.OnFinish(func(rc *reqctx.RequestContext) {
		t.Settle(rc.Outcome.Usage, rc.Outcome.UsageSource, rc.Decision.Attempts, rc.Outcome.CacheCredit)
	})
	return nil
}
