package budget

// Every interleaving of the money protocol (D-62, phases/step-4-accounts.md §14), as TestEveryInterleaving does
// for capacity.
//
// Where can order matter? A wallet changes only under its lock, and only the loop talks to PostgreSQL (R-f), with
// no lock held while a statement runs. So the places where another order is possible are exactly the statements:
// between the loop's decision and the statement, between the statement taking effect in the database and its
// reply reaching the loop, and outside this process (other gateways, the clock, being declared dead). The test
// makes each statement two moves (it takes effect; its reply arrives, or is lost), runs the requests' critical
// sections between them, and enumerates every order up to a depth, checking against rules written from the
// database's side, not from the code:
//
//	no overspend   what open requests may still cost plus what is charged but not yet written never exceeds
//	               the lease the database says this process holds (while it is alive there)
//	bounded        after being declared dead, free money is negative by at most what was open then
//	exactly once   in the end every settled request is charged once, with its cost, and the balance is the
//	               initial balance minus those costs
//	nothing kept   after shutdown the process holds no lease in the database
//
// The database below follows store/money.go statement by statement (one account, this process, and "others" for
// every other process).

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
)

// db is PostgreSQL for account 1 as store/money.go changes it.
type db struct {
	balance, held   int64
	mine, others    int64 // leases: this process's, all others'
	alive           bool  // this process's instances row exists
	beatAt          time.Time
	seq             int64 // a logical clock for updated_at and wanted_at
	leaseAt, wanted int64
	entries         map[string]int64 // request id → amount charged
}

func (d *db) free() int64 { return d.balance - d.held }

func (d *db) grant(now time.Time, want, min int64) Granted {
	var g Granted
	g.Fresh = !d.alive
	d.alive, d.beatAt = true, now
	if f := d.free(); f >= min {
		g.Got = min64(f, max(want, f/4))
		d.held += g.Got
		d.mine += g.Got
		d.seq++
		d.leaseAt = d.seq
	} else {
		g.Elsewhere = d.others
		if d.others > 0 {
			d.seq++
			d.wanted = d.seq
		}
	}
	g.Lease = d.mine
	return g
}

func (d *db) flush(es []Entry) map[int64]int64 {
	var spent int64
	for _, e := range es {
		if _, ok := d.entries[e.RequestID]; ok {
			continue
		}
		d.entries[e.RequestID] = -e.Amount
		spent -= e.Amount
	}
	covered := min64(spent, d.mine)
	if spent > 0 && d.alive {
		d.mine -= covered
		d.seq++
		d.leaseAt = d.seq
	} else {
		covered = 0 // no lease row: nothing covered
	}
	d.balance -= spent
	d.held -= covered
	out := map[int64]int64{}
	if len(es) > 0 {
		out[1] = d.mine
	}
	return out
}

func (d *db) beat(now time.Time) (map[int64]int64, bool) {
	if !d.alive {
		return map[int64]int64{}, false
	}
	d.beatAt = now
	if d.mine == 0 {
		return map[int64]int64{}, true // a lease row of 0 is still a row, but no grant here leaves one at 0 that matters
	}
	return map[int64]int64{1: d.mine}, true
}

func (d *db) wantedList() []Want {
	if d.alive && d.mine > 0 && d.wanted > d.leaseAt {
		return []Want{{Account: 1, Lease: d.mine}}
	}
	return nil
}

func (d *db) giveBackPart(amount int64) int64 {
	if !d.alive {
		return 0
	}
	back := min64(amount, d.mine)
	d.mine -= back
	d.held -= back
	d.seq++
	d.leaseAt = d.seq
	return d.mine
}

func (d *db) giveBack() {
	d.held -= d.mine
	d.mine = 0
}

func min64(a, b int64) int64 { return min(a, b) }

// call is one statement the loop is inside of.
type call struct {
	do        func() (any, error)
	res       any
	err       error
	committed bool
	resume    chan struct{}
}

var errLost = errors.New("statement failed")

