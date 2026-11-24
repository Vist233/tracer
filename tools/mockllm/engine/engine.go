// Package engine is a deterministic, single-threaded model of one LLM inference server
// (vLLM-style continuous batching with chunked prefill).
//
// It has no goroutines, clock or I/O. A driver calls Submit and Cancel, then Step repeatedly;
// each Step returns the events produced at the end of that step and the step's duration.
// The HTTP mock drives it in real time; the calibration and the simulator drive it in virtual time.
//
// Model of one step:
//
//	every decoding sequence gets one token; the remaining token budget (MaxBatchedTokens)
//	is filled with prompt chunks, first for sequences already prefilling, then for newly
//	admitted ones (FIFO, if a slot and KV room exist).
//	duration = StepBase + PerDecodeSeq × decoding + PerContextToken × context of decoding sequences
//	         + PerPrefillToken × prefill tokens
//
// Before a request can be scheduled it spends RequestOverhead + PerInputTokenOverhead × input
// outside the GPU (HTTP, tokenizer); requests do this in parallel.
//
// Simplifications (documented, not hidden): KV for prompt + output is reserved at admission
// (no preemption); the frontend overhead runs fully in parallel.
package engine

import (
	"container/list"
	"errors"
	"time"
)

// Request is one generation request as the engine sees it.
type Request struct {
	ID           uint64
	InputTokens  int
	OutputTokens int
	// BlockHashes holds one cumulative hash per full prompt block (Profile.BlockSize tokens),
	// used for prefix caching. May be nil.
	BlockHashes []uint64
}

// EventKind says what happened to a sequence at the end of a step.
type EventKind uint8

const (
	// Token: the sequence produced tokens; Generated is the new total.
	Token EventKind = iota + 1
	// Finished: the sequence produced its last token (Generated == OutputTokens).
	Finished
)

// Event is produced at the end of a step.
type Event struct {
	ID           uint64
	Kind         EventKind
	Generated    int
	CachedTokens int // prompt tokens served from the prefix cache (set on the first token)
}

// Stats is a snapshot of the engine's state and counters.
type Stats struct {
	Running             int     // admitted sequences (prefilling or decoding)
	Waiting             int     // submitted, not yet admitted
	KVUsedTokens        int     // reserved KV tokens
	KVUsage             float64 // KVUsedTokens / KVTokens
	PrefixQueryTokens   uint64  // prompt tokens looked up in the prefix cache
	PrefixHitTokens     uint64  // of which found
	PromptTokens        uint64  // prompt tokens of admitted sequences
	GenerationTokens    uint64  // tokens produced
	Finished            uint64
	Cancelled           uint64
	Steps               uint64
	PrefillTokensInStep int // prefill tokens in the last step
	DecodeSeqsInStep    int // decoding sequences in the last step
}

// ErrTooLarge means the request can never fit (context length or KV capacity).
var ErrTooLarge = errors.New("engine: request exceeds max model length or KV capacity")

// ErrDuplicateID means a sequence with this id is already in the engine.
var ErrDuplicateID = errors.New("engine: duplicate request id")

type seq struct {
	req       Request
	readyAt   time.Duration // when it may be admitted (after per-request overhead)
	prefilled int           // prompt tokens processed (including cached)
	cached    int
	generated int
	chunk     int  // prefill tokens planned for the current step
	decoding  bool // planned to decode in the current step
	admitted  bool
}

// Engine models one inference server. Not safe for concurrent use.
type Engine struct {
	p       Profile
	pending []*seq // submitted, before readyAt (sorted by readyAt; submissions arrive in time order)
	waiting []*seq // ready, not admitted (FIFO)
	running []*seq // admitted, in admission order
	byID    map[uint64]*seq
	kvUsed  int
	cache   *prefixCache
	stats   Stats
	events  []Event
}

// New returns an engine with the given profile.
func New(p Profile) *Engine {
	return &Engine{
		p:     p,
		byID:  make(map[uint64]*seq),
		cache: newPrefixCache(),
	}
}

// Profile returns the engine's profile.
func (e *Engine) Profile() Profile { return e.p }

