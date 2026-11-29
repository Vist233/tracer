// Package budget decides whether a request may go and whether it can pay, in memory, and settles it once
// (D-58, D-62). Limits and money are one admission: Take takes every budget or
// none and returns a ticket; the ticket's Settle gives back what was not used and queues the charge. Stores are
// touched only in the background (the sync loop, for money in PostgreSQL) and, when configured, by limits that
// take blocks from a shared source (Redis). The rules that answer every failure are R-a to R-f of §14.1.
package budget

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Vist233/tracer/internal/clock"
	"github.com/Vist233/tracer/internal/protocol"
	"github.com/Vist233/tracer/internal/reqctx"
	"github.com/Vist233/tracer/internal/telemetry"
)

// Price is one model's price in micro-dollars per million tokens; MaxOutput is the most it can write, the
// worst case of a request that names no smaller max_tokens. A model with no price is free (D-59).
type Price struct {
	Input, Cached, Output int64
	MaxOutput             int64
}

// Options configure a Budget. Zero values take the defaults.
type Options struct {
	Bank   Bank   // where money is; nil: no money (every model free)
	Shared Shared // where limits are shared; nil: each gateway counts its own
	Clock  clock.Clock
	Reg    *telemetry.Registry

	Block      int64         // the least asked per grant, in micro-dollars; default 100,000 ($0.1, D-64)
	Wait       time.Duration // how long a request waits for money the loop is asking for; default 2 s
	StaleAfter time.Duration // no money is spent when the last successful beat is older; default 30 s
	SharedDown time.Duration // after a failed shared call, count here for this long; default 1 s
	// The deadlines the gateway enforces per attempt, and the attempts per request; a concurrency slot ends when
	// its request must have ended (R-b, BUG-61).
	StreamTotal, NonStreamTotal time.Duration
	Attempts                    int
}

// Budget is safe for concurrent use.
type Budget struct {
	o      Options
	prices atomic.Pointer[map[string]Price]

	wmu     sync.RWMutex
	wallets map[int64]*wallet

	lmu      sync.Mutex
	limiters map[string]*limiter
	slots    map[string]int64 // open requests per concurrency limit, when counted here

	qmu      sync.Mutex
	entries  []Entry
	attempts []Attempt
	releases []slot // shared slots whose release failed: retried by the loop

	lastOK     atomic.Pointer[time.Time] // the last successful beat or grant
	sharedDown atomic.Pointer[time.Time] // count limits here until then
	kick       chan struct{}
	m          metrics
}

type metrics struct {
	refusedLimit, refusedMoney, waitMoney, stale, sharedFallback, flushFail, grantFail, releaseFail *telemetry.Counter
}

// New returns a Budget. Run its loop with Run when it has a Bank.
func New(o Options) *Budget {
	if o.Block <= 0 {
		o.Block = 100_000
	}
	if o.Wait <= 0 {
		o.Wait = 2 * time.Second
	}
	if o.StaleAfter <= 0 {
		o.StaleAfter = 30 * time.Second
	}
	if o.SharedDown <= 0 {
		o.SharedDown = time.Second
	}
	if o.StreamTotal <= 0 {
		o.StreamTotal = 30 * time.Minute
	}
	if o.NonStreamTotal <= 0 {
		o.NonStreamTotal = 10 * time.Minute
	}
	if o.Attempts <= 0 {
		o.Attempts = 3
	}
	if o.Clock == nil {
		o.Clock = clock.Real{}
	}
	if o.Reg == nil {
		o.Reg = telemetry.NewRegistry()
	}
	b := &Budget{o: o, wallets: map[int64]*wallet{}, limiters: map[string]*limiter{}, slots: map[string]int64{}, kick: make(chan struct{}, 1)}
	r := o.Reg
	b.m = metrics{
		refusedLimit:   r.Counter("tracer_budget_refused_limit_total", "Requests refused by a key's limit."),
		refusedMoney:   r.Counter("tracer_budget_refused_money_total", "Requests refused for lack of money."),
		waitMoney:      r.Counter("tracer_budget_wait_money_total", "Requests asked to retry because money was held by another process."),
		stale:          r.Counter("tracer_budget_stale_total", "Paid requests refused because PostgreSQL was not reached for too long."),
		sharedFallback: r.Counter("tracer_budget_shared_fallback_total", "Limit decisions counted here because the shared store failed."),
		flushFail:      r.Counter("tracer_budget_flush_failures_total", "Flushes of charges that failed; they are retried."),
		grantFail:      r.Counter("tracer_budget_grant_failures_total", "Grants that failed."),
		releaseFail:    r.Counter("tracer_budget_slot_release_failures_total", "Shared slot releases that failed; retried, else they end at their deadline."),
	}
	now := o.Clock.Now()
	b.lastOK.Store(&now)
	b.sharedDown.Store(&time.Time{})
	return b
}

