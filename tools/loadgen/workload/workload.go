// Package workload names the standard workloads (D-45) and builds their traces from the datasets
// kept outside the repository.
package workload

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"loadgen/trace"
)

// Spec is a workload at one rate.
type Spec struct {
	Workload  string  `json:"workload"`
	Data      string  `json:"data,omitempty"`
	Arrivals  string  `json:"arrivals"`
	Rate      float64 `json:"rate"`
	DurationS float64 `json:"duration_s"`
	Seed      uint64  `json:"seed"`
	MaxTokens int     `json:"max_tokens"`
	Keys      int     `json:"keys"`
	IPs       int     `json:"ips"`
	FixedIn   int     `json:"fixed_in,omitempty"`
	FixedOut  int     `json:"fixed_out,omitempty"`
}

// Trace builds the trace.
func (s Spec) Trace() (*trace.Trace, error) {
	src, from, err := s.source()
	if err != nil {
		return nil, err
	}
	return trace.Generate(trace.Spec{Name: s.Workload, Source: from, Arrivals: s.Arrivals, Rate: s.Rate, DurationS: s.DurationS,
		Seed: s.Seed, MaxTokens: s.MaxTokens, Keys: s.Keys, IPs: s.IPs}, src)
}

func (s Spec) source() (trace.Source, string, error) {
	switch s.Workload {
	case "fixed":
		return trace.Fixed{In: s.FixedIn, Out: s.FixedOut}, fmt.Sprintf("fixed %d/%d", s.FixedIn, s.FixedOut), nil
	case "short":
		p, err := s.pairs()
		return p, "ShareGPT lengths, whole history", err
	case "mixed":
		p, err := s.pairs()
		return trace.Mix{A: p, B: trace.Fixed{In: 8192, Out: 256}, ShareB: 0.15}, "85% ShareGPT lengths, 15% 8192/256", err
	case "long":
		r, err := s.mooncake("conversation_trace.jsonl")
		return r, "Mooncake conversation", err
	case "agent":
		r, err := s.mooncake("toolagent_trace.jsonl")
		return r, "Mooncake tool & agent", err
	}
	return nil, "", fmt.Errorf("unknown workload %q", s.Workload)
}

func (s Spec) pairs() (trace.Pairs, error) {
	b, err := os.ReadFile(filepath.Join(s.Data, "sharegpt", "pairs.json"))
	if err != nil {
		return nil, fmt.Errorf("%w (make it with: loadgen pairs)", err)
	}
	var p trace.Pairs
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	if len(p) == 0 {
		return nil, fmt.Errorf("no pairs")
	}
	return p, nil
}

func (s Spec) mooncake(name string) (*trace.Recorded, error) {
	f, err := os.Open(filepath.Join(s.Data, "mooncake", name))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return trace.ReadMooncake(f)
}
