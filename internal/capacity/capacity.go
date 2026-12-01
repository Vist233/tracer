// Package capacity knows whether a channel can take a request now: what is in flight, what is resting after a
// refusal and until when, and what has been spent. It knows nothing about providers, HTTP or money rules;
// callers tell it what rested and for how long. All state is in memory.
//
// State belongs to a configuration, not to a name: a channel whose address, key or profile changed gets a new
// Channel, so what a request learned with the old key can never be held against the new one (BUG-24).
//
// Invariants:
//   - a lease is given back exactly once, however the request ends;
//   - a rest is only ever lengthened by failures; only a probe that is answered ends it (not one judged bad);
//   - when a rest is over, exactly one request goes through as a probe until the place begins to answer;
//   - requests that were out together are one observation: their failures count once;
//   - a request that waited long without any sign of life from the place is enough evidence alone (BUG-29).
//
// Windows (5 hours, week) are not here: the provider's refusal is the only signal (D-52). They would be a
// new kind of state in this package and nowhere else.
package capacity

import (
	"sync"
	"sync/atomic"
	"time"
)

// Channel is the state of one configured channel and the models on it, named by the upstream model: a
// changed mapping is a new place, and a request still on the old mapping can only teach the old one (BUG-46).
// The zero value is ready.
type Channel struct {
	whole  place
	mu     sync.RWMutex
	models map[string]*place
}

// place has one small lock: its fields must change together, and a string of atomics let a burst of failures
// count many times (BUG-23). It is held for a few instructions and never together with another place's.
type place struct {
	mu       sync.Mutex
	inflight int64
	requests uint64
	spent    int64     // micro-dollars
	rest     time.Time // zero = not resting
	reason   string    // the verdict that started the rest, for the owner (SEC-4)
	probing  bool
	fails    streak // rests in a row
	strikes  streak // failures in a row, resting or not; a beginning answer ends them
	cuts     streak // answers that broke after they began, in a row; only a whole answer ends them (BUG-28)
	entered  uint64 // requests so far: the order in which they were sent
	lives    uint64 // signs of life so far: answers that began
}

// streak counts failures in a row. A failure counts only if its request was sent after the previous counted one
// was known: requests that were out together are one observation, however many there are (BUG-23, BUG-27).
type streak struct {
	n     int
	last  uint64    // requests entered when the last one was counted
	first time.Time // when the first one was known
}

func (s *streak) add(order, entered uint64, at time.Time) {
	if s.n == 0 {
		s.first = at
	}
	if s.n == 0 || order > s.last {
		s.n, s.last = s.n+1, entered
	}
}

