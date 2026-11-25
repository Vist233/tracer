package trace

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"slices"
)

// Arrival processes.
const (
	Poisson = "poisson" // independent arrivals
	Bursty  = "bursty"  // 10% of the time at 4× the mean rate, the rest lower; same mean
	Uniform = "uniform" // evenly spaced
)

// Spec describes a workload to generate.
type Spec struct {
	Name      string
	Source    string
	Arrivals  string
	Rate      float64 // requests per second
	DurationS float64
	Seed      uint64
	MaxTokens int // context limit: longer requests are dropped (0: none)
	Keys, IPs int // number of distinct client keys and IPs (default 1)
}

// Shape is the size of one request.
type Shape struct {
	In, Out int
	Blocks  []int64
}

// Source gives the next request shape.
type Source interface {
	Next(rnd *rand.Rand) Shape
	BlockTokens() int
}

const maxInput = 1 << 24 // guards against nonsense in a source file

// Generate builds a trace. Arrival times, shapes and client identities use separate random streams,
// so changing one (for example the source) does not change the others.
func Generate(s Spec, src Source) (*Trace, error) {
	if !(s.Rate > 0) || !(s.DurationS > 0) || math.IsInf(s.Rate, 0) || math.IsInf(s.DurationS, 0) {
		return nil, fmt.Errorf("rate %v and duration %v must be positive", s.Rate, s.DurationS)
	}
	at, err := arrivals(s, rand.New(rand.NewPCG(s.Seed, 1)))
	if err != nil {
		return nil, err
	}
	t := &Trace{Header: Header{Version: Version, Name: s.Name, Source: s.Source, Seed: s.Seed, Rate: s.Rate,
		DurationS: s.DurationS, BlockTokens: src.BlockTokens()}}
	shapes := rand.New(rand.NewPCG(s.Seed, 2))
	who := rand.New(rand.NewPCG(s.Seed, 3))
	keys, ips := max(s.Keys, 1), max(s.IPs, 1)
	dropped := 0
	for _, sec := range at {
		sh := src.Next(shapes)
		for s.MaxTokens > 0 && sh.In+sh.Out > s.MaxTokens {
			if dropped++; dropped > 100*(len(at)+100) {
				return nil, errors.New("almost no request of the source fits the context limit")
			}
			sh = src.Next(shapes)
		}
		// The first quarter of the keys sends half of the traffic (index = keys × u²).
		u := who.Float64()
		t.Requests = append(t.Requests, Request{AtUS: int64(sec * 1e6), In: max(sh.In, MinInput), Out: max(sh.Out, 1),
			Blocks: sh.Blocks, Key: int(float64(keys) * u * u), IP: who.IntN(ips)})
	}
	t.Header.Requests, t.Header.Dropped = len(t.Requests), dropped
	return t, t.Validate()
}

func arrivals(s Spec, rnd *rand.Rand) ([]float64, error) {
	var out []float64
	switch s.Arrivals {
	case Uniform:
		for i := 0; ; i++ {
			v := float64(i) / s.Rate
			if v >= s.DurationS {
				return out, nil
			}
			out = append(out, v)
		}
	case Poisson, "":
		for v := rnd.ExpFloat64() / s.Rate; v < s.DurationS; v += rnd.ExpFloat64() / s.Rate {
			out = append(out, v)
		}
		return out, nil
	case Bursty:
		// Alternating 2 s bursts and 18 s quiet periods: 0.1×4 + 0.9×(2/3) = 1. Drawing unit-rate
		// exponentials and spending them against the current rate stays exact across the edges.
		const cycle, burst = 20.0, 2.0
		v := 0.0
		for {
			need := rnd.ExpFloat64()
			for need > 0 {
				pos := math.Mod(v, cycle)
				rate, edge := s.Rate*4, burst-pos
				if pos >= burst {
					rate, edge = s.Rate*2/3, cycle-pos
				}
				if edge < 1e-9 {
					v += 1e-9
					continue
				}
				if need < rate*edge {
					v += need / rate
					need = 0
				} else {
					v += edge
					need -= rate * edge
				}
			}
			if v >= s.DurationS {
				return out, nil
			}
			out = append(out, v)
		}
	}
	return nil, fmt.Errorf("unknown arrival process %q", s.Arrivals)
}

// Fixed always gives the same shape.
type Fixed struct{ In, Out int }

