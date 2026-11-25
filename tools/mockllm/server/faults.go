package server

import (
	"math/rand/v2"
	"time"
)

// Faults are injected per backend (admin API) or per request (the "mock.fault" field).
// Rates are probabilities in [0, 1].
type Faults struct {
	ErrorRate     float64 `json:"error_rate,omitempty"`      // answer with ErrorStatus instead of running
	ErrorStatus   int     `json:"error_status,omitempty"`    // default 503; 429 and 500 are useful too
	HeaderDelayMS int     `json:"header_delay_ms,omitempty"` // wait before sending response headers

	CutRate        float64 `json:"cut_rate,omitempty"`         // drop the connection mid-stream
	CutAfterTokens int     `json:"cut_after_tokens,omitempty"` // ... after this many tokens (default 1)

	StallRate        float64 `json:"stall_rate,omitempty"`         // pause the stream once
	StallAfterTokens int     `json:"stall_after_tokens,omitempty"` // ... after this many tokens (default 1)
	StallMS          int     `json:"stall_ms,omitempty"`

	Habits
}

// Habits are ways real providers differ from vLLM, recorded on 2026-11-25 (gateway docs, step 3.1 brief).
type Habits struct {
	EarlyMS         int    `json:"early_ms,omitempty"`          // send the headers at once, then filler for this long, then the answer
	RoleEarly       bool   `json:"role_early,omitempty"`        // with EarlyMS: the role event comes with the headers
	UsageEveryEvent bool   `json:"usage_every_event,omitempty"` // a running usage on every content event
	TokensPerEvent  int    `json:"tokens_per_event,omitempty"`  // several tokens in one event
	UsageOnFinish   bool   `json:"usage_on_finish,omitempty"`   // usage on the finish event, not in an event of its own
	NoFinish        bool   `json:"no_finish,omitempty"`         // the stream ends with neither a finish reason nor [DONE]
	ErrorBody       string `json:"error_body,omitempty"`        // body of injected errors instead of the default
	RetryAfter      string `json:"retry_after,omitempty"`       // Retry-After header of injected errors
	LimitUntilMS    int64  `json:"limit_until_ms,omitempty"`    // until this Unix time in ms every request is refused with 429
}

const (
	faultError = iota
	faultCut
	faultStall
	faultKinds
)

var faultNames = [faultKinds]string{"error", "cut", "stall"}

// plan decides once per request which faults happen.
type faultPlan struct {
	errorStatus   int // 0 = none
	headerDelayMS int
	cutAfter      int // 0 = none
	stallAfter    int // 0 = none
	stallMS       int
	Habits
}

func (f Faults) plan(r *rand.Rand) faultPlan {
	var p faultPlan
	p.headerDelayMS = f.HeaderDelayMS
	p.Habits = f.Habits
	if f.LimitUntilMS > 0 && time.Now().UnixMilli() < f.LimitUntilMS {
		p.errorStatus = 429
		return p
	}
	if f.ErrorRate > 0 && r.Float64() < f.ErrorRate {
		p.errorStatus = f.ErrorStatus
		if p.errorStatus == 0 {
			p.errorStatus = 503
		}
	}
	if f.CutRate > 0 && r.Float64() < f.CutRate {
		p.cutAfter = max(1, f.CutAfterTokens)
	}
	if f.StallRate > 0 && f.StallMS > 0 && r.Float64() < f.StallRate {
		p.stallAfter = max(1, f.StallAfterTokens)
		p.stallMS = f.StallMS
	}
	return p
}
