package server

import (
	"errors"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/Vist233/tracer/internal/protocol"
)

// budget is the global cap on request-body bytes held in memory (hop 1). Accounting is by buffer
// capacity, which is what the memory really costs.
type budget struct {
	limit int64
	used  atomic.Int64
}

// take reserves n bytes if they fit. A compare-and-swap loop, not "add then undo": with add-then-
// undo the counter briefly exceeds the limit, so concurrent requests that would fit are refused and
// the gauge reports more than the limit (BUG-10). With CAS the counter never passes the limit.
func (b *budget) take(n int64) bool {
	return casAdd(&b.used, n, b.limit)
}

// casAdd adds n to v unless the result would exceed limit.
func casAdd(v *atomic.Int64, n, limit int64) bool {
	for {
		cur := v.Load()
		if cur+n > limit {
			return false
		}
		if v.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (b *budget) give(n int64) { b.used.Add(-n) }

var errBudget = errors.New("body budget exhausted")

const minBodyBuf = 16 << 10

// readBody reads the whole body under the size limit, the read deadline and the memory budget.
// It returns the body and the bytes taken from the budget (to give back later), or a protocol
// error to send, or errClientGone when nobody is left to answer.
func readBody(w http.ResponseWriter, r *http.Request, limit int64, deadline time.Time, bud *budget) ([]byte, int64, error) {
	if r.ContentLength > limit {
		return nil, 0, protocol.RequestTooLarge(limit)
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(deadline)
	defer rc.SetReadDeadline(time.Time{}) // the response may stream for minutes

	capacity := int64(minBodyBuf)
	if r.ContentLength >= 0 {
		capacity = r.ContentLength
	}
	if !bud.take(capacity) {
		return nil, 0, errBudget
	}
	taken := capacity
	buf := make([]byte, 0, capacity)
	body := http.MaxBytesReader(w, r.Body, limit)
	for {
		if int64(len(buf)) == int64(cap(buf)) {
			// Grow (unknown length, or a client sending more than it announced: MaxBytesReader
			// still bounds it). Probe with one byte first so an exactly-sized buffer does not
			// double just to read EOF.
			var one [1]byte
			n, err := body.Read(one[:])
			if n == 0 {
				if err == io.EOF {
					return buf, taken, nil
				}
				if err != nil {
					bud.give(taken)
					return nil, 0, classify(err, limit)
				}
				continue
			}
			grow := min(max(int64(cap(buf)), minBodyBuf), limit+1-int64(cap(buf)))
			if grow <= 0 {
				grow = 1
			}
			if !bud.take(grow) {
				bud.give(taken)
				return nil, 0, errBudget
			}
			taken += grow
			nb := make([]byte, len(buf), int64(cap(buf))+grow)
			copy(nb, buf)
			buf = append(nb, one[0])
			continue
		}
		n, err := body.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			return buf, taken, nil
		}
		if err != nil {
			bud.give(taken)
			return nil, 0, classify(err, limit)
		}
	}
}

var errClientGone = errors.New("client gone")

func classify(err error, limit int64) error {
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe):
		return protocol.RequestTooLarge(limit)
	case errors.Is(err, os.ErrDeadlineExceeded):
		return protocol.RequestTimeout()
	default:
		return errClientGone
	}
}
