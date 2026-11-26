# Walk-through: concurrency, what is correct, and every shared spot

## 1. What is correct? (from first principles)

Five defects (BUG-23 to BUG-27) passed the race detector, the chaos tests and code review, because each access was synchronised and only the *meaning* was wrong. So "no data race" is not the definition of correct. This is:

> **Shared state is what we believe about the world. It is correct when it is what one careful observer would believe who saw every observation once, knew when each was known, and knew what each was about.**

From that definition five questions follow, to ask of every shared variable. Each one was broken once:

| # | Question | Principle | Broken |
|---|---|---|---|
| 1 | **How many observations is this really?** | requests that were out together saw one event; a second observation is one that was *sent after the first was known* (happens-before) | BUG-23: an empty account met by 50 requests climbed the ladder to 7 days. BUG-27: overlapping failures counted as "in a row" |
| 2 | **When is it known?** | a fact counts when it is known, not when a resource is given back | BUG-26: a probe's first content proves health; everybody waited for its last |
| 3 | **What is it about?** | evidence is about the configuration, time and thing it observed; state belongs to that identity, not to a name | BUG-24: the old key's 401 closed the channel of the new key |
| 4 | **Is one value answering two questions?** | two questions, two values | BUG-25: "bytes were sent" also meant "the provider began"; earlier BUG-2, 16, 21 |
| 5 | **Does the rule depend on the traffic?** | a threshold on a *count* fires in proportion to load; a threshold on *time without a sign of life* does not. And failures are known sooner than successes, so any race between them is biased | BUG-27, second half: three in a row is a 0.8% event at 20% failures, which is once a second at 200/s |

And three mechanical rules:

- **Several fields, one invariant → one critical section.** Six correct atomics were one wrong place. One number → atomic.
- **Take, then at once register the give-back**; give back exactly once (a flag with CAS).
- **Ask what the operation is atomic *with*.** "Check, then act" is the same bug in Go, in Redis and in SQL; in step 4 it is `UPDATE … WHERE balance - held >= $1`.

### How it is tested

With one lock per place every concurrent run equals some order of its operations (linearizability), so the *meaning* can be tested by enumerating orders, without threads: `TestEveryInterleaving` runs 1.5 million histories (depth 11 in
`make release`) of three requests, a reload and the clock against rules written without looking at the code. The race detector then only has to show that the lock is really held. `scripts/mutate.sh` damages the rules one by one; a damage that survives fails the release.

### What the method cannot see

Enumeration checks the rule we wrote, not whether the rule is right. "Three in a row" passed 1.5 million histories and answered **0 of 16,885** requests in front of a provider that answers 80%. Only an experiment with
realistic rates and delays showed it, and it also showed that my first fix was not enough. So: **a rule about the world needs an experiment, an implementation of a rule needs enumeration.** Both are now in the release process.

### Audit of every other shared spot with the five questions (2026-11-25)

| Spot | Result |
|---|---|
| open requests, body budget | one number each, CAS, nothing is inferred from them: correct |
| channel table | immutable snapshot, a request keeps its own: correct |
| keep-alive and phase timers | one writer after `stop()`; a phase label may be the neighbour's at the same nanosecond (accepted, bugs.md) |
| metrics, request log | sums; losing a line is counted, never silent |
| key `probing` when the probe's client leaves | given back, the next one probes: correct, tested |
| provider cuts answers without a word | fixed (BUG-28): a beginning answer is a sign of life, not of a whole answer (question 2); broken answers have their own row that only a whole answer ends |
| provider that hangs | fixed (BUG-29): a timeout is itself a measured time without a sign of life (question 5); one is enough when nobody was answered meanwhile |
| two gateway instances | each learns alone; harmless for rests, **not** for balances (step 4 puts those in PostgreSQL) |

## 2. Which tool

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

## Step 3.1, as built (after BUG-23 to BUG-27)

| Spot | Shared between | Tool | Why |
|---|---|---|---|
| channel table | all requests, reload | `atomic.Pointer` to an immutable table | one load per request; a request keeps the table it started with |
| state of a place (in flight, rest, probe, rows of failures) | requests of a place | **one mutex** | the fields change together; 47 ns alone, 290 ns with 8 cores on one place |
| state of a channel | old and new configuration | an object owned by the configuration | an old request holds the old object |
| lease end | finalizer, normal path, panic | CAS on a flag | given back exactly once |
| models of a channel | all requests | read-write lock, written only for a new name | read-mostly |

**Two kinds of race, two kinds of test.** A *data race* is two goroutines on one variable without order: the race detector sees it, in every test. A *user race* is correct memory and a wrong result (two probes,
a budget passed for an instant, a half reload): only invariants under many users see it. A mutation showed the difference: replacing the CAS by check-then-act is clean for the race detector and fails the user-race tests.