// parkBank is the Bank of the test: every statement stops until the test lets it take effect and return.
type parkBank struct{ h *world }

func (p parkBank) run(do func() (any, error)) (any, error) {
	c := &call{do: do, resume: make(chan struct{})}
	p.h.parked <- c
	<-c.resume
	return c.res, c.err
}

func (p parkBank) Grant(_ context.Context, _ int64, want, min int64) (Granted, error) {
	r, err := p.run(func() (any, error) { return p.h.d.grant(p.h.clk.Now(), want, min), nil })
	if err != nil {
		return Granted{}, err
	}
	return r.(Granted), nil
}

func (p parkBank) Flush(_ context.Context, es []Entry, _ []Attempt) (map[int64]int64, error) {
	es = append([]Entry(nil), es...)
	r, err := p.run(func() (any, error) { return p.h.d.flush(es), nil })
	if err != nil {
		return nil, err
	}
	return r.(map[int64]int64), nil
}

func (p parkBank) Beat(context.Context) (map[int64]int64, bool, error) {
	var alive bool
	r, err := p.run(func() (any, error) {
		l, a := p.h.d.beat(p.h.clk.Now())
		alive = a
		return l, nil
	})
	if err != nil {
		return nil, false, err
	}
	return r.(map[int64]int64), alive, nil
}

func (p parkBank) Wanted(context.Context) ([]Want, error) {
	r, err := p.run(func() (any, error) { return p.h.d.wantedList(), nil })
	if err != nil {
		return nil, err
	}
	return r.([]Want), nil
}

func (p parkBank) GiveBackPart(_ context.Context, _ int64, amount int64) (int64, error) {
	r, err := p.run(func() (any, error) { return p.h.d.giveBackPart(amount), nil })
	if err != nil {
		return 0, err
	}
	return r.(int64), nil
}

func (p parkBank) GiveBack(context.Context, int64) error {
	_, err := p.run(func() (any, error) { p.h.d.giveBack(); return nil, nil })
	return err
}

func (parkBank) ReleaseDead(context.Context, time.Duration) (int64, error) { return 0, nil } // others never die here

// sigClock is the fake clock whose timers say when a waiting request has reached its select: C() is evaluated
// each time money() is about to block, so the test knows the request is parked.
type sigClock struct {
	*clock.Fake
	sig chan struct{}
}

type sigTimer struct {
	clock.Timer
	sig chan struct{}
}

func (c sigClock) NewTimer(d time.Duration) clock.Timer { return sigTimer{c.Fake.NewTimer(d), c.sig} }

func (t sigTimer) C() <-chan time.Time {
	t.sig <- struct{}{}
	return t.Timer.C()
}

const (
	ilAccount = 1
	ilStart   = 6 // µ$ in the account
	ilBlock   = 2 // the least a grant asks
)

// ilWorst is each request's worst case; it settles at one less (so one request costs nothing).
var ilWorst = [...]int64{2, 3, 1}

type req struct {
	state  int // 0 not sent, 1 waiting for money, 2 holding a ticket, 3 over
	ticket *Ticket
	cost   int64 // what it was charged, once settled
	cancel context.CancelFunc
	done   chan struct{}
	err    *protocol.Error // the waiter's answer when refused
}

// world is one history being replayed.
type world struct {
	t        *testing.T
	h        []int
	from     string // the start
	d        db
	clk      sigClock
	b        *Budget
	parked   chan *call
	cur      *call // the statement the loop is in, nil when between statements
	stepping bool
	stepDone chan struct{}
	reqs     [len(ilWorst)]req
	waiter   int           // the request waiting for money, -1: none (one at a time keeps the order exact)
	wl       *wallet       // the wallet the waiter waits on
	asked    chan struct{} // its asked channel when the waiter parked
	// what happened, for the caps and the bounded rule
	failures, others, clocks, deaths, beats int
	exposure                                int64
}