// UseBank sets where money is, before Run and before the first request (the store is opened after the budget,
// because loading its snapshot sets the prices).
func (b *Budget) UseBank(k Bank) { b.o.Bank = k }

// UseShared sets where limits are shared (Redis), before the first request.
func (b *Budget) UseShared(sh Shared) { b.o.Shared = sh }

// SetPrices replaces the price table (from a snapshot). A request keeps the price it was admitted with.
func (b *Budget) SetPrices(p map[string]Price) { b.prices.Store(&p) }

func (b *Budget) price(model string) (Price, bool) {
	if p := b.prices.Load(); p != nil {
		pr, ok := (*p)[model]
		return pr, ok
	}
	return Price{}, false
}

// Request is what Take needs to know.
type Request struct {
	ID        string
	Who       *reqctx.Principal
	Model     string
	InTokens  int64 // estimated, high
	MaxTokens int64 // what the client asked; 0: none
	Stream    bool
}

// Ticket is one admitted request: what it took, from where, at what price. It is decided once (R-f).
type Ticket struct {
	Cap     int64 // the output tokens the worst case assumed (a priced model's cap); 0: none
	b       *Budget
	req     Request
	price   Price
	priced  bool
	tokens  int64 // tokens reserved in every tpm limit
	taken   []taken
	slots   []slot
	wallet  *wallet
	worst   int64 // micro-dollars reserved
	settled atomic.Bool
}

type taken struct {
	l          *limiter
	n          int64
	fromShared bool
	tpm        bool
}

type slot struct {
	name   string
	shared bool
	id     string
}

// Take admits a request: every limit and the money, or nothing. The error is the answer for the client.
func (b *Budget) Take(ctx context.Context, r Request) (*Ticket, *protocol.Error) {
	t := &Ticket{b: b, req: r}
	t.price, t.priced = b.price(r.Model)
	out := r.MaxTokens
	if t.priced && t.price.MaxOutput > 0 && (out == 0 || out > t.price.MaxOutput) {
		out = t.price.MaxOutput
	}
	t.tokens = r.InTokens + min(out, math.MaxInt64-r.InTokens) // saturated: max_tokens may be any int64 (BUG-83)
	if t.priced && out > 0 && out != r.MaxTokens {
		t.Cap = out // sent upstream as max_tokens, so the reservation is a bound (BUG-54)
	}
	if r.Who != nil {
		key := r.Who.Limits
		model := key.Models[r.Model]
		for _, lim := range []struct {
			l      reqctx.Limits
			prefix string
		}{{key, "k" + strconv.FormatInt(r.Who.KeyID, 10)}, {model, "k" + strconv.FormatInt(r.Who.KeyID, 10) + "/" + r.Model}} {
			if e := t.limit(ctx, lim.prefix, lim.l); e != nil {
				t.undo()
				return nil, e
			}
		}
	}
	if e := t.money(ctx); e != nil {
		t.undo()
		return nil, e
	}
	return t, nil
}

