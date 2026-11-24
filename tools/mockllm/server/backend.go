// Package server exposes engines over an OpenAI-compatible HTTP API with vLLM-style metrics.
package server

import (
	"context"
	"sync/atomic"
	"time"

	"mockllm/engine"
)

// stream is the shared state between the engine loop and one HTTP handler.
// The loop writes; the handler reads. Tokens are synthetic, so only counts are shared.
type stream struct {
	id       uint64
	produced atomic.Int64  // tokens generated so far
	cached   atomic.Int64  // prompt tokens served from the prefix cache
	done     atomic.Bool   // last token generated
	notify   chan struct{} // capacity 1: coalesced wake-up for the handler
}

func (s *stream) wake() {
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

type cmd struct {
	at     time.Duration
	submit *stream
	req    engine.Request
	reply  chan error
	cancel uint64
}

// Backend runs one engine in real time. All engine access happens on the loop goroutine.
type Backend struct {
	Index int
	Model string

	eng     *engine.Engine
	start   time.Time
	cmds    chan cmd
	streams map[uint64]*stream // owned by the loop
	nextID  atomic.Uint64
	stats   atomic.Pointer[engine.Stats]
	faults  atomic.Pointer[Faults]

	requests      atomic.Uint64
	httpCancelled atomic.Uint64
	faultCounts   [faultKinds]atomic.Uint64
}

// NewBackend creates a backend; call Run to start its loop.
func NewBackend(index int, model string, p engine.Profile) *Backend {
	b := &Backend{
		Index:   index,
		Model:   model,
		eng:     engine.New(p),
		start:   time.Now(),
		cmds:    make(chan cmd, 4096),
		streams: make(map[uint64]*stream),
	}
	st := b.eng.Stats()
	b.stats.Store(&st)
	b.faults.Store(&Faults{})
	return b
}

// Profile returns the engine profile.
func (b *Backend) Profile() engine.Profile { return b.eng.Profile() }

// Stats returns the latest engine snapshot (published after every step).
func (b *Backend) Stats() engine.Stats { return *b.stats.Load() }

func (b *Backend) now() time.Duration { return time.Since(b.start) }

// maxLag bounds how far the engine clock may trail the wall clock (after a pause of the process,
// the engine jumps forward instead of replaying the backlog at full speed).
const maxLag = 50 * time.Millisecond

// submit registers a request with the engine and returns its stream.
func (b *Backend) submit(ctx context.Context, in, out int, hashes []uint64) (*stream, error) {
	s := &stream{id: b.nextID.Add(1), notify: make(chan struct{}, 1)}
	reply := make(chan error, 1)
	c := cmd{at: b.now(), submit: s, reply: reply,
		req: engine.Request{ID: s.id, InputTokens: in, OutputTokens: out, BlockHashes: hashes}}
	select {
	case b.cmds <- c:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case err := <-reply:
		return s, err
	case <-ctx.Done():
		b.cancel(s.id)
		return nil, ctx.Err()
	}
}

// cancel removes a request from the engine (client gone). Never blocks the caller for long.
func (b *Backend) cancel(id uint64) {
	b.cmds <- cmd{at: b.now(), cancel: id}
}

// Run drives the engine until ctx ends.
//
// Steps are scheduled on an absolute clock (vnow): each step ends at start+vnow+dur, so timer
// lateness is absorbed by the next wait instead of accumulating into every token.
func (b *Backend) Run(ctx context.Context) {
	var queued []cmd
	var vnow time.Duration
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		// Commands that arrived during the last step are applied now.
		for _, c := range queued {
			b.apply(c)
		}
		queued = queued[:0]
		b.drain(&queued)
		for _, c := range queued {
			b.apply(c)
		}
		queued = queued[:0]

		vnow = max(vnow, b.now()-maxLag)
		evs, dur, ok := b.eng.Step(vnow)
		if !ok {
			vnow = b.now()
			b.publish()
			wait := time.Hour
			if w, has := b.eng.NextWake(); has {
				wait = max(0, w-b.now())
			}
			resetTimer(timer, wait)
			select {
			case c := <-b.cmds:
				queued = append(queued, c)
			case <-timer.C:
			case <-ctx.Done():
				return
			}
			continue
		}

		// The step takes dur of wall time; keep accepting commands meanwhile.
		vnow += dur
		if wait := vnow - b.now(); wait > 0 {
			resetTimer(timer, wait)
		wait:
			for {
				select {
				case c := <-b.cmds:
					queued = append(queued, c)
				case <-timer.C:
					break wait
				case <-ctx.Done():
					return
				}
			}
		}
		for _, ev := range evs {
			s, ok := b.streams[ev.ID]
			if !ok {
				continue
			}
			if ev.Generated == 1 {
				s.cached.Store(int64(ev.CachedTokens))
			}
			s.produced.Store(int64(ev.Generated))
			if ev.Kind == engine.Finished {
				s.done.Store(true)
				delete(b.streams, ev.ID)
			}
			s.wake()
		}
		b.publish()
	}
}

func (b *Backend) drain(into *[]cmd) {
	for {
		select {
		case c := <-b.cmds:
			*into = append(*into, c)
		default:
			return
		}
	}
}

func (b *Backend) apply(c cmd) {
	if c.submit != nil {
		err := b.eng.Submit(c.req, max(c.at, 0))
		if err == nil {
			b.streams[c.req.ID] = c.submit
		}
		c.reply <- err
		return
	}
	if _, ok := b.streams[c.cancel]; ok {
		delete(b.streams, c.cancel)
	}
	b.eng.Cancel(c.cancel)
}

func (b *Backend) publish() {
	st := b.eng.Stats()
	b.stats.Store(&st)
}

func resetTimer(t *time.Timer, d time.Duration) {
	t.Stop()
	select {
	case <-t.C:
	default:
	}
	t.Reset(d)
}
