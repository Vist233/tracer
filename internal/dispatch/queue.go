package dispatch

import (
	"context"
	"sync"
)

// turns is the queue of one model (D-60): requests that found every place resting wait for the earliest end of
// a rest, then try the decision again one at a time, in round robin between keys, so a key with many waiting
// requests cannot starve a key with one.
//
// A turn is held by at most one request. It is handed on when the holder got a place (and goes out), or found
// none again (and waits for the next end), or left. Only one request tries at a time, so at a rest's end the
// first one is the probe (capacity allows one) and the others wait for its answer instead of all asking at once.
type turns struct {
	perKey, perModel int

	mu      sync.Mutex
	held    bool
	ready   map[int64][]chan struct{} // per key, the requests that want a turn, in order
	ring    []int64                   // keys with requests that want a turn
	pos     int                       // the key whose turn is next
	waiting map[int64]int             // requests in the queue per key (waiting for a rest's end or a turn)
	total   int
}

func newTurns(perKey, perModel int) *turns {
	return &turns{perKey: perKey, perModel: perModel, ready: map[int64][]chan struct{}{}, waiting: map[int64]int{}}
}

// admit lets a request into the queue, unless its key or the model has as many waiting as allowed.
func (q *turns) admit(key int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting[key] >= q.perKey || q.total >= q.perModel {
		return false
	}
	q.waiting[key]++
	q.total++
	return true
}

// leave takes a request out of the queue.
func (q *turns) leave(key int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting[key]--; q.waiting[key] <= 0 {
		delete(q.waiting, key)
	}
	q.total--
}

// take waits for the turn. false: ctx ended first (and a turn handed over meanwhile is handed on).
func (q *turns) take(ctx context.Context, key int64) bool {
	q.mu.Lock()
	if !q.held && len(q.ring) == 0 {
		q.held = true
		q.mu.Unlock()
		return true
	}
	ch := make(chan struct{})
	if len(q.ready[key]) == 0 {
		q.ring = append(q.ring, key)
	}
	q.ready[key] = append(q.ready[key], ch)
	q.mu.Unlock()
	select {
	case <-ch:
		return true
	case <-ctx.Done():
	}
	q.abandon(key, ch)
	return false
}

// abandon takes a request that gave up out of the ring; if the turn was handed to it just as it left, it is
// handed on, or it would be lost.
func (q *turns) abandon(key int64, ch chan struct{}) {
	q.mu.Lock()
	defer q.mu.Unlock()
	select {
	case <-ch:
		q.passLocked()
	default:
		q.removeLocked(key, ch)
	}
}

// give hands the turn on to the next key in the ring.
func (q *turns) give() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.passLocked()
}

func (q *turns) passLocked() {
	if len(q.ring) == 0 {
		q.held = false
		return
	}
	q.pos %= len(q.ring)
	key := q.ring[q.pos]
	ch := q.ready[key][0]
	if q.ready[key] = q.ready[key][1:]; len(q.ready[key]) == 0 {
		delete(q.ready, key)
		q.ring = append(q.ring[:q.pos], q.ring[q.pos+1:]...) // the next key moves into pos
	} else {
		q.pos++
	}
	q.held = true
	close(ch)
}

func (q *turns) removeLocked(key int64, ch chan struct{}) {
	rs := q.ready[key]
	for i, c := range rs {
		if c == ch {
			rs = append(rs[:i], rs[i+1:]...)
			break
		}
	}
	if len(rs) > 0 {
		q.ready[key] = rs
		return
	}
	delete(q.ready, key)
	for i, k := range q.ring {
		if k == key {
			q.ring = append(q.ring[:i], q.ring[i+1:]...)
			if i < q.pos {
				q.pos--
			}
			break
		}
	}
}