func (w *world) fatal(f string, a ...any) {
	w.t.Helper()
	w.t.Fatalf("start %s, history %v (moves: r*4+0 take, 1 wait, 2 cancel, 3 settle; 100 grants, 101 flush, 102 wanted, 103 idle, 104 beat; 110 commit, 111 fail, 112 deliver, 113 lose, 114 ok; 120 other takes, 121 others give back, 122 other wants; 130 declared dead, 131 +31 s): "+f, append([]any{w.from, w.h}, a...)...)
}

// starts are the states a history begins in, set as the loop would have left them, so that the depth is spent
// on what follows: nothing held; a block held; a block held while the rest is with another process that asked
// for money (Wanted); a block held by a process about to be declared dead.
var starts = []string{"empty", "held", "wanted", "dying"}

func (w *world) start(name string) {
	w.from = name
	if name == "empty" {
		return
	}
	now := w.clk.Now()
	w.d.alive, w.d.beatAt = true, now
	w.d.mine, w.d.held = 4, 4
	w.d.seq, w.d.leaseAt = 1, 1
	if name == "wanted" {
		w.d.others, w.d.held = 2, 6
		w.d.seq, w.d.wanted = 2, 2
	}
	wl := w.b.wallet(ilAccount)
	wl.lease, wl.granted, wl.used = 4, 4, now
	if name == "dying" {
		w.clk.Advance(61 * time.Second) // the last beat was a minute ago: others may declare it dead, and it is stale
		w.clocks = 2
	}
}

func newWorld(t *testing.T, h []int) *world {
	w := &world{t: t, h: h, parked: make(chan *call), waiter: -1}
	w.d = db{balance: ilStart, entries: map[string]int64{}}
	w.clk = sigClock{clock.NewFake(t0), make(chan struct{}, 16)}
	w.b = New(Options{Bank: parkBank{w}, Clock: w.clk, Block: ilBlock, Wait: 2 * time.Second})
	w.b.SetPrices(map[string]Price{"m": {Output: 1_000_000, MaxOutput: 10}})
	return w
}

func (w *world) reqOf(r int) Request {
	return Request{ID: "r" + strconv.Itoa(r), Who: who(1, ilAccount, reqctx.Limits{}), Model: "m", MaxTokens: ilWorst[r]}
}

func (w *world) drainSig() {
	for {
		select {
		case <-w.clk.sig:
		default:
			return
		}
	}
}

const stuck = 5 * time.Second

// awaitWaiter waits until a woken waiting request has parked again or returned.
func (w *world) awaitWaiter(woken bool) {
	if w.waiter < 0 {
		return
	}
	r := &w.reqs[w.waiter]
	if !woken {
		w.wl.mu.Lock()
		woken = w.wl.asked != w.asked
		w.wl.mu.Unlock()
		if !woken {
			return
		}
	}
	select {
	case <-w.clk.sig:
		// parked again (or for the first time): on the wallet it now waits on, which is the current one
		w.b.wmu.RLock()
		w.wl = w.b.wallets[ilAccount]
		w.b.wmu.RUnlock()
		w.wl.mu.Lock()
		w.asked = w.wl.asked
		w.wl.mu.Unlock()
	case <-r.done:
		i := w.waiter
		w.waiter = -1
		w.took(i, r.ticket, r.err)
	case <-time.After(stuck):
		w.fatal("a waiting request neither parked nor returned")
	}
}

// awaitLoop waits until the loop is inside its next statement or has finished its step.
func (w *world) awaitLoop() {
	select {
	case c := <-w.parked:
		w.cur = c
	case <-w.stepDone:
		w.cur, w.stepping = nil, false
	case <-time.After(stuck):
		w.fatal("the loop neither reached a statement nor finished")
	}
	w.awaitWaiter(false)
}

func (w *world) step(f func(context.Context)) {
	w.stepping = true
	w.stepDone = make(chan struct{})
	done := w.stepDone
	go func() {
		f(context.Background())
		close(done)
	}()
	w.awaitLoop()
}

func (w *world) deliver(err error) {
	c := w.cur
	if err != nil {
		c.res, c.err = nil, err
	}
	w.cur = nil
	close(c.resume)
	w.awaitLoop()
}