// Submit adds a request at time now. It becomes eligible at now + RequestOverhead.
func (e *Engine) Submit(r Request, now time.Duration) error {
	if r.InputTokens < 1 {
		r.InputTokens = 1
	}
	if r.OutputTokens < 1 {
		r.OutputTokens = 1
	}
	total := r.InputTokens + r.OutputTokens
	if (e.p.MaxModelLen > 0 && total > e.p.MaxModelLen) || total > e.p.KVTokens {
		return ErrTooLarge
	}
	if _, dup := e.byID[r.ID]; dup {
		return ErrDuplicateID
	}
	s := &seq{req: r, readyAt: now + e.p.RequestOverhead + time.Duration(r.InputTokens)*e.p.PerInputTokenOverhead}
	e.byID[r.ID] = s
	// Keep pending sorted by readyAt; with a constant overhead this is an append.
	i := len(e.pending)
	for i > 0 && e.pending[i-1].readyAt > s.readyAt {
		i--
	}
	e.pending = append(e.pending, nil)
	copy(e.pending[i+1:], e.pending[i:])
	e.pending[i] = s
	return nil
}

// Cancel removes a request wherever it is. It reports whether the request was found.
func (e *Engine) Cancel(id uint64) bool {
	s, ok := e.byID[id]
	if !ok {
		return false
	}
	delete(e.byID, id)
	e.pending = removeSeq(e.pending, s)
	e.waiting = removeSeq(e.waiting, s)
	if s.admitted {
		e.running = removeSeq(e.running, s)
		e.kvUsed -= s.req.InputTokens + s.req.OutputTokens
	}
	e.stats.Cancelled++
	return true
}

// NextWake returns the earliest time a pending request becomes eligible.
func (e *Engine) NextWake() (time.Duration, bool) {
	if len(e.pending) == 0 {
		return 0, false
	}
	return e.pending[0].readyAt, true
}

// Busy reports whether a Step at the current time would do work.
func (e *Engine) Busy() bool { return len(e.running) > 0 || len(e.waiting) > 0 }

// Step runs one engine step starting at now. It returns the events that happen at now+dur.
// ok is false when there is nothing to do at now (the caller should wait for NextWake or a Submit).
// The returned slice is reused by the next call.
func (e *Engine) Step(now time.Duration) (events []Event, dur time.Duration, ok bool) {
	e.promote(now)
	e.events = e.events[:0]

	budget := e.p.MaxBatchedTokens
	decodeN, prefillTok, ctxTok := 0, 0, 0

	// 1. Decoding sequences: one token each.
	for _, s := range e.running {
		if s.prefilled >= s.req.InputTokens && s.generated > 0 {
			s.decoding = true
			decodeN++
			ctxTok += s.req.InputTokens + s.generated
		}
	}
	budget -= decodeN

	// 2. Sequences already prefilling continue.
	for _, s := range e.running {
		if budget <= 0 {
			break
		}
		if !s.decoding && s.prefilled < s.req.InputTokens {
			c := min(s.req.InputTokens-s.prefilled, budget)
			s.chunk = c
			budget -= c
			prefillTok += c
		}
	}

	// 3. Admit new sequences while there is a slot, KV room and budget.
	for len(e.waiting) > 0 && len(e.running) < e.p.MaxNumSeqs && budget > 0 {
		s := e.waiting[0]
		need := s.req.InputTokens + s.req.OutputTokens
		if e.kvUsed+need > e.p.KVTokens {
			break
		}
		e.waiting = e.waiting[1:]
		e.kvUsed += need
		s.admitted = true
		e.admitPrefix(s)
		e.stats.PromptTokens += uint64(s.req.InputTokens)
		e.running = append(e.running, s)
		c := min(s.req.InputTokens-s.prefilled, budget)
		s.chunk = c
		budget -= c
		prefillTok += c
	}

	if decodeN == 0 && prefillTok == 0 {
		return nil, 0, false
	}
	dur = e.p.StepBase +
		time.Duration(decodeN)*e.p.PerDecodeSeq +
		time.Duration(ctxTok)*e.p.PerContextToken +
		time.Duration(prefillTok)*e.p.PerPrefillToken

	// 4. Apply the step.
	kept := e.running[:0]
	for _, s := range e.running {
		produced := false
		switch {
		case s.decoding:
			s.generated++
			produced = true
		case s.chunk > 0:
			s.prefilled += s.chunk
			if s.prefilled >= s.req.InputTokens {
				s.generated = 1 // the step that finishes the prompt yields the first token
				produced = true
				e.cache.insert(s.req.BlockHashes, e.cacheCapacityBlocks())
			}
		}
		s.chunk, s.decoding = 0, false
		if produced {
			e.stats.GenerationTokens++
			ev := Event{ID: s.req.ID, Kind: Token, Generated: s.generated}
			if s.generated == 1 {
				ev.CachedTokens = s.cached
			}
			if s.generated >= s.req.OutputTokens {
				ev.Kind = Finished
				e.kvUsed -= s.req.InputTokens + s.req.OutputTokens
				delete(e.byID, s.req.ID)
				e.stats.Finished++
				e.events = append(e.events, ev)
				continue
			}
			e.events = append(e.events, ev)
		}
		kept = append(kept, s)
	}
	clear(e.running[len(kept):])
	e.running = kept

	e.stats.Steps++
	e.stats.PrefillTokensInStep = prefillTok
	e.stats.DecodeSeqsInStep = decodeN
	return e.events, dur, true
}