## Step 4, planned: escrow (P4-10), the five questions first (D-54)

| Spot | Shared between | Tool | 1 how many | 2 known when | 3 about what | 4 one value, two questions? | 5 depends on traffic? |
|---|---|---|---|---|---|---|---|
| local block of a budget (limits) | requests of one key | one mutex per key | each request takes once, gives back once (CAS flag, as leases) | at the end the real tokens correct the estimate | the key and model of the snapshot it was taken with | "remaining" and "debt" are one signed number on purpose; "may go now" is `> 0` | no; the block size depends on what is left, not on the rate |
| money lease | requests of one account | one mutex per account | a request settles against the lease it reserved from (it keeps a pointer) | charges are known at the end; written once a second | a lease is (account, instance, boot): a restart never spends an old one | "held" in PostgreSQL covers the lease; "spent" is the entries | no |
| top-up in flight | requests, the top-up task | one flag per budget | one top-up at a time | when the store answers | the budget it was asked for | — | no: triggered at half, not per request |
| entry queue | requests → one writer | bounded channel, single writer (as the request log) | each request id once; `ON CONFLICT DO NOTHING` makes a replay count once | every second | the account and lease of the request | — | no |
| Redis budget | instances | one Lua script | a grant is all or nothing | Redis `TIME` | key, model, instance; slots void with the instance's heartbeat | — | no |
| account row | instances, admin | conditional `UPDATE` in one statement | — | at commit | the account id | — | no |

## Step 4 v2, designed first: budget, Redis, scale-out (D-62)

The five questions for every new shared state and the six rules that replace special cases are in phases/step-4-accounts.md §14.1 and §14.6. In short: one mutex per account wallet and per bucket, held for a few instructions; `lease` written only by the sync loop; availability computed from three facts, never accumulated; slots live only in Redis (atomic Lua) with the request's own deadline as their end; time for shared decisions only from PostgreSQL `now()` and Redis `TIME`.

## Step 4 v2, as built: how the money protocol is proven (2026-11-26)

**Where can order matter?** A wallet changes only under its lock, and only the loop talks to PostgreSQL (R-f), with no lock held during a statement. So another order is possible only (1) between the loop's decision and its statement, (2) between the statement taking effect in the database and its reply reaching the loop, and (3) outside the process: other gateways, the clock, being declared dead. Everything else is a short critical section that commutes with the loop's.

**So the minimal exhaustive test** (`budget/interleave_test.go`) does not run threads against each other. It gives the real `Budget` a Bank whose every statement stops, and makes each statement two moves: *takes effect* (or fails before) and *reply arrives* (or is lost: done, but the loop hears an error). Between any two moves it may run a request's `Take` or `Settle`, another gateway taking or giving back money or finding none, 31 seconds passing, or this process being declared dead (only a minute after its last beat in the database, as the store allows). A waiting request is real too: the fake clock's timer tells the test when `money()` is about to block. The database is ten lines of Go that follow `store/money.go` statement by statement. Four starts (nothing held; a block held; the rest with another process that asked for money; a minute without a beat) spend the depth on what follows instead of on getting a lease.

**What is checked, from the database's side, after every move:**

| Rule | Meaning |
|---|---|
| no overspend | open worst cases + charges not yet written ≤ the lease PostgreSQL says this process holds (while alive there) |
| memory never above the database (R-c) | unless stale, what the wallet believes it holds, minus charges written whose reply was lost, ≤ the database's lease |
| bounded | after being declared dead, free money is negative by at most what was open then |
| 402 only without money | "no money" is never said while the database has enough free (a failed statement is 503 retry) |
| at the end | every settled request charged once with its cost; balance exact; no lease after shutdown; nothing reserved, pending or wanted; a lease no wallet knows is given back by the next beat |

**Is it testing anything?** Old bugs were put back one at a time: BUG-48, BUG-64, a beat or a fresh grant keeping the old lease, a flush dropping or ignoring its reply, a failed grant saying "no money", and the new BUG-68 are caught (11 of 12; the twelfth is equivalent in reachable states). The first version caught none of them: it started from nothing and only checked safety. Depth 6 (1.5 million histories) runs in `check` in about 30 s, depth 8 (59 million) in `release`. It found **BUG-68**: a grant whose reply is lost, then a graceful shutdown, left the lease in PostgreSQL, because shutdown decided from memory.

**What it cannot see**: interleavings inside a request's own code (between looking a wallet up under `wmu` and locking it, BUG-47). Those are the job of `budget/race_test.go`: hundreds of goroutines with the real loop, a bank that fails and loses replies, and a death, under `-race` on 1, 4 and 8 CPUs; and of `store/race_test.go`: two process identities on one account in the real PostgreSQL. And whether the rules are fast enough under load is the money stress test's (BUG-69: a grant per refused request).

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