// open is what the open requests may still cost; unflushed is what settled requests cost that the database has
// not written yet.
func (w *world) open() (open, unflushed int64) {
	for i := range w.reqs {
		r := &w.reqs[i]
		switch {
		case r.state == 2:
			open += ilWorst[i]
		case r.state == 3 && r.cost > 0:
			if _, ok := w.d.entries["r"+strconv.Itoa(i)]; !ok {
				unflushed += r.cost
			}
		}
	}
	return
}

func (w *world) check() {
	open, unflushed := w.open()
	if w.deaths == 0 && w.d.alive && open+unflushed > w.d.mine {
		w.fatal("overspend: open %d + unflushed %d > lease %d in the database", open, unflushed, w.d.mine)
	}
	// R-c: unless it has stopped spending (stale), memory never believes it holds more than the database says.
	// Charges the database wrote whose reply has not arrived are still in pending and already off its lease.
	if w.clk.Since(*w.b.lastOK.Load()) <= w.b.o.StaleAfter {
		if wl := w.b.find(ilAccount); wl != nil {
			wl.mu.Lock()
			lease, pending := wl.lease, wl.pending
			wl.mu.Unlock()
			if written := pending - unflushed; lease-written > w.d.mine {
				w.fatal("memory holds %d (lease %d, %d written, reply not seen) but the database %d", lease-written, lease, written, w.d.mine)
			}
		}
	}
	if w.d.free() < -w.exposure {
		w.fatal("free money %d below -%d (what was open when the process was declared dead)", w.d.free(), w.exposure)
	}
	for id, amount := range w.d.entries {
		i, _ := strconv.Atoi(id[1:])
		if w.reqs[i].state != 3 || amount != w.reqs[i].cost {
			w.fatal("charge %s of %d does not match the request (state %d, cost %d)", id, amount, w.reqs[i].state, w.reqs[i].cost)
		}
	}
}

// Moves.
const (
	mTake    = iota // r*4+: send without waiting
	mWait           // send and wait for money
	mCancel         // the waiting client goes away
	mSettle         // the request ends, costing one less than its worst case
	mGrants  = 100  // loop steps
	mFlush   = 101
	mWanted  = 102
	mIdle    = 103
	mBeat    = 104
	mCommit  = 110 // the statement takes effect in the database
	mFail    = 111 // the statement fails before taking effect
	mDeliver = 112 // its reply reaches the loop
	mLose    = 113 // it took effect but the reply is lost (a timeout)
	mOK      = 114 // it takes effect and its reply arrives (mCommit then mDeliver, one move shorter)
	mOther   = 120 // another process takes all the free money
	mBack    = 121 // other processes give back everything
	mWant    = 122 // another process found no free money (marks the account wanted)
	mDeath   = 130 // other processes declare this one dead (after a minute without a beat)
	mClock   = 131 // 31 s pass
)

// moves lists what may happen next, without no-ops.
func (w *world) moves() []int {
	var ms []int
	for i := range w.reqs {
		switch w.reqs[i].state {
		case 0:
			ms = append(ms, i*4+mTake)
			if w.waiter < 0 {
				ms = append(ms, i*4+mWait)
			}
		case 1:
			ms = append(ms, i*4+mCancel)
		case 2:
			ms = append(ms, i*4+mSettle)
		}
	}
	switch {
	case w.cur != nil && !w.cur.committed:
		ms = append(ms, mOK, mCommit)
		if w.failures < maxFailures {
			ms = append(ms, mFail)
		}
	case w.cur != nil:
		ms = append(ms, mDeliver)
		if w.failures < maxFailures {
			ms = append(ms, mLose)
		}
	case !w.stepping:
		if w.wantsGrant() {
			ms = append(ms, mGrants)
		}
		w.b.qmu.Lock()
		if len(w.b.entries) > 0 {
			ms = append(ms, mFlush)
		}
		w.b.qmu.Unlock()
		if len(w.d.wantedList()) > 0 {
			ms = append(ms, mWanted)
		}
		if w.idle() {
			ms = append(ms, mIdle)
		}
		if w.beats < 2 {
			ms = append(ms, mBeat)
		}
		if w.clocks < 2 {
			ms = append(ms, mClock)
		}
	}
	if w.others < 2 {
		if w.d.free() > 0 {
			ms = append(ms, mOther)
		}
		if w.d.others > 0 {
			ms = append(ms, mBack)
		}
		if w.d.free() == 0 && w.d.mine > 0 {
			ms = append(ms, mWant)
		}
	}
	if w.deaths == 0 && w.d.alive && w.clk.Since(w.d.beatAt) >= time.Minute {
		ms = append(ms, mDeath)
	}
	return ms
}

