package budget

import (
	"sync"
	"time"
)

// wallet is one account's money in this process: a cache of what PostgreSQL holds for it, never a second
// truth (R-c). It keeps three facts and computes the rest:
//
//	lease     what PostgreSQL says this process holds of the account (written only by the sync loop)
//	reserved  worst cases of the requests now open
//	pending   charges settled and not yet flushed
//	available = lease − reserved − pending
//
// Because availability is computed, dropping every block after the process was declared dead (R1) is only
// "lease = what PostgreSQL said": requests that are still open lower reserved when they end and can never
// bring money back that was given back.
type wallet struct {
	account int64

	mu        sync.Mutex
	lease     int64
	reserved  int64
	pending   int64
	need      int64         // the worst cases of the requests waiting for money, added; 0: nobody waits
	asked     chan struct{} // closed when the sync loop has asked PostgreSQL for need
	elsewhere int64         // what other processes held at the last refused grant (BUG-37)
	failed    bool          // the last grant failed (PostgreSQL unreachable): the answer is "retry", not "no money"
	granted   int64         // the last block, to top up when half of it is used
	empty     time.Time     // a grant found no free money: until then requests that do not fit are answered without asking PostgreSQL (BUG-69)
	used      time.Time
	gone      bool // given back while idle and forgotten: look it up again
}

func newWallet(account int64) *wallet { return &wallet{account: account, asked: make(chan struct{})} }

func (w *wallet) availableLocked() int64 { return w.lease - w.reserved - w.pending }

// tryLocked reserves worst if it is available.
func (w *wallet) tryLocked(worst int64, now time.Time) bool {
	w.used = now
	if w.availableLocked() < worst {
		return false
	}
	w.reserved += worst
	return true
}

// lowLocked says the loop should top up: half of the last block is used (escrow: the next block is asked before
// this one runs out, so requests do not wait).
func (w *wallet) lowLocked() bool { return w.granted > 0 && w.availableLocked() < w.granted/2 }

// settle ends one request: its worst case is no longer reserved and what it cost waits for the flush.
func (w *wallet) settle(worst, cost int64) {
	w.mu.Lock()
	w.reserved -= worst
	w.pending += cost
	w.mu.Unlock()
}