func (c *Channel) model(name string) *place {
	c.mu.RLock()
	p := c.models[name]
	c.mu.RUnlock()
	if p != nil {
		return p
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if p = c.models[name]; p == nil {
		p = &place{}
		if c.models == nil {
			c.models = map[string]*place{}
		}
		c.models[name] = p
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
	order uint64
	fails int
	lives uint64    // signs of life before this request was sent
	since time.Time // when it was sent
}

// probeRetry is when to ask again while somebody else's probe is out.
const probeRetry = time.Second

// Ready reports whether the model could take a request now, without taking it; until is when to ask again.
func (c *Channel) Ready(model string, now time.Time) (ok bool, until time.Time) {
	u1, u2 := c.whole.blocked(now), c.model(model).blocked(now)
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
func (c *Channel) Reserve(model string, now time.Time) (*Lease, time.Time) {
	l := &Lease{channel: hold{p: &c.whole}, model: hold{p: c.model(model)}}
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
	p.entered++
	h.order, h.fails, h.lives, h.since = p.entered, p.fails.n, p.lives, now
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
	if h.probe {
		p.probing = false
	}
}

// Rest says what must rest after a failure. A zero Until rests nothing.
type Rest struct {
	Channel bool // the whole channel, else only the model
	Until   time.Time
	// After and Over ask for more than one failure: After of them in a row, the first known at least Over before
	// this one (At), and no sign of life in between. A number alone is not enough: failures are known at
	// once and successes later, and at 200 requests a second, three in a row happen every second to a provider
	// that answers 80% (BUG-27). How long nothing has worked does not depend on the traffic. A failed probe
	// rests at once, and so does a request that itself waited at least Silent without the place showing any
	// sign of life to anybody since it was sent (BUG-29); Silent is kept separate from Over so a slow but
	// ordinary wait ending in one failure does not rest at once (R7).
	After  int
	Over   time.Duration
	Silent time.Duration
	At     time.Time
	// Broken: the answer broke after it had begun. The place is alive, so a beginning answer proves nothing;
	// these count in a row until an answer is whole (BUG-28).
	Broken bool
	// Reason names the verdict (auth, money, rate, plan, overload, cut, ...), shown to the owner (SEC-4).
	Reason string
}

// Fails is the number of rests in a row before this request was sent. Requests that were out together see the
// same number, so a burst that fails together is one step of a ladder, not many (BUG-23).
func (l *Lease) Fails(channel bool) int {
	if channel {
		return l.channel.fails
	}
	return l.model.fails
}

// Answered says that the place has begun to answer. The lease stays. What is known counts when it is known, not
// when the answer ends: failures in a row end here, and a probe has proved its point, so others need not wait
// for the end of a long answer (BUG-26).
func (l *Lease) Answered() {
	if l.done.Load() {
		return
	}
	l.channel.answered()
	l.model.answered()
}

func (h *hold) answered() {
	h.p.mu.Lock()
	defer h.p.mu.Unlock()
	h.healthyLocked()
}

// healthyLocked records that the place works. Only a probe ends a rest: an older request may have been
// accepted before the limit was reached.
func (h *hold) healthyLocked() {
	p := h.p
	p.strikes = streak{}
	p.lives++
	if h.probe {
		p.rest, p.reason, p.probing, p.fails = time.Time{}, "", false, streak{}
		h.probe, h.fails = false, 0
	}
}

// Success gives the lease back: the place answered.
func (l *Lease) Success(microUSD int64) { l.end(true, Rest{}, microUSD) }

// Judged gives the lease back when the place refused the request itself (a client error). The place is alive,
// so failures in a row end, but it has not served: a probe ends no rest. A provider may judge a bad request
// before it checks the account, so a 400 to a probe says nothing about money (formal/Failover.tla, ClientFirst).
func (l *Lease) Judged() {
	if !l.done.CompareAndSwap(false, true) {
		return
	}
	l.channel.judged()
	l.model.judged()
}

func (h *hold) judged() {
	p := h.p
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inflight--
	p.strikes = streak{}
	p.lives++
	if h.probe {
		p.probing = false
	}
}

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
	if ok {
		h.healthyLocked()
		p.cuts = streak{} // a whole answer
	}
	if !r.Until.IsZero() {
		row := &p.strikes
		if r.Broken {
			row = &p.cuts
		}
		row.add(h.order, p.entered, r.At)
		inRow := row.n >= r.After && r.At.Sub(row.first) >= r.Over
		silent := r.Silent > 0 && !r.Broken && p.lives == h.lives && r.At.Sub(h.since) >= r.Silent
		if h.probe || inRow || silent {
			rested = true
			if r.Until.After(p.rest) { // a rest is only ever lengthened
				p.rest, p.reason = r.Until, r.Reason
			}
			p.fails.add(h.order, p.entered, r.At)
		}
	}
	if h.probe {
		p.probing = false
	}
	return rested
}

// Stat is one line for metrics and tests.
type Stat struct {
	Model         string // "" = the whole channel
	Inflight      int64
	Requests      uint64
	SpentMicroUSD int64
	RestUntil     time.Time
	RestReason    string // the verdict behind the longest rest so far; "" when not resting
}

func (p *place) stat(model string) Stat {
	p.mu.Lock()
	defer p.mu.Unlock()
	return Stat{Model: model, Inflight: p.inflight, Requests: p.requests, SpentMicroUSD: p.spent, RestUntil: p.rest, RestReason: p.reason}
}

// Stats returns a snapshot, the whole channel first.
func (c *Channel) Stats() []Stat {
	out := []Stat{c.whole.stat("")}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for name, p := range c.models {
		out = append(out, p.stat(name))
	}
	return out
}

// Inflight is the number of requests the channel is serving.
func (c *Channel) Inflight() int64 { return c.whole.stat("").Inflight }