// Stats returns a snapshot.
func (e *Engine) Stats() Stats {
	st := e.stats
	st.Running = len(e.running)
	st.Waiting = len(e.waiting) + len(e.pending)
	st.KVUsedTokens = e.kvUsed
	if e.p.KVTokens > 0 {
		st.KVUsage = float64(e.kvUsed) / float64(e.p.KVTokens)
	}
	return st
}

func (e *Engine) promote(now time.Duration) {
	n := 0
	for n < len(e.pending) && e.pending[n].readyAt <= now {
		n++
	}
	if n == 0 {
		return
	}
	e.waiting = append(e.waiting, e.pending[:n]...)
	clear(e.pending[:n])
	e.pending = e.pending[n:]
}

// admitPrefix looks up the longest cached prefix. At least one prompt token is always computed.
func (e *Engine) admitPrefix(s *seq) {
	e.stats.PrefixQueryTokens += uint64(s.req.InputTokens)
	if !e.p.PrefixCaching || e.p.BlockSize <= 0 {
		return
	}
	blocks := e.cache.match(s.req.BlockHashes)
	cached := min(blocks*e.p.BlockSize, s.req.InputTokens-1)
	s.cached = cached
	s.prefilled = cached
	e.stats.PrefixHitTokens += uint64(cached)
}

// cacheCapacityBlocks: cached blocks live in KV memory not reserved by running sequences.
func (e *Engine) cacheCapacityBlocks() int {
	if !e.p.PrefixCaching || e.p.BlockSize <= 0 {
		return 0
	}
	return max(0, (e.p.KVTokens-e.kvUsed)/e.p.BlockSize)
}

func removeSeq(list []*seq, s *seq) []*seq {
	for i, x := range list {
		if x == s {
			copy(list[i:], list[i+1:])
			list[len(list)-1] = nil
			return list[:len(list)-1]
		}
	}
	return list
}

// prefixCache is an LRU set of block hashes.
type prefixCache struct {
	lru   *list.List // front = most recent; values are uint64 hashes
	index map[uint64]*list.Element
}

func newPrefixCache() *prefixCache {
	return &prefixCache{lru: list.New(), index: make(map[uint64]*list.Element)}
}

// match returns how many leading blocks are cached, and marks them as recently used.
func (c *prefixCache) match(hashes []uint64) int {
	n := 0
	for _, h := range hashes {
		el, ok := c.index[h]
		if !ok {
			break
		}
		c.lru.MoveToFront(el)
		n++
	}
	return n
}

func (c *prefixCache) insert(hashes []uint64, capacity int) {
	if capacity <= 0 {
		return
	}
	for _, h := range hashes {
		if el, ok := c.index[h]; ok {
			c.lru.MoveToFront(el)
			continue
		}
		c.index[h] = c.lru.PushFront(h)
	}
	for c.lru.Len() > capacity {
		el := c.lru.Back()
		delete(c.index, el.Value.(uint64))
		c.lru.Remove(el)
	}
}
