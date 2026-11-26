package proxy

import (
	"math"

	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

const (
	UsageUpstream  = "upstream"         // exact, reported by the upstream
	UsagePartial   = "upstream_partial" // the last running count of a stream that did not finish
	UsageEstimated = "estimated"        // the upstream sent no usage (client left, cut stream)
)

// recordUsage stores the upstream's usage.
func recordUsage(rc *reqctx.RequestContext, u protocol.Usage) {
	rc.Outcome.Usage = u
	rc.Outcome.UsageSource = UsageUpstream
}

// estimateUsage fills usage when the upstream reported none, in the client's favour (D-43):
// prompt = ⌈body bytes ÷ settle divisor (4)⌉, the low end; completion = events that carried
// content (vLLM sends about one token per event).
func estimateUsage(rc *reqctx.RequestContext, bodyLen, contentEvents int, bytesPerToken float64) {
	if rc.Outcome.UsageSource != "" {
		return
	}
	p := int64(math.Ceil(float64(bodyLen) / bytesPerToken))
	c := int64(contentEvents)
	rc.Outcome.Usage = protocol.Usage{PromptTokens: p, CompletionTokens: c, TotalTokens: p + c}
	rc.Outcome.UsageSource = UsageEstimated
}
