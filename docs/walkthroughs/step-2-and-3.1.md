# Walk-through: step 2 (measuring) and step 3.1 (channels), from the real code

For the owner's walk-through and for interviews. Excerpts are from the code of 2026-11-25; "shortened" means lines were left out, names are exact. Each part: the problem,
the idea, the code, why not something else, how it is proven, what an interviewer asks.

| Part | What | Code |
|---|---|---|
| A | an honest ruler | `tools/loadgen` |
| B | one request through step 3.1 | `dispatch.Run` |
| C | how a provider spells things | `provider/profile.go`, `protocol/rewrite.go` |
| D | what a failure means | `provider/classify.go` |
| E | who can take a request | `capacity` |
| F | the order | `route` |
| G | sending without deciding | `proxy` |
| H | reload | `dispatch.Load` |
| I | how it is proven | tests |
| J | questions and answers | |
| K | one page to remember | |

---

## A. Step 2: an honest ruler

### A1. The problem: coordinated omission

A closed-loop client (N workers, each sends the next request when the last one answered) slows down exactly when the server does. If the server freezes for 1 s, ten workers record ten slow
requests, not the 100 that would have arrived. Percentiles then look fine while users suffer.

**Idea**: the arrival time is decided before the run, by a trace. Latency counts from the *planned* time, whether or not the client was able to send then.

```go
// tools/loadgen/load/run.go
plan := start.Add(r.At())
since := func() int64 { return time.Since(plan).Microseconds() }
...
res.LagUS = since()      // how late the generator itself was
resp, err := c.Do(req)
...
res.TTFTUS = first       // from plan, not from the send
```

- One goroutine per request, no worker limit: a limit would turn open loop into closed loop.
- Each goroutine writes only its own element of `results`, so there is no lock that could delay a measurement.
- The body is built 50 ms early (`Ahead`), so building it does not delay the send.

### A2. A run can declare itself invalid

If the generator was late, the numbers describe the generator. `report.Summarize`:

```go
case s.Lag.P99 > ms(o.MaxLag.Microseconds()):
    s.Why = "the load generator itself was late ..."
default:
    s.Valid = true
```

Limit: p99 send lag 10 ms. It fired for real: a run on a busy laptop VM (11 ms) was rejected, the same run on a quiet cloud VM (1.2 ms) was accepted.

### A3. Goodput, not throughput

A request is *good* when it completes **and** TTFT ≤ 2 s **and** time per token ≤ 33 ms. Failed requests have no latency, but they stay in the denominator:
dropping them would make an overloaded server look fast.

### A4. The same trace for every variant

`trace.Generate` uses three separate random streams (arrivals, shapes, identities):

```go
at, err := arrivals(s, rand.New(rand.NewPCG(s.Seed, 1)))
shapes  := rand.New(rand.NewPCG(s.Seed, 2))
who     := rand.New(rand.NewPCG(s.Seed, 3))
```

Changing the workload does not change the arrival times (`TestChangingTheSourceKeepsArrivals`). Same seed, same bytes (`TestSameSeedSameBytes`).
Bursty arrivals keep the mean exactly: 2 s at 4× and 18 s at ⅔× (0.1×4 + 0.9×⅔ = 1). A unit-rate exponential is *spent* against the current rate, which stays exact across the edge of a burst.

`experiment.sweep` rotates the order of variants, so a machine that slowly warms up does not favour one. Every run starts fresh processes. The table shows the median **and** (max − min) ÷ median:
a difference smaller than the spread is not a result.

### A5. Why a separate module with its own SSE parser

If the load generator used the gateway's parser, one parser bug would hide on both sides. `tools/loadgen/load/sse.go` is deliberately written with `bufio` and `encoding/json`.

### A6. Faults on a timetable (added with the 2026-11-25 experiments)

```json
"mock": {"profile": "paced", "backends": 2, "faults": [
  {"at_s": 10, "backend": 0, "set": {"error_rate": 1, "error_status": 503}},
  {"at_s": 20, "backend": 0, "set": {}}]}
```