func (w *world) wantsGrant() bool {
	for _, wl := range w.b.list() {
		wl.mu.Lock()
		yes := wl.need > 0 || wl.lowLocked()
		wl.mu.Unlock()
		if yes {
			return true
		}
	}
	return false
}

func (w *world) idle() bool {
	now := w.clk.Now()
	for _, wl := range w.b.list() {
		wl.mu.Lock()
		yes := now.Sub(wl.used) >= idleAfter && wl.reserved == 0 && wl.pending == 0 && wl.need == 0
		wl.mu.Unlock()
		if yes {
			return true
		}
	}
	return false
}

var maxFailures = 1

func (w *world) play(m int) {
	if m < mGrants {
		w.request(m/4, m%4)
		return
	}
	switch m {
	case mGrants:
		w.step(func(ctx context.Context) { w.b.grants(ctx, true) })
	case mFlush:
		w.step(w.b.flush)
	case mWanted:
		w.step(w.b.giveBackWanted)
	case mIdle:
		w.step(w.b.giveBackIdle)
	case mBeat:
		w.beats++
		w.step(w.b.beat)
	case mCommit:
		w.cur.res, w.cur.err = w.cur.do()
		w.cur.committed = true
	case mFail:
		w.failures++
		w.deliver(errLost)
	case mDeliver:
		w.deliver(nil)
	case mOK:
		w.cur.res, w.cur.err = w.cur.do()
		w.cur.committed = true
		w.deliver(nil)
	case mLose:
		w.failures++
		w.deliver(errLost)
	case mOther:
		w.others++
		f := w.d.free()
		w.d.others += f
		w.d.held += f
	case mBack:
		w.others++
		w.d.held -= w.d.others
		w.d.others = 0
	case mWant:
		w.others++
		w.d.seq++
		w.d.wanted = w.d.seq
	case mDeath:
		w.deaths++
		open, unflushed := w.open()
		w.exposure += open + unflushed
		w.d.held -= w.d.mine
		w.d.mine, w.d.alive = 0, false
	case mClock:
		w.clocks++
		w.clk.Advance(31 * time.Second)
		w.awaitWaiter(true) // its 2 s wait is over
	default:
		w.fatal("unknown move %d", m)
	}
}

func (w *world) request(i, m int) {
	r := &w.reqs[i]
	switch m {
	case mTake:
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // never waits: either the money is here or the answer is now
		t, e := w.b.Take(ctx, w.reqOf(i))
		w.drainSig()
		w.took(i, t, e)
	case mWait:
		ctx, cancel := context.WithCancel(context.Background())
		r.cancel, r.done = cancel, make(chan struct{})
		r.state = 1
		w.waiter = i
		go func() {
			t, e := w.b.Take(ctx, w.reqOf(i))
			r.ticket, r.err = t, e
			if e != nil {
				r.ticket = nil
			}
			close(r.done)
		}()
		w.awaitWaiter(true) // parked, or answered at once
	case mCancel:
		r.cancel()
		w.awaitWaiter(true)
		if w.waiter >= 0 {
			w.fatal("a cancelled request kept waiting")
		}
	case mSettle:
		r.ticket.Settle(protocol.Usage{CompletionTokens: ilWorst[i] - 1}, "upstream", nil)
		r.cost, r.state = ilWorst[i]-1, 3
	}
}