// limit takes one set of limits: requests, tokens and a slot.
func (t *Ticket) limit(ctx context.Context, prefix string, l reqctx.Limits) *protocol.Error {
	if l.TPM > 0 && t.tokens > l.TPM {
		return &protocol.Error{Status: http.StatusBadRequest, Code: protocol.CodeInvalidRequest, Param: "max_tokens",
			Message: fmt.Sprintf("this request may need %d tokens (input and max_tokens), more than the key's %d per minute; lower max_tokens", t.tokens, l.TPM)}
	}
	for _, c := range []struct {
		kind  string
		limit int64
		n     int64
	}{{"rpm", l.RPM, 1}, {"tpm", l.TPM, t.tokens}} {
		if c.limit <= 0 {
			continue
		}
		lim := t.b.limiter(prefix+"/"+c.kind+"/"+strconv.FormatInt(c.limit, 10), c.limit)
		ok, fromShared, wait, err := lim.take(ctx, c.n, t.b.o.Clock.Now(), t.b.shared())
		if err != nil {
			t.b.sharedFailed()
		}
		if !ok {
			t.b.m.refusedLimit.Inc()
			return rateLimited(c.kind, wait)
		}
		t.taken = append(t.taken, taken{l: lim, n: c.n, fromShared: fromShared, tpm: c.kind == "tpm"})
	}
	if l.Concurrency > 0 {
		s := slot{name: prefix + "/open/" + strconv.FormatInt(l.Concurrency, 10), id: t.req.ID}
		if !t.b.acquire(ctx, &s, l.Concurrency, t.deadline()) {
			t.b.m.refusedLimit.Inc()
			return rateLimited("concurrency", time.Second)
		}
		t.slots = append(t.slots, s)
	}
	return nil
}

func rateLimited(kind string, wait time.Duration) *protocol.Error {
	return &protocol.Error{Status: http.StatusTooManyRequests, Code: protocol.CodeRateLimited,
		Message: "the key's " + kind + " limit is reached", RetryAfter: int(min(max(wait.Seconds()+0.999, 1), 3600))}
}

func (t *Ticket) deadline() time.Duration {
	d := t.b.o.NonStreamTotal
	if t.req.Stream {
		d = t.b.o.StreamTotal
	}
	return d*time.Duration(t.b.o.Attempts) + time.Minute // every attempt, and the settle after it
}

// money reserves the worst case from the account's wallet, asking the loop for a block if needed and waiting
// for it at most Options.Wait.
func (t *Ticket) money(ctx context.Context) *protocol.Error {
	if !t.priced || t.b.o.Bank == nil || t.req.Who == nil {
		return nil // free (D-59), or a gateway without money
	}
	worst := cost(t.price, t.req.InTokens, 0, t.tokens-t.req.InTokens)
	if worst == 0 {
		return nil
	}
	b := t.b
	if b.o.Clock.Since(*b.lastOK.Load()) > b.o.StaleAfter {
		b.m.stale.Inc() // R-b, R-d: PostgreSQL unreachable, the leases may already be somebody else's
		return &protocol.Error{Status: http.StatusServiceUnavailable, Code: protocol.CodeOverloaded, Message: "billing is unavailable right now", RetryAfter: 5}
	}
	// Wait for the loop until Options.Wait is over. Requests waiting together add their needs, so one grant
	// serves them all; while grants still bring money, a request that lost the race waits for the next one.
	// "No money" (402) is said only when a grant found too little free money.
	timer := b.o.Clock.NewTimer(b.o.Wait)
	defer timer.Stop()
	for {
		w := b.wallet(t.req.Who.AccountID)
		w.mu.Lock()
		if w.gone {
			w.mu.Unlock()
			continue
		}
		if w.tryLocked(worst, b.o.Clock.Now()) {
			low := w.lowLocked()
			w.mu.Unlock()
			if low {
				b.wake()
			}
			t.wallet, t.worst = w, worst
			return nil
		}
		if b.o.Clock.Now().Before(w.empty) { // a grant just found nothing free: do not ask PostgreSQL per request (BUG-69)
			elsewhere := w.elsewhere
			w.mu.Unlock()
			if elsewhere > 0 {
				return b.retryMoney()
			}
			return b.noMoney(worst)
		}
		w.need += worst
		asked := w.asked
		w.mu.Unlock()
		b.wake()
		expired := false
		select {
		case <-asked:
		case <-timer.C():
			expired = true
		case <-ctx.Done():
			expired = true
		}
		w.mu.Lock()
		if expired && w.asked == asked { // gave up before the loop asked: take the need back (BUG-52)
			w.need = max(w.need-worst, 0)
		}
		if !w.gone && w.tryLocked(worst, b.o.Clock.Now()) {
			w.mu.Unlock()
			t.wallet, t.worst = w, worst
			return nil
		}
		elsewhere, failed, more := w.elsewhere, w.failed, w.granted > 0
		w.mu.Unlock()
		switch {
		case failed:
			b.m.stale.Inc()
			return &protocol.Error{Status: http.StatusServiceUnavailable, Code: protocol.CodeOverloaded, Message: "billing is unavailable right now", RetryAfter: 5}
		case !expired && more:
			continue // the last grant brought money, just not enough for everybody: wait for the next one
		case elsewhere > 0 || expired:
			return b.retryMoney()
		}
		return b.noMoney(worst)
	}
}