Every variant meets the same failure at the same second; the number of requests each backend received is part of the result. This found BUG-27 on its first run.

### A7. Interview points of step 2

| Asked | Answer |
|---|---|
| Closed loop or open loop? | Open: users do not wait for each other. Closed loop hides the queue. |
| Why p50 *and* p99, and why not the mean? | The mean mixes two populations (most fine, few terrible). Promises are about the tail. |
| p99 of the differences or difference of the p99s? | Different things. Two runs give only the difference of p99s, and the scorecard says so. |
| How do you know the client is not the bottleneck? | Send lag; runs above 10 ms p99 are thrown away. In E2, above 2,500 streams at 30 tokens/s the *generator* is late, so those rows say nothing about the gateway. |
| Is a simulated backend convincing? | For the gateway's own cost, better than a GPU: no noise. Its model is fitted to A100 data (14 of 16 p50 values within 20%). For provider habits it was not: live calls found five habits it did not have. Those are now mock faults. |

---

## B. One request through step 3.1

```
server → parse → dispatch ─┬─ capacity.Ready     can it take one?          (state)
                           ├─ route.Apply         in which order?           (pure)
                           ├─ capacity.Reserve    take it                   (state)
                           ├─ profile.Translate   say it in their words     (pure)
                           ├─ proxy.Send          bytes out, bytes back     (I/O, no decisions)
                           ├─ profile.Classify    what did that mean?       (pure)
                           └─ lease.Success/Fail/Cancel   give it back once (state)
```

The four modules do not import each other (an architecture test enforces it). `dispatch` is the only place that knows all of them, and it is the only place with a loop:

```go
// internal/dispatch/dispatch.go, shortened
for _, i := range order {
    if sends == maxAttempts { break }                       // 3
    lease, until := ch.cap.Reserve(model, s.clock.Now())
    if lease == nil { rows[i].Until = until; continue }     // somebody else took it
    rc.OnFinish(func(*reqctx.RequestContext) { lease.Cancel() })  // panic, cancel: give it back
    body, perr := ch.Profile.Translate(rc.Req, ch.Models[model])
    if perr != nil { lease.Cancel(); last = perr; continue }
    sends++
    again, until, err := s.attempt(ctx, w, rc, ch, lease, body)
    if !again { return err }
    last = err
    rows[i].Until = until
}
return s.refuse(rows, last)
```

Three details worth explaining:

1. **The finalizer is registered before anything can fail.** "Take, then immediately register the give-back" is the only order that survives a panic.
2. **`again`, not `err`, decides the loop.** A nil error once meant both "answered" and "this place said later", and the client received an empty 200 (BUG-21). Two questions need two values.
3. **A retry is possible only until the first byte reaches the client.** After that the client holds half an answer; a second one cannot be appended. So `Failure.Started` ends the loop.

The decision (every place, why not, every attempt with its verdict and time) goes to the request log.

---

## C. How a provider spells things

### C1. A profile is data

`internal/provider/profiles/commandcode.json`:

```json
{"member": "reasoning_effort", "when": "none", "set": "off"},
{"member": "enable_thinking", "refuse": "this channel ignores it; use reasoning_effort ..."}
```

Six operations (`set`, `rename`, `clamp`, `drop`, `default`, each optionally with `when`) and `refuse`. Adding an OpenAI-compatible provider is a file, not code.

- **Unknown parameters pass unchanged** (D-52): refusing what we do not know breaks clients the day a provider adds a field.
- **Spellings known to be silently ignored are refused.** The provider answers 200 and thinks anyway; the client pays for reasoning it switched off. We found this by looking at `reasoning_tokens`, not at the status.
- **A bad profile fails at load, not on a client's request**: `parse` runs one real request through the rules and checks that the result is valid JSON.
- **A member that appears twice is refused** when a rule touches it: the provider may read the other copy than the one we changed (parser differential).
- **Strings are compared decoded** (`sameValue`): `"none"` cannot walk around the rule for `"none"`.

### C2. Translation without copying

The parser recorded the positions of every top-level member while validating. An edit is "replace bytes 1043–1049 by these". The result is a list of slices of the original body plus a few short texts:

