package engine

import (
	"fmt"
	"sort"
	"time"
)

// Profile holds the cost model and the server limits (same meaning as the vLLM flags).
type Profile struct {
	Name string

	StepBase        time.Duration // fixed cost of one forward pass (reading the weights)
	PerDecodeSeq    time.Duration // extra cost per decoding sequence in a step
	PerContextToken time.Duration // extra decode cost per token of context held by decoding sequences
	PerPrefillToken time.Duration // cost per prompt token processed in a step
	RequestOverhead time.Duration // per request, before it can be scheduled (HTTP, queue)

	PerInputTokenOverhead time.Duration // per prompt token, outside the GPU (tokenizer), in parallel

	MaxNumSeqs       int // --max-num-seqs
	MaxBatchedTokens int // --max-num-batched-tokens
	KVTokens         int // KV cache capacity in tokens
	MaxModelLen      int // --max-model-len (0 = no limit beyond KV)
	PrefixCaching    bool
	BlockSize        int // prefix-cache block size in tokens
}

// Validate reports a profile that cannot run.
func (p Profile) Validate() error {
	switch {
	case p.MaxNumSeqs < 1:
		return fmt.Errorf("profile %q: MaxNumSeqs must be >= 1", p.Name)
	case p.MaxBatchedTokens < p.MaxNumSeqs:
		return fmt.Errorf("profile %q: MaxBatchedTokens must be >= MaxNumSeqs", p.Name)
	case p.KVTokens < 2:
		return fmt.Errorf("profile %q: KVTokens too small", p.Name)
	case p.PrefixCaching && p.BlockSize < 1:
		return fmt.Errorf("profile %q: BlockSize must be >= 1 with prefix caching", p.Name)
	}
	return nil
}

// A100_35B is fitted to the Colab A100 40 GB measurements of Qwen3.6-35B-A3B AWQ 4-bit, FP8 KV,
// vLLM 0.33.0, 32K context, no prefix caching (inference-serving/docs/results.md, 2026-11-22).
// Parameters come from cmd/calibrate -fit; see tools/mockllm/README.md for the fit table.
var A100_35B = Profile{
	Name:                  "a100-35b",
	StepBase:              7200 * time.Microsecond,
	PerDecodeSeq:          267 * time.Microsecond,
	PerContextToken:       15 * time.Nanosecond,
	PerPrefillToken:       39 * time.Microsecond,
	RequestOverhead:       100 * time.Millisecond,
	PerInputTokenOverhead: 15 * time.Microsecond,
	MaxNumSeqs:            128,
	MaxBatchedTokens:      8192,
	KVTokens:              743_237,
	MaxModelLen:           32_768,
	BlockSize:             2096,
}

// RTX4090_35B is an estimate until measured: decode ×1.5 slower (memory bandwidth ~1.0 vs
// 1.56 TB/s), prefill ×1.6 slower (compute), KV from 48 GB with 200K context and prefix caching.
var RTX4090_35B = func() Profile {
	p := A100_35B
	p.Name = "4090-35b"
	p.StepBase = p.StepBase * 3 / 2
	p.PerDecodeSeq = p.PerDecodeSeq * 3 / 2
	p.PerPrefillToken = p.PerPrefillToken * 8 / 5
	p.KVTokens = 1_200_000
	p.MaxModelLen = 200_000
	p.PrefixCaching = true
	return p
}()

// Instant has no model cost: for measuring the gateway's own overhead.
var Instant = Profile{
	Name:             "instant",
	MaxNumSeqs:       1 << 20,
	MaxBatchedTokens: 1 << 30,
	KVTokens:         1 << 40,
	BlockSize:        16,
}

// Paced gives every stream about 30 tokens/s however many are open: for holding thousands of
// streams so that the gateway, not the model, is the limit. All streams tick together, which is
// burstier than real backends (a worst case for the relay).
var Paced = Profile{
	Name:             "paced",
	StepBase:         33 * time.Millisecond,
	MaxNumSeqs:       1 << 20,
	MaxBatchedTokens: 1 << 30,
	KVTokens:         1 << 40,
	BlockSize:        16,
}

// Delay60 is Instant with 60 ms before every answer: a fixed upstream delay, as other gateways' benchmarks use
// (a mock that answers at once measures only the HTTP stacks; real providers take at least tens of ms).
var Delay60 = func() Profile {
	p := Instant
	p.Name = "delay60"
	p.RequestOverhead = 60 * time.Millisecond
	return p
}()

var profiles = map[string]Profile{
	Delay60.Name:     Delay60,
	A100_35B.Name:    A100_35B,
	RTX4090_35B.Name: RTX4090_35B,
	Instant.Name:     Instant,
	Paced.Name:       Paced,
}

// Lookup returns a built-in profile by name.
func Lookup(name string) (Profile, error) {
	p, ok := profiles[name]
	if !ok {
		return Profile{}, fmt.Errorf("unknown profile %q (have %v)", name, ProfileNames())
	}
	return p, nil
}

// ProfileNames lists the built-in profiles.
func ProfileNames() []string {
	names := make([]string, 0, len(profiles))
	for n := range profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