func (b *Budget) retryMoney() *protocol.Error {
	b.m.waitMoney.Inc()
	return &protocol.Error{Status: http.StatusServiceUnavailable, Code: protocol.CodeOverloaded, Message: "the account's money is in use; retry", RetryAfter: 1}
}

func (b *Budget) noMoney(worst int64) *protocol.Error {
	b.m.refusedMoney.Inc()
	return &protocol.Error{Status: http.StatusPaymentRequired, Code: protocol.CodeInsufficientBalance, Param: "max_tokens",
		Message: fmt.Sprintf("the balance does not cover this request's worst case (%d micro-dollars); add money or lower max_tokens", worst)}
}

// undo gives back everything a refused Take had already taken.
func (t *Ticket) undo() {
	now := t.b.o.Clock.Now()
	for _, k := range t.taken {
		k.l.give(k.n, k.fromShared, now)
	}
	t.taken = nil
	t.b.releaseAll(t.slots)
	t.slots = nil
}

// Settle ends the request once, with what it really used: unused tokens go back, the slot is released, the
// wallet no longer reserves the worst case and the charge waits for the flush (R-a: keyed by the request id).
// attempts are the sends, for the ledger; the usage belongs to the last one.
//
// credit is prompt tokens billed as cached beyond u.CachedTokens: a cache miss the gateway caused (D-70). The
// ledger keeps both counts; the attempts keep what the provider reported.
func (t *Ticket) Settle(u protocol.Usage, source string, attempts []reqctx.Attempt, credit int64) {
	if t == nil || !t.settled.CompareAndSwap(false, true) {
		return
	}
	b := t.b
	now := b.o.Clock.Now()
	in, cached, out := clampTokens(u.PromptTokens), clampTokens(u.CachedTokens), clampTokens(u.CompletionTokens)
	if source == "" {
		in, cached, out = 0, 0, 0
	}
	for _, k := range t.taken {
		if k.tpm { // looked up again: a long request may outlive its limiter's prune (BUG-82)
			b.limiter(k.l.name, k.l.limit).give(k.n-(in+out), k.fromShared, now) // a negative give is a debt
		}
	}
	b.releaseAll(t.slots)
	if t.wallet == nil {
		return
	}
	billed := min(cached+clampTokens(credit), in)
	c := cost(t.price, in, billed, out)
	t.wallet.settle(t.worst, c)
	if c == 0 {
		return
	}
	d := map[string]any{"model": t.req.Model, "input": in, "cached": cached, "output": out, "source": source}
	if billed > min(cached, in) {
		d["billed_cached"] = billed // the rest of the cache was lost by the gateway, not by the client
	}
	detail, _ := json.Marshal(d)
	b.qmu.Lock()
	b.entries = append(b.entries, Entry{RequestID: t.req.ID, AccountID: t.req.Who.AccountID, Amount: -c, Detail: detail})
	for i, a := range attempts {
		at := Attempt{RequestID: t.req.ID, N: i + 1, Channel: a.Channel}
		if i == len(attempts)-1 {
			at.Input, at.Cached, at.Output, at.Cost = in, cached, out, c
		}
		b.attempts = append(b.attempts, at)
	}
	b.qmu.Unlock()
}