func (f Fixed) Next(*rand.Rand) Shape { return Shape{In: f.In, Out: f.Out} }
func (Fixed) BlockTokens() int        { return 0 }

// Pairs draws (input, output) pairs together, so their correlation is kept.
type Pairs [][2]int

func (p Pairs) Next(rnd *rand.Rand) Shape {
	v := p[rnd.IntN(len(p))]
	return Shape{In: v[0], Out: v[1]}
}
func (Pairs) BlockTokens() int { return 0 }

// Mix takes B with probability ShareB, else A. Neither may have prefix blocks.
type Mix struct {
	A, B   Source
	ShareB float64
}

func (m Mix) Next(rnd *rand.Rand) Shape {
	if rnd.Float64() < m.ShareB {
		return m.B.Next(rnd)
	}
	return m.A.Next(rnd)
}
func (Mix) BlockTokens() int { return 0 }

// Recorded replays recorded shapes in order (prefix reuse depends on order), from a random start,
// wrapping around at the end.
type Recorded struct {
	Shapes []Shape
	Block  int
	next   int
	begun  bool
}

func (r *Recorded) Next(rnd *rand.Rand) Shape {
	if !r.begun {
		r.begun = true
		r.next = rnd.IntN(len(r.Shapes))
	}
	s := r.Shapes[r.next]
	r.next = (r.next + 1) % len(r.Shapes)
	return s
}
func (r *Recorded) BlockTokens() int { return r.Block }

// MooncakeBlock is the prefix block size of the Mooncake traces.
const MooncakeBlock = 512

// ReadMooncake reads a Mooncake FAST'25 trace. Its arrival times are rounded to 3 s, so only the
// order is used; arrivals come from the spec's process. The last block of a request covers a
// partial block; its text is the start of the block's text, which is how a prefix continues.
func ReadMooncake(r io.Reader) (*Recorded, error) {
	out := &Recorded{Block: MooncakeBlock}
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 16<<20)
	for line := 1; sc.Scan(); line++ {
		var v struct {
			In     int     `json:"input_length"`
			Out    int     `json:"output_length"`
			Hashes []int64 `json:"hash_ids"`
		}
		if err := json.Unmarshal(sc.Bytes(), &v); err != nil {
			return nil, fmt.Errorf("mooncake line %d: %w", line, err)
		}
		if v.In < 1 || v.Out < 1 || v.In > maxInput || len(v.Hashes) > v.In/MooncakeBlock+1 {
			return nil, fmt.Errorf("mooncake line %d: input %d, output %d, %d blocks", line, v.In, v.Out, len(v.Hashes))
		}
		out.Shapes = append(out.Shapes, Shape{In: v.In, Out: v.Out, Blocks: v.Hashes})
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out.Shapes) == 0 {
		return nil, errors.New("mooncake trace is empty")
	}
	return out, nil
}

// ShareGPTPairs turns ShareGPT conversations into (input, output) token pairs, one per answer, the
// input being the whole history so far. Tokens = bytes ÷ bytesPerToken (D-42).
func ShareGPTPairs(r io.Reader, bytesPerToken float64) (Pairs, error) {
	dec := json.NewDecoder(bufio.NewReaderSize(r, 1<<20))
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	var out Pairs
	for dec.More() {
		var c struct {
			Conversations []struct{ From, Value string }
		}
		if err := dec.Decode(&c); err != nil {
			return nil, err
		}
		history := 0
		for _, m := range c.Conversations {
			if (m.From == "gpt" || m.From == "chatgpt") && history > 0 && len(m.Value) > 0 {
				out = append(out, [2]int{tokens(history, bytesPerToken), tokens(len(m.Value), bytesPerToken)})
			}
			history += len(m.Value)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no answers in the ShareGPT file")
	}
	return out, nil
}

func tokens(bytes int, per float64) int { return max(1, int(math.Round(float64(bytes)/per))) }

// Sample returns at most n pairs chosen by seed, in a stable order (a small derived file instead of
// the whole dataset).
func (p Pairs) Sample(n int, seed uint64) Pairs {
	q := slices.Clone(p)
	rnd := rand.New(rand.NewPCG(seed, 4))
	rnd.Shuffle(len(q), func(i, j int) { q[i], q[j] = q[j], q[i] })
	return q[:min(n, len(q))]
}
