# Walk-through: concurrency, every shared spot and why its tool fits

Goroutines are scheduled by the Go runtime; channels are one communication tool among several. The
rule of thumb (Go wiki): channels to pass ownership of data, wake waiters or return async results;
mutexes or atomics to protect shared state. A channel used as a counter costs tens to hundreds of
nanoseconds per operation through the scheduler; an atomic costs a few.

## The tools

| Tool | Fits |
|---|---|
| no sharing (data owned by one goroutine) | the best option whenever possible |
| atomic / compare-and-swap | one number: counters, flags, bounded quotas |
| mutex / read-write mutex | several fields changed together; a barrier ("after stop, nobody writes") |
| channel | handing data to another goroutine, waking a waiter, an async result |
| context (a closed channel underneath) | stopping a whole chain of work; deadlines |
| sync.Pool | reusable buffers |
| atomic.Pointer snapshot | read-mostly state replaced whole (phase 3 routing snapshot) |

## Phase 1, as built

| # | Spot | Shared between | Tool | Why |
|---|---|---|---|---|
| 1 | `RequestContext` | nobody: owned by the request's goroutine | no sharing | no lock anywhere on the request path |
| 2 | open-request cap, body budget | all requests | atomic CAS (`casAdd`) | one number, refuse at once instead of queueing; the budget is weighted by bytes, which a channel semaphore cannot express; add-then-undo was wrong (BUG-10) |
| 3 | draining flag | requests, shutdown | `atomic.Bool` | one flag |
| 4 | metric values | all requests | atomics (one per bucket) | 3.5 ns, no allocation |
| 5 | metric label table | requests, `/metrics` | read-write mutex | read constantly, written only when a new label set first appears |
| 6 | request log | requests → one file writer | bounded channel + single writer, non-blocking send | ownership of each line passes to the writer; the file needs no lock; a request never waits |
| 7 | request log close | writers, closer | read-write mutex + closed flag | Go panics on a send to a closed channel (BUG-9); writers share the read lock, Close takes the write lock |
| 8 | keep-alive timer | timer goroutine, request goroutine | `time.AfterFunc` + mutex | `stop()` must be a barrier; a mutex is one; a channel would need stop-and-acknowledge, a ticker loop would cost a goroutine per request (BUG-1 was the assignment order here) |
| 9 | phase timer | timer, relay loop | `AfterFunc` + atomic phase + context cancel | no goroutine per stream; the phase is one number |
| 10 | cancellation tree | client, shutdown, timers, upstream request | context | one cancel reaches everything; the HTTP client honours it |
| 11 | relaying events | nobody | one goroutine reads, classifies, writes | deliberately no reader goroutine + channel: that would add a goroutine per stream and a hand-off and allocation per event |
| 12 | listener failure | Serve goroutines → composition root | buffered channel (`Server.Err`) | an async result |
| 13 | relay buffers | reuse | `sync.Pool` | |
| 14 | log compression on shutdown | background jobs | `WaitGroup` | wait for them to finish |
| 15 | upstream connection pool | all requests | the standard library's `http.Transport` | not reinvented |

Only a few numbers are contended on the request path, all atomic; mutexes appear in three places,
none of them per stream event.

## Step 2, as built (load generator)

| Spot | Shared between | Tool | Why |
|---|---|---|---|
| results | one goroutine per request, the collector | no sharing: each goroutine writes only its own slice element; a channel counts completions | no lock can delay a measurement |
| sends | pacer, requests | one pacer, unbounded goroutines | a worker limit would turn open loop into closed loop |
| gateway sampling | sampler, run | one goroutine, result over a channel, stopped by context | the sampler never touches the measured path |

## Step 2 additions to the gateway

| Spot | Change |
|---|---|
| keep-alive timer (row 8) | restarted after each event before content (BUG-17); each instance has its own mutex and is stopped before any other write, so there is still one writer at a time |
| client write failure | an expired deadline and a closed connection are told apart (BUG-16) |

## Step 3.1, as built

| Spot | Shared between | Tool | Why |
|---|---|---|---|
| channel table | all requests, reload | `atomic.Pointer` to an immutable table | one load per request; a request keeps the table it started with |
| in-flight count | requests of a place | atomic add | no limit to enforce yet, only a count |
| rest until | failing requests, deciding requests | CAS loop that only goes up | a late answer with an earlier time cannot shorten it |
| probe | everybody at the reset instant | CAS on a flag, then the rest is read again | the second read closes the gap between "rest is over" and "probe is mine" |
| success from before the rest | old requests | ignored: only a probe's success ends a rest | an answer that started earlier proves nothing about now |
| lease end | finalizer, normal path, panic | CAS on a flag | given back exactly once |
| place map | all requests | read-write lock, written only for a new name | read-mostly |

**Two kinds of race, two kinds of test.** A *data race* is two goroutines on one variable without order: the race detector sees it, in every test. A *user race* is correct memory and a wrong result (two probes,
a budget passed for an instant, a half reload): only invariants under many users see it. A mutation showed the difference: replacing the CAS by check-then-act is clean for the race detector and fails the user-race tests.

## Step 3.1, designed first (phases/step-3.1-channels.md §5)

| Spot | Tool | Why |
|---|---|---|
| channel table | atomic.Pointer snapshot; counters live outside it | a reload must not reset counts |
| in-flight per channel and model | CAS | bounded, never above the limit |
| windows + budget of one channel | one mutex | several numbers taken together or not at all |
| cooldown | atomic maximum of a timestamp | an earlier time must not shorten it |
| probe at the reset time | `atomic.Bool` CAS | one probe, no stampede |

## Later phases, planned

| Phase | Spot | Tool | Why |
|---|---|---|---|
| 3 | routing reads backend load | atomic.Pointer snapshot | read by every request, refreshed every few hundred ms; readers never lock |
| 3 | admission queue with deadline | mutex for the queue + one channel per waiter | a waiter selects on wake-up, deadline timer and client cancel |
| 3 | in-flight tokens per backend | atomics | one number each |
| 4 | local token buckets | sharded mutexes | several fields per bucket; shards cut contention |
| 4 | limits shared across instances | Redis Lua | atomic across processes |
| 4–5 | balances | PostgreSQL row lock baseline vs Redis vs local lease (E7) | money must be right; compared by experiment |
| 8 | journal | channel + single writer | same pattern as the request log |

## One line to remember

Share nothing if you can; one number → atomic; fields that change together → mutex; hand something
over → channel; stop a chain → context; read-mostly state → snapshot swap.