// maxTokens bounds every token count from outside, so prices × tokens cannot overflow (prices are at most
// 1e10 micro-dollars per million, checked by store.AddPrice, BUG-84).
const maxTokens = 10_000_000

func clampTokens(n int64) int64 { return min(max(n, 0), maxTokens) }

// cost is what tokens cost in micro-dollars, rounded up once per request.
func cost(p Price, in, cached, out int64) int64 {
	in, cached, out = clampTokens(in), clampTokens(cached), clampTokens(out)
	cached = min(cached, in)
	total := (in-cached)*p.Input + cached*p.Cached + out*p.Output
	return (total + 999_999) / 1_000_000
}

// wallet returns the account's wallet, creating it.
func (b *Budget) wallet(account int64) *wallet {
	b.wmu.RLock()
	w := b.wallets[account]
	b.wmu.RUnlock()
	if w != nil {
		return w
	}
	b.wmu.Lock()
	defer b.wmu.Unlock()
	if w = b.wallets[account]; w == nil {
		w = newWallet(account)
		b.wallets[account] = w
	}
	return w
}

func (b *Budget) limiter(name string, limit int64) *limiter {
	b.lmu.Lock()
	defer b.lmu.Unlock()
	l := b.limiters[name]
	if l == nil {
		l = &limiter{name: name, limit: limit, local: newBucket(limit, limitPer, b.o.Clock.Now())}
		b.limiters[name] = l
	}
	return l
}

// shared is the shared source, or nil while it is down or not configured (then limits count here).
func (b *Budget) shared() Shared {
	if b.o.Shared == nil || b.o.Clock.Now().Before(*b.sharedDown.Load()) {
		return nil
	}
	return b.o.Shared
}

func (b *Budget) sharedFailed() {
	b.m.sharedFallback.Inc()
	until := b.o.Clock.Now().Add(b.o.SharedDown)
	b.sharedDown.Store(&until)
}

// sharedTimeout bounds one call to the shared source on the request path.
const sharedTimeout = 50 * time.Millisecond

// acquire takes a concurrency slot, shared (Redis, idempotent by request id) or here.
func (b *Budget) acquire(ctx context.Context, s *slot, limit int64, ttl time.Duration) bool {
	if sh := b.shared(); sh != nil {
		cctx, cancel := context.WithTimeout(ctx, sharedTimeout)
		ok, err := sh.Acquire(cctx, s.name, s.id, limit, ttl)
		cancel()
		if err == nil {
			s.shared = true
			return ok
		}
		b.sharedFailed() // R-d: count here; the acquire may have happened, so release it by id (BUG-50)
		b.qmu.Lock()
		b.releases = append(b.releases, slot{name: s.name, shared: true, id: s.id})
		b.qmu.Unlock()
	}
	b.lmu.Lock()
	defer b.lmu.Unlock()
	if b.slots[s.name] >= limit {
		return false
	}
	b.slots[s.name]++
	return true
}

func (b *Budget) releaseAll(ss []slot) {
	for _, s := range ss {
		if !s.shared {
			b.lmu.Lock()
			if b.slots[s.name]--; b.slots[s.name] <= 0 {
				delete(b.slots, s.name)
			}
			b.lmu.Unlock()
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), sharedTimeout)
		err := b.o.Shared.Release(ctx, s.name, s.id)
		cancel()
		if err != nil {
			b.m.releaseFail.Inc()
			b.qmu.Lock()
			b.releases = append(b.releases, s)
			b.qmu.Unlock()
		}
	}
}

// wake asks the loop to look at wallets now.
func (b *Budget) wake() {
	select {
	case b.kick <- struct{}{}:
	default:
	}
}
