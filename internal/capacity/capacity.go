// Package capacity knows which places can take a request now: what is in flight, what is resting after a
// refusal and until when, and what has been spent. It knows nothing about providers, HTTP or money rules;
// callers tell it what rested and for how long. All state is in memory and keyed by name, so it survives a
// configuration reload.
//
// Invariants:
//   - a lease is given back exactly once, however the request ends;
//   - a rest is only ever lengthened by failures; only a successful probe ends it early or at its end;
//   - when a rest is over, exactly one request goes through as a probe until its result is known.
//
// Windows (5 hours, week) are not here: the provider's refusal is the only signal (D-52). They would be a
// new kind of state in this package and nowhere else.
package capacity

import (
	"sync"
	"sync/atomic"
	"time"
)

// Book is the state of all places. The zero value is not usable; call New.
type Book struct {
	mu     sync.RWMutex
	places map[key]*place
}

// key is a channel, or one model on it.
type key struct{ channel, model string }

type place struct {
	inflight atomic.Int64
	rest     atomic.Int64 // Unix nanoseconds; 0 = not resting
	probing  atomic.Bool
	fails    atomic.Int64 // failures in a row that caused a rest
	strikes  atomic.Int64 // failures in a row, resting or not
	requests atomic.Uint64
	spent    atomic.Int64 // micro-dollars
}

// New returns an empty book.
func New() *Book { return &Book{places: map[key]*place{}} }

func (b *Book) place(k key) *place {
	b.mu.RLock()
	p := b.places[k]
	b.mu.RUnlock()
	if p != nil {
		return p
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if p = b.places[k]; p == nil {
		p = &place{}
		b.places[k] = p
	}
	return p
}

// Lease is one request's hold on a channel and a model.
type Lease struct {
	channel, model           *place
	probeChannel, probeModel bool
	done                     atomic.Bool
}

// probeRetry is when to ask again while somebody else's probe is out.
const probeRetry = time.Second

// Ready reports whether the place could take a request now, without taking it; until is when to ask again.
func (b *Book) Ready(channel, model string, now time.Time) (ok bool, until time.Time) {
	c, m := b.place(key{channel, ""}), b.place(key{channel, model})
	u1, u2 := c.blocked(now), m.blocked(now)
	if u2.After(u1) {
		u1 = u2
	}
	return u1.IsZero(), u1
}

func (p *place) blocked(now time.Time) time.Time {
	r := p.rest.Load()
	switch {
	case r == 0:
		return time.Time{}
	case now.UnixNano() < r:
		return time.Unix(0, r)
	case p.probing.Load():
		return now.Add(probeRetry)
	}
	return time.Time{}
}

// Reserve takes the place, or says when to ask again.
func (b *Book) Reserve(channel, model string, now time.Time) (*Lease, time.Time) {
	l := &Lease{channel: b.place(key{channel, ""}), model: b.place(key{channel, model})}
	var until time.Time
	if l.probeChannel, until = l.channel.enter(now); !until.IsZero() {
		return nil, until
	}
	if l.probeModel, until = l.model.enter(now); !until.IsZero() {
		if l.probeChannel {
			l.channel.probing.Store(false) // give the first probe back: this request does not go out
		}
		return nil, until
	}
	for _, p := range []*place{l.channel, l.model} {
		p.inflight.Add(1)
		p.requests.Add(1)
	}
	return l, time.Time{}
}

func (p *place) enter(now time.Time) (probe bool, until time.Time) {
	r := p.rest.Load()
	switch {
	case r == 0:
		return false, time.Time{}
	case now.UnixNano() < r:
		return false, time.Unix(0, r)
	case !p.probing.CompareAndSwap(false, true):
		return false, now.Add(probeRetry)
	}
	// The probe is ours, but a failure may have lengthened the rest, or a success ended it, since r was read.
	if r = p.rest.Load(); r == 0 || now.UnixNano() < r {
		p.probing.Store(false)
		if r == 0 {
			return false, time.Time{}
		}
		return false, time.Unix(0, r)
	}
	return true, time.Time{}
}

// Rest says what must rest after a failure. A zero Until rests nothing.
type Rest struct {
	Channel bool // the whole channel, else only the model
	Until   time.Time
	// After is how many failures in a row it takes (0 or 1: the first). One dead pooled connection must not
	// close a channel (BUG-22). A failed probe rests at once.
	After int
}

// Fails is the number of failures in a row that rested the channel or the model, before this one.
func (l *Lease) Fails(channel bool) int {
	if channel {
		return int(l.channel.fails.Load())
	}
	return int(l.model.fails.Load())
}

// Success gives the lease back: the place answered.
func (l *Lease) Success(microUSD int64) { l.end(true, Rest{}, microUSD) }

// Fail gives the lease back after a refusal or a break; it reports whether something rests now.
func (l *Lease) Fail(r Rest) bool { return l.end(false, r, 0) }

// Cancel gives the lease back when the request ended without saying anything about the place (the client
// left, a later step failed). Safe to call after Success or Fail: only the first one counts.
func (l *Lease) Cancel() { l.end(false, Rest{}, 0) }

func (l *Lease) end(ok bool, r Rest, microUSD int64) (rested bool) {
	if !l.done.CompareAndSwap(false, true) {
		return false
	}
	for _, e := range []struct {
		p       *place
		probe   bool
		resting bool
	}{{l.channel, l.probeChannel, r.Channel && !r.Until.IsZero()}, {l.model, l.probeModel, !r.Channel && !r.Until.IsZero()}} {
		e.p.inflight.Add(-1)
		e.p.spent.Add(microUSD)
		if ok {
			e.p.strikes.Store(0)
		}
		if e.resting && (e.p.strikes.Add(1) >= int64(r.After) || e.probe) {
			e.p.lengthen(r.Until)
			e.p.fails.Add(1)
			rested = true
		}
		if e.probe {
			if ok {
				e.p.rest.Store(0)
				e.p.fails.Store(0)
			}
			e.p.probing.Store(false) // last: the next probe must see the result
		}
	}
	return rested
}

// lengthen moves the rest to a later time, never an earlier one.
func (p *place) lengthen(until time.Time) {
	n := until.UnixNano()
	for {
		cur := p.rest.Load()
		if cur >= n || p.rest.CompareAndSwap(cur, n) {
			return
		}
	}
}

// Clear ends every rest of a channel (its configuration changed: a new key deserves a try).
func (b *Book) Clear(channel string) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for k, p := range b.places {
		if k.channel == channel {
			p.rest.Store(0)
			p.fails.Store(0)
		}
	}
}

// Stat is one line for metrics and the decision record.
type Stat struct {
	Channel, Model string // Model "" = the whole channel
	Inflight       int64
	Requests       uint64
	SpentMicroUSD  int64
	RestUntil      time.Time
}

// Stats returns a snapshot.
func (b *Book) Stats() []Stat {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]Stat, 0, len(b.places))
	for k, p := range b.places {
		s := Stat{Channel: k.channel, Model: k.model, Inflight: p.inflight.Load(), Requests: p.requests.Load(), SpentMicroUSD: p.spent.Load()}
		if r := p.rest.Load(); r != 0 {
			s.RestUntil = time.Unix(0, r)
		}
		out = append(out, s)
	}
	return out
}

// Inflight is the number of requests a channel is serving.
func (b *Book) Inflight(channel string) int64 { return b.place(key{channel, ""}).inflight.Load() }