```go
type Pieces struct { parts [][]byte; n int }
func (p Pieces) Reader() io.Reader  // every call starts at the beginning
```

- 8K tokens (32 KB): 0.26 µs and 0.5 KB, against 2.0 µs and 33 KB for a copy. **Constant in the size of the body.**
- The second attempt builds another list over the same body; the body is in memory once, however many attempts.
- `Content-Length` is exact (`body.Len()`), and `req.GetBody` lets the transport resend on a pooled connection that died.

Why not decode into a map and encode again? It loses number formats (`1.0` → `1`), key order and duplicate keys, costs 5× the time, and allocates the whole body again.

**Proof**: `FuzzEdit` and `FuzzTranslate` compare pieces with the copied body and with `encoding/json`.

---

## D. What a failure means

`Classify(Failure, now) Verdict` is a pure function: status, headers, body in; kind, scope, time out.

| Kind | Means | Rests | Without a named time |
|---|---|---|---|
| client | the request is wrong | nothing; the client is told; no retry | – |
| auth / config | our key / our model mapping | channel / model | 10 min |
| money | our account is empty | channel | ladder 30 min → 7 days |
| rate | per second, per minute, concurrency | model | 60–72 s |
| plan | a 5-hour or weekly window | channel | 15 min |
| overload | cannot answer now | model (channel when unreachable) | 30–36 s, after 3 in a row over at least 5 s without a sign of life |
| cut | broke without a word after it began | nothing | – |

Order of evidence: the profile's own rules → the status → words in the message. A 429 that says "insufficient balance" is *money*; a 429 that is back in two hours is a *plan*, whatever it is called.

**When?** Header → JSON field → words ("Resets in 2h 41m"), each bounded: an hour for short limits, eight days for windows, never the past. A hostile or broken provider cannot
close a channel for a year. Regular expressions have bounded repetition; JSON is searched four levels deep.

**Why jitter only forward?** `RetryAt + rnd·1 s`: never before the time the provider named.

**`Started` and the meaning are two questions (BUG-25).** Our keep-alive sends status 200 after 30 s, so "something was sent" does not mean "the provider began to answer". The first version returned *cut* for
anything that had started, and a 429 that arrived after keep-alive rested nothing. Now `Started` only forbids a retry; what the provider said always counts.

---

## E. Who can take a request (`capacity`)

The smallest module and the one with the most user-visible bugs. 280 lines, one lock per place.

### E1. State

```go
type place struct {
    mu       sync.Mutex
    inflight int64
    rest     time.Time // zero = not resting
    probing  bool
    fails    streak    // rests in a row
    strikes  streak    // failures in a row, resting or not
    entered  uint64    // the order in which requests were sent
    ...
}
```

A request holds two places: the whole channel and one model on it. A 401 rests the channel; a "model overloaded" rests the model only.

### E2. The life of a place

```
working ──one clear refusal, or only overloads for 5 s──► resting until T ──► one probe ──first content──► working
                                                             ▲                  │
                                                             └──── failure ─────┘
```

### E3. One probe, not a stampede

At T, a thousand waiting requests arrive together. Exactly one goes out:

```go
func (h *hold) enter(now time.Time) (until time.Time) {
    p.mu.Lock(); defer p.mu.Unlock()
    if until = p.blockedLocked(now); !until.IsZero() { return until }  // resting, or somebody is probing
    h.probe = !p.rest.IsZero()
    p.probing = p.probing || h.probe
    h.order, h.fails = p.entered, p.fails.n
    ...
}
```

The check and the taking are one critical section. Splitting them ("check, then act") is correct memory and a wrong result: the race detector is silent, and 1,000 users give several probes.

### E4. What counts as evidence (the important part)

Four rules, from asking *what does one observation really tell us?* They are derived in [concurrency.md](concurrency.md) §1.

