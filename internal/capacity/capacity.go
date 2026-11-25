// Package capacity knows which places can take a request now: what is in flight, what is resting after a
// refusal and until when, and what has been spent. It knows nothing about providers, HTTP or money rules;
// callers tell it what rested and for how long. All state is in memory and keyed by name, so it survives a
// configuration reload.
//
// Invariants:
//   - a lease is given back exactly once, however the request ends;
//   - a rest is only ever lengthened by failures; only a successful probe ends it early or at its end;
//   - when a rest is over, exactly one request goes through as a probe until the place begins to answer;
//   - failures of requests that were out together count once; those from before Clear not at all.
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

// place has one small lock: its fields must change together, and a string of atomics let a burst of failures
// count many times (BUG-23). It is held for a few instructions and never together with another place's.
type place struct {
	mu       sync.Mutex
	inflight int64
	requests uint64
	spent    int64     // micro-dollars
	rest     time.Time // zero = not resting
	probing  bool
	fails    int    // rests in a row
	strikes  int    // failures in a row, resting or not
	epoch    uint64 // counts Clear: what an older request learned is about the old configuration (BUG-24)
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

// Lease is one request's hold on a channel and a model. Its methods belong to the request's goroutine; ending
// it twice is safe from any.
type Lease struct {
	channel, model hold
	done           atomic.Bool
}

// hold is what one request knew about a place when it entered.
type hold struct {
	p     *place
	probe bool
	fails int
	epoch uint64
}

// probeRetry is when to ask again while somebody else's probe is out.
const probeRetry = time.Second

// Ready reports whether the place could take a request now, without taking it; until is when to ask again.
func (b *Book) Ready(channel, model string, now time.Time) (ok bool, until time.Time) {
	u1, u2 := b.place(key{channel, ""}).blocked(now), b.place(key{channel, model}).blocked(now)
	if u2.After(u1) {
		u1 = u2
	}
	return u1.IsZero(), u1
}

func (p *place) blocked(now time.Time) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.blockedLocked(now)
}

func (p *place) blockedLocked(now time.Time) time.Time {
	switch {
	case p.rest.IsZero():
		return time.Time{}
	case now.Before(p.rest):
		return p.rest
	case p.probing:
		return now.Add(probeRetry)
	}
	return time.Time{}
}

// Reserve takes the place, or says when to ask again.
func (b *Book) Reserve(channel, model string, now time.Time) (*Lease, time.Time) {
	l := &Lease{channel: hold{p: b.place(key{channel, ""})}, model: hold{p: b.place(key{channel, model})}}
	if until := l.channel.enter(now); !until.IsZero() {
		return nil, until
	}
	if until := l.model.enter(now); !until.IsZero() {
		l.channel.leave() // give the channel back, its probe too: this request does not go out
		return nil, until
	}
	return l, time.Time{}
}

func (h *hold) enter(now time.Time) (until time.Time) {
	p := h.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if until = p.blockedLocked(now); !until.IsZero() {
		return until
	}
	h.probe = !p.rest.IsZero()
	p.probing = p.probing || h.probe
	h.fails, h.epoch = p.fails, p.epoch
	p.inflight++
	p.requests++
	return time.Time{}
}

// leave undoes enter.
func (h *hold) leave() {
	p := h.p
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inflight--
	p.requests--
	if h.probe && h.epoch == p.epoch {
		p.probing = false
	}
}

// Rest says what must rest after a failure. A zero Until rests nothing.
type Rest struct {
	Channel bool // the whole channel, else only the model
	Until   time.Time
	// After is how many failures in a row it takes (0 or 1: the first). One dead pooled connection must not
	// close a channel (BUG-22). A failed probe rests at once.
	After int
}

// Fails is the number of rests in a row before this request was sent. Requests that were out together see the
// same number, so a burst that fails together is one step of a ladder, not many (BUG-23).
func (l *Lease) Fails(channel bool) int {
	if channel {
		return l.channel.fails
	}
	return l.model.fails
}

// Answered says that the place has begun to answer. The lease stays; a probe has proved its point, so others
// need not wait for the end of a long answer (BUG-26).
func (l *Lease) Answered() {
	if l.done.Load() {
		return
	}
	l.channel.answered()
	l.model.answered()
}

func (h *hold) answered() {
	if !h.probe { // the common case takes no lock
		return
	}
	p := h.p
	p.mu.Lock()
	defer p.mu.Unlock()
	h.recoverLocked()
}

// recoverLocked ends the rest this hold is the probe of.
func (h *hold) recoverLocked() {
	if h.probe && h.epoch == h.p.epoch {
		h.p.rest, h.p.probing, h.p.fails, h.p.strikes = time.Time{}, false, 0, 0
	}
	h.probe, h.fails = false, 0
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
	a, b := r, r
	if r.Channel {
		b.Until = time.Time{}
	} else {
		a.Until = time.Time{}
	}
	ra, rb := l.channel.end(ok, a, microUSD), l.model.end(ok, b, microUSD)
	return ra || rb
}

func (h *hold) end(ok bool, r Rest, microUSD int64) (rested bool) {
	p := h.p
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inflight--
	p.spent += microUSD
	if h.epoch != p.epoch {
		return false // it ran on a configuration that is gone
	}
	if ok {
		p.strikes = 0
		h.recoverLocked()
	}
	if !r.Until.IsZero() {
		p.strikes++
		if p.strikes >= r.After || h.probe {
			rested = true
			if r.Until.After(p.rest) { // a rest is only ever lengthened
				p.rest = r.Until
			}
			if p.fails == h.fails {
				p.fails++
			}
		}
	}
	if h.probe {
		p.probing = false
	}
	return rested
}

// Clear ends every rest of a channel (its configuration changed: a new key deserves a try).
func (b *Book) Clear(channel string) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for k, p := range b.places {
		if k.channel == channel {
			p.mu.Lock()
			p.rest, p.probing, p.fails, p.strikes = time.Time{}, false, 0, 0
			p.epoch++
			p.mu.Unlock()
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
		p.mu.Lock()
		out = append(out, Stat{Channel: k.channel, Model: k.model, Inflight: p.inflight, Requests: p.requests, SpentMicroUSD: p.spent, RestUntil: p.rest})
		p.mu.Unlock()
	}
	return out
}

// Inflight is the number of requests a channel is serving.
func (b *Book) Inflight(channel string) int64 {
	p := b.place(key{channel, ""})
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inflight
}