func (w *world) took(i int, t *Ticket, e *protocol.Error) {
	r := &w.reqs[i]
	// "no money" (402) is said only when there is none: not when PostgreSQL could not be asked (that is 503,
	// retry), and not while the free money would cover the request.
	if e != nil && e.Status == 402 && w.d.free() >= ilWorst[i] {
		w.fatal("request %d refused 402 while %d is free in the database (worst case %d)", i, w.d.free(), ilWorst[i])
	}
	if t == nil {
		r.state = 3 // refused (or gave up): costs nothing
		return
	}
	r.ticket, r.state = t, 2
}

// finish ends the history the way a gateway ends: waiting clients leave, the loop finishes its statement,
// every open request settles, and shutdown flushes and gives everything back with the database reachable.
func (w *world) finish() {
	if w.waiter >= 0 {
		w.request(w.waiter, mCancel)
	}
	ok := func() {
		for w.stepping {
			if !w.cur.committed {
				w.cur.res, w.cur.err = w.cur.do()
				w.cur.committed = true
			}
			w.deliver(nil)
		}
	}
	ok()
	for i := range w.reqs {
		if w.reqs[i].state == 2 {
			w.request(i, mSettle)
		}
	}
	w.check()
	w.step(w.b.flush)
	ok()
	if w.b.find(ilAccount) == nil && w.d.mine != 0 { // a lease no wallet knows: the next beat gives it back (BUG-64)
		w.step(w.b.beat)
		ok()
		if w.d.mine != 0 {
			w.fatal("a lease of %d that no wallet knows survived a beat", w.d.mine)
		}
	}
	w.step(func(context.Context) { w.b.shutdown() })
	ok()
	var want int64
	for i := range w.reqs {
		r := &w.reqs[i]
		got, charged := w.d.entries["r"+strconv.Itoa(i)]
		if r.cost > 0 && (!charged || got != r.cost) {
			w.fatal("request %d cost %d, charged %d (%v)", i, r.cost, got, charged)
		}
		want += r.cost
	}
	if w.d.balance != ilStart-want {
		w.fatal("balance %d, want %d", w.d.balance, ilStart-want)
	}
	if n := w.b.Pending(); n != 0 {
		w.fatal("%d charges left after shutdown", n)
	}
	if w.d.mine != 0 {
		w.fatal("the process still holds %d in the database after shutdown", w.d.mine)
	}
	for _, wl := range w.b.list() { // nothing stays stuck: what is reserved, charged or wanted ends with the requests
		wl.mu.Lock()
		reserved, pending, need := wl.reserved, wl.pending, wl.need
		wl.mu.Unlock()
		if reserved != 0 || pending != 0 || need != 0 {
			w.fatal("after shutdown the wallet keeps reserved %d, pending %d, need %d", reserved, pending, need)
		}
	}
}

func TestEveryInterleavingOfMoney(t *testing.T) {
	depth := 6 // check: about 30 s; release: TRACER_DEPTH=8, about 20 min
	if s := os.Getenv("TRACER_DEPTH"); s != "" {
		depth, _ = strconv.Atoi(s)
	}
	if testing.Short() {
		depth = 5
	}
	if raceOn {
		depth = min(depth, 4)
	}
	var histories int
	var start string
	var walk func(h []int)
	walk = func(h []int) {
		w := newWorld(t, h)
		w.start(start)
		for _, m := range h {
			w.play(m)
			w.check()
		}
		next := w.moves()
		w.finish()
		histories++
		if len(h) == depth {
			return
		}
		for _, m := range next {
			walk(append(append([]int(nil), h...), m))
		}
	}
	for _, start = range starts {
		walk(nil)
	}
	t.Logf("%d histories to depth %d", histories, depth)
	if histories < 1000 {
		t.Fatal(fmt.Sprintf("only %d histories: the moves are not being generated", histories))
	}
}