| Rule | Broken, it was |
|---|---|
| **Out together = one observation.** A failure counts as "another one in a row" only if its request was sent *after* the previous failure was known | BUG-23: 50 requests meet an empty account at the same moment and climb the whole ladder: 7 days instead of 30 minutes. BUG-27: overlapping failures were "three in a row" |
| **Known when known, not when given back.** The first content proves the place works, although the answer takes two more minutes | BUG-26: after every rest, everybody waited for the end of the probe's whole answer |
| **Evidence is about what it observed.** A 401 of the old key says nothing about the new key | BUG-24: a request from before a reload closed the repaired channel for 10 minutes |
| **Newer does not mean later to arrive.** A success that was sent before the rest does not end it | prevented by design (`only a probe ends a rest`) |

The first rule in code:

```go
func (s *streak) add(order, entered uint64) {
    if s.n == 0 || order > s.last { s.n, s.last = s.n+1, entered }
}
```

`order` is when *this* request entered; `last` is how many had entered when the previous failure was counted. `order > last` is exactly "sent after it was known" (a happens-before relation, the idea of Lamport clocks, with one counter).

### E4b. Count or time? (the rule that needed an experiment)

The first rule was "three overloads in a row". Against a provider that fails 20% of its requests the gateway answered **0 of 16,885**; directly, 80% succeed. Fixing the overlap (above) changed nothing: still 0%. Two reasons:

1. *Failures are known sooner than successes*: an error takes 1 ms, a first content 55 ms or 2 s. In the first moments only failures are known.
2. *A count fires in proportion to traffic*: 0.2³ = 0.8% of triples, which at 200 requests/s is more than once a second.

The question was wrong. Not "how many failed in a row?" but **"how long has nothing worked?"**, which does not depend on the traffic. So: three in a row **and** the first of them known at least 5 s before, with no sign of life between.
Cost: a dead provider is noticed after 5 s instead of at once. Those requests fail in milliseconds or go to the next channel.

### E5. Why a mutex and not atomics

The first version had six atomics per place and a retry loop. Each atomic was correct; the *place* was not, because its fields must change together (rest + fails + probing). The mutex version is shorter and
faster without contention: **47 ns** against 180 ns, because it does one lock instead of eight atomic operations and a map lookup with string keys. Under contention of 8 cores on one place: 290 ns; a request takes it about three times.

Rule: one number → atomic. Fields that change together → one lock. Handing something over → channel.

### E6. Why the state belongs to the configuration

The first version kept state in a map by channel *name* and cleared it on reload. But a request that loaded the old table before the reload can reserve *after* the clear, and then bring its old 401. No epoch counter
fixes that, because the request enters in the new epoch. A name is not a configuration. Now each table entry owns a `*capacity.Channel`; an unchanged channel hands its object to the next table, a changed one gets a new one. Old
requests hold the old object. `Clear`, the map and the epoch were deleted.

---

## F. The order (`route`)

```go
type Policy func(rows []Row) []int   // pure
```

Today `Ordered`: feasible rows in the owner's order. `Apply` protects the seam: only feasible rows, each once, and a policy that panics or returns nonsense falls back to `Ordered` and is counted.
So an experiment with a policy cannot take the gateway down. GPUs would be rows with two more numbers; they are deferred (D-53).

---

## G. Sending without deciding (`proxy`)

`Sender.Send` returns `(Failure, error)`: what the upstream did, and what the client would be told. It never chooses, retries or classifies. Three mechanisms matter:

1. **One cancellation tree.** Client gone, shutdown, total time, silence, client not reading: all cancel one context that the upstream request carries. So the provider stops generating, and we stop paying.
2. **One timer per stream, no goroutine.** `phaseTimer` moves header → first content → idle; `Reset` per event only moves a deadline in the runtime's heap.
3. **Keep-alive.** Cloudflare cuts a connection that is silent for 100 s. After 30 s: an SSE comment, or for JSON a space (leading whitespace is legal JSON). A mutex makes `stop()` a barrier: after it only the relay writes.

Forwarding: every event is written and flushed as received (latency first). We parse only what we need: usage, finish reason, error, "is there content".

---

## H. Reload without stopping

