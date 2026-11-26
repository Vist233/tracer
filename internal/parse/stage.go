// Package parse is the first pipeline stage (hop 2): it turns the body into facts with one scan
// (protocol.ParseChat, D-42) and applies the request rules that do not depend on any other stage.
package parse

import (
	"context"
	"net/http"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// Stage parses rc.Body into rc.Req.
type Stage struct{ Clock clock.Clock }

func (Stage) Name() string { return "parse" }

func (s Stage) Run(_ context.Context, _ http.ResponseWriter, rc *reqctx.RequestContext) error {
	c, perr := protocol.ParseChat(rc.Body)
	if perr != nil {
		return perr
	}
	if c.Logprobs && !c.Stream {
		// A non-stream answer with logprobs can be many times the response limit (D-44).
		return protocol.InvalidRequest("logprobs is supported with stream: true only", "logprobs")
	}
	rc.Req = c
	rc.Marks.Set(reqctx.Parsed, s.Clock.Now())
	return nil
}