`SIGHUP` → read the file → build a new immutable table → `atomic.Pointer.Store`. A failure changes nothing. A request keeps the table it started with from beginning to end. Unchanged channels keep connections
and state. Readers take no lock: one pointer load per request.

Why not a read-write lock? A reader would hold it for the length of a stream (minutes), and a writer would wait, and then new readers behind the writer.

---

## I. How it is proven

| Kind | Where | What it shows |
|---|---|---|
| every sequence | `TestEveryFailureSequence` | 8³ = 512 sequences of outcomes: at most 3 sends, none after the client received anything, every lease back |
| **every interleaving** | `TestEveryInterleaving` | 1.5 million orders of three requests, a reload and the clock against rules written without looking at the code: one probe, rests only lengthen, only a probe ends one, never stuck, the number of failures = the longest chain of failures that knew of each other |
| user races | `TestUsersAtTheResetInstant`, `TestUsersDuringReloadsAndFailures`, `TestChaosLeavesNothing` | real servers, hundreds of users |
| mutations | ten deliberate damages to `capacity`, `scripts/mutate.sh` | all ten caught |
| experiments with pass marks | `flaky`, `limit`, `failover`, `overload`, `burst` | the rules hold at realistic rates and delays |
| every byte | `TestLiveStreamsCutAtEveryByte` | recorded provider streams cut everywhere |
| fuzz | 9 targets | parser, editor, classifier, profiles |
| real binaries | `make e2e` | limit and reset, provider habits, BUG-26 |
| real provider | `make live` | effects, not statuses |

Why *every interleaving* works here: with one lock per place, every concurrent run equals *some* order of the operations (linearizability). So a single-threaded search over orders covers the concurrent behaviour of the place;
the race detector covers the claim that the lock is really held.

---

## J. Questions and answers

| Question | Answer |
|---|---|
| Walk me through a request. | §B, one minute. |
| Why retry only before the first byte? | The client already holds part of an answer; a second model run is different text. |
| What if the provider charged for the failed attempt? | It may have, for input. Attempts are in the log; the second ledger (step 4.3) counts our cost per attempt. Three attempts bound it. |
| Circuit breaker? | This is one with two differences: the provider's own time beats ours, and "half open" lets exactly one through and opens at its first content. |
| Why three failures, not a rate? | One dead pooled connection must not close the only channel (BUG-22); a count fires in proportion to traffic (BUG-27). So both: three that knew of each other, over 5 s without a sign of life. No settings. |
| A 20% failing provider then never rests? | Right: at 80% it is better than nothing, and the next channel takes the failed ones. Measured in the `flaky` experiment. |
| Where could this be wrong? | A provider that hangs: three in a row need three header timeouts, 45 s, during which each request waits 15 s before the next channel. Known, accepted while there is one channel. |
| Two gateway instances? | Each learns alone: one probe per instance, rests not shared. Harmless (a few extra refused requests). Balances are different and need a shared store (step 4). |
| Mutex contention? | 47 ns alone, 290 ns with eight cores on one channel; 2,000 requests/s use 0.2% of a core. |
| Why no Redis here? | It would add a round trip to learn what one process already knows. |
| Data race or race condition? | A data race is about memory (the detector sees it). BUG-23, 24, 26, 27 had no data race at all: each access was synchronised, and the *meaning* was wrong. |
| How did you find them? | Reading the code with one question, "what does this observation prove, and when was it known?", then a failing test for each. BUG-27 came from an experiment, and so did the proof that my first fix was not enough. |
| What is missing? | Windows of our own, shared state between instances, resting state in `/metrics`, client keys. |

---

## K. One page to remember

1. Measure open loop, from the planned time; let a run call itself invalid.
2. Four modules, two pure, one state, one I/O; one place joins them.
3. Never copy the body: positions, then pieces.
4. A failure is *kind + scope + time*. Sent bytes forbid a retry; they do not change the meaning.
5. Evidence: out together is one; known when known; about what it observed; only a probe ends a rest.
6. State belongs to a configuration, not to a name.
7. Fields that change together: one lock. Then every concurrent history is some order, and orders can be enumerated.
