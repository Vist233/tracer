# Design principles, module boundaries and ablation

How the code is organised so that the system stays fast, is easy to maintain, and lets any part
of the core be switched off or replaced for an experiment. Roles (D-37): the **AI writes all code**;
the **owner makes the core decisions** (§6) and must be able to explain every module.
Modules: [modules.md](modules.md). Request path and state: [architecture.md](architecture.md).

## 1. Principles

| # | Principle | Source | What it means here |
|---|---|---|---|
| P1 | **Deep modules, narrow interfaces** | Ousterhout, *A Philosophy of Software Design* | a module hides a lot behind one or two methods; callers never need its internals |
| P2 | **Information hiding: each module hides one decision that may change** | Parnas, 1972 | the list in §2; if a decision changes, one package changes |
| P3 | **Policy separate from mechanism** | operating-systems design | mechanisms (relay a stream, hold a queue, count tokens) are stable; policies (which backend, whether to admit, how to bill) are swappable |
| P4 | **Functional core, imperative shell** | Bernhardt | every policy is a pure function of `(request facts, state snapshot) → decision`; all I/O sits in adapters around it. Pure policies can be unit-tested, replayed offline and simulated |
| P5 | **Ports and adapters at the edges only** | Cockburn (hexagonal architecture) | interfaces exist only where the outside world is: upstream, ledger store, counters, journal sink, clock, randomness. No interface for its own sake |
| P6 | **One composition root** | dependency injection without a framework | `cmd/gateway/main.go` reads the config and wires concrete types; nothing else knows which implementation runs |
| P7 | **Configuration is data; a variant is a file** | — | every experiment is a named config; the running variant id is on every metric and journal record |
| P8 | **Determinism** | — | clock and random source are injected and seeded; the same trace and seed give the same routing decisions |
| P9 | **Explicit errors and invariants** | Go practice | errors carry context and a stable code; invariants (master-plan §4.1) are checked by tests and, in debug builds, at runtime |
| P10 | **Measure every stage** | — | each pipeline stage records its own duration, so the cost of any part is visible and its removal measurable |

What is deliberately avoided: global state, `init()` side effects, framework magic, interfaces with
one implementation and no test double, packages that import each other sideways.

### 1.1 Where each principle can be seen (2026-11-25)

| # | In the code |
|---|---|
| P1 deep, narrow | `capacity`: five methods hide rests, probes, strikes and counts; `proxy.Send`: one method hides streaming, timers, keep-alive, usage |
| P2 one hidden decision | a provider's spelling is one JSON file; the order is `route`; "may it take one now" is `capacity` |
| P3 policy and mechanism | `proxy` sends and never decides; `dispatch` decides and never touches bytes |
| P4 pure core | `provider` and `route` take facts and `now`, return values; 512 failure sequences are tested without a network |
| P5 ports at the edges | no interface in the placement modules; the sender is a function field, so tests replace the wire |
| P6 one composition root | `cmd/gateway` wires; `dispatch` is the only package that joins the four, enforced by archtest |
| P7 configuration is data | channels, order and profiles; 15 settings, a test fails when a sixteenth appears |
| P8 determinism | clock and randomness are passed in; a static rule refuses `time.Now` elsewhere |
| P9 explicit errors | a failure becomes a verdict with kind, scope and time; every request ends in one recorded outcome |
| P10 measured | decide time, attempts and verdicts in every log line; benchmarks per module |

Two habits came from experience rather than books: **test an idea with the cheapest thing that can kill it before building it** (allocation), and **make the mistake impossible instead of fixing the call site** (BUG-20: an
error carries an empty range; BUG-21: the decision is not an error value).

## 2. What each module hides (P2)

| Module | Hides this decision | Callers see only |
|---|---|---|
| `protocol` | wire formats (OpenAI now, Anthropic later), SSE framing | typed request, typed events |
| `proxy` | streaming, flushing, retries before first byte, cancellation | `Relay(ctx, req, target) → Outcome` |
| `provider` | provider differences: parameter names, thinking flags, errors | `Translate`, `Classify` |
| `capacity` | who can take a request now | `Reserve → Lease` |
| `route` | the order of places | `Policy(rows) → order` |
| `dispatch` | how attempts are made from these | a pipeline stage |
| `control` | how backend load is learned (scrape interval, health checks, staleness) | `Snapshot()` |
| `router` | which backend, whether to queue, when to spill | `Route(req, snapshot) → Decision` |
| `limiter` | counting algorithm and where counters live | `Reserve / Commit / Release` |
| `billing` | price lookup, reservation strategy, ledger | `Reserve / Settle` |
| `journal` | file format, batching, fsync, encryption | `Submit(record)` (never blocks) |
| `telemetry` | metric storage and exposition | counters and histograms by name |

## 3. Shape of the core: pipeline of stages

The request path is a fixed sequence of stages over one `RequestContext`
(architecture §2b). Each stage is small, has one method, and writes its facts and its duration into
the context.

```go
type Stage interface {
    Name() string
    Run(ctx context.Context, w http.ResponseWriter, rc *RequestContext) error // error ends the request with a typed code
}
```

The order is fixed in code (it is the design, not a setting); **which implementation fills each
stage is configuration.** Removing a feature never means deleting code: the stage gets its
baseline implementation.

## 4. Ablation: every core decision is a knob

> A knob is for experiments. After the experiment the winner becomes the code and the losers are removed; a knob becomes an owner's setting only under the rule of allocation.md §6
> (a fact the system cannot observe, or a preference only the owner has). `router.split`, `router.pick` and `router.affinity` below are now variants of one `Policy`.

A **knob** is one decision point with an interface, a set of named implementations, and a
**baseline** (the simplest or "off" version). The composition root picks one per knob from config.

| Knob | Baseline (ablated) | Implementations to compare |
|---|---|---|
| `router.split` (self-hosted vs third-party) | self-hosted only | threshold on load, length rule, cost-aware |
| `router.pick` (which GPU) | round robin | least requests, least prefill tokens, P2C on prefill tokens |
| `router.affinity` | off | prefix hash (bounded by load), session id |
| `router.admission` | admit all | bounded queue with deadline |
| `limiter` | off | local token bucket, Redis sliding window, Redis token bucket |
| `billing` | off (count only) | PostgreSQL row lock, Redis Lua, local lease |
| `estimator` (input tokens) | bytes ÷ 4 | real tokenizer |
| `guard` | off | observe, enforce |
| `journal` | off | async segment files |
| `retry` | none | before first byte, with budget |

Each knob in Go is a small interface plus a registry:

```go
type Picker interface {
    Pick(req *Facts, backends []BackendState, rnd *rand.Rand) (int, Reason)
}

var pickers = map[string]func(cfg PickerConfig) Picker{
    "round_robin":          newRoundRobin,
    "least_requests":       newLeastRequests,
    "least_prefill_tokens": newLeastPrefill,
    "p2c_prefill_tokens":   newP2C,
}
```

### 4.1 How an experiment runs

```
variants/            one file per variant: baseline.json, full.json, full-minus-affinity.json (JSON: standard library, D-32), ...
traces/              recorded workloads (lengths, arrival times, sessions; no prompt content)
tools/loadgen/cmd/experiment  for each variant: start gateway with that config → replay the same trace with
                     loadgen against mockllm (or the real GPUs) with the same seed → collect results
results/<run-id>/    per-variant metrics + config copy + git commit; one comparison table and chart
```

Rules:

- **Change one knob at a time** against a fixed reference (the full system, or the baseline).
  The report is the classic ablation table: *full*, *full minus X* for each X, *baseline*.
- **Same trace, same seed, same machine** for every variant in one run; repeat runs give spread.
- Every metric and journal record carries `variant=<id>`; results are never mixed between variants.

### 4.2 Offline simulation (fast experiments without load tests)

Because routing policies are pure (P4), the same `Picker`, `Splitter` and `Admission` code can be
driven by a **discrete-event simulator**: recorded trace + a backend model calibrated on measured data
(prefill time ∝ input tokens, decode slows with batch size; `inference-serving/docs/results.md`).
A full policy sweep then takes seconds instead of hours. Load tests on the mock and on the real GPUs
confirm the best candidates. Simulation and reality are compared and the gap is reported.

## 5. Maintainability rules

- Package dependencies point inward: `cmd` → `pipeline` → policies (`router`, `limiter`, `billing`)
  → ports; adapters (`store`, `upstream`, `journal`) implement ports and are wired in `cmd` only.
  A test checks the import graph.
- Every knob implementation has the same contract tests (one table of cases run against all of them).
- Hot path budget: per-stage duration histograms; a benchmark per stage; a change that slows a stage
  beyond its budget fails review.
- A new feature arrives as a new implementation of an existing knob, or as a new knob with a baseline;
  never as an `if` scattered across stages.
- Each module has a short `doc.go`: what it hides, its invariants, its knob names.

## 6. What the owner decides (the core judgments)

The AI writes the code and proposes options with evidence; the owner decides:

| Kind | Examples | When |
|---|---|---|
| Module boundaries and contracts | what each module hides (§2); public API, error codes, schema, key format | each module brief |
| Policies | which implementation is the production default for each knob | after its experiment |
| Invariants | master-plan §4.1 | before the module is built |
| Failure behaviour | master-plan §4.2 | in the module brief |
| Budgets | latency per stage, memory per stream, queue deadline | phase 1, then per module |
| Experiments | which variants to compare, which workload, what counts as better | before each experiment |
| Optimizations | accept or reject each proposed change, from its before/after numbers | perf-log entries |
| Scope | what is in each milestone | per milestone |

Approval of a module (modules.md §1) means the owner has read its brief, asked until it is clear,
can explain it in two minutes, and accepts its contract and defaults.

## 7. Concurrency map (which primitive where, and why)

Rule of thumb: **channels where work flows from one goroutine to another; atomics for counters and
for swapping read-mostly snapshots; a mutex for small shared state that changes often; Redis or
PostgreSQL when the state is shared between gateway instances.**

| Where | Primitive | Why this one |
|---|---|---|
| One request | goroutine per request (from `net/http`), `context` for cancellation and deadlines | the request is one sequential story; cancellation must reach the upstream call |
| Relay loop (phase 1) | none extra: the handler goroutine reads upstream and writes the client; deadlines via `context` and `http.ResponseController` | an extra goroutine per stream doubles goroutines and adds a hand-off for nothing |
| Config, keys, prices, channels, backend scraped state | `atomic.Pointer[Snapshot]`, swapped whole by the background loop | read on every request, written every few seconds: readers never lock (read-copy-update) |
| Counters: in-flight requests and prefill tokens per backend, metrics | `atomic.Int64` / `atomic.Uint64` | one number, many writers, no invariant across numbers |
| Histograms | one atomic counter per bucket | lock-free observe on the hot path |
| Admission queue and fair queuing (phase 3, 7) | `sync.Mutex` around the queue; each waiting request blocks on its own channel (closed when admitted) | several fields must change together (queue, deficits, slots); waiting must be cancellable with `select` on the channel and `ctx.Done()` |
| Prefix-affinity map (phase 3b) | `sync.Mutex` (sharded if contended) | small map with LRU order; updates on every routed request |
| Local rate-limit buckets (fallback, phase 4) | sharded `sync.Mutex` map | per key state with refill arithmetic |
| Journal (phase 8) | bounded **channel** from handlers to one writer goroutine | a pipeline: many producers, one consumer that batches and fsyncs; the bound gives backpressure |
| Background loops: metric scraping, health checks, config reload | one goroutine each with a `time.Ticker`, stopped by `context` | periodic work owned by one goroutine |
| Buffers | `sync.Pool` | reuse SSE and body buffers, fewer allocations |
| Limits shared across instances (phase 4) | Redis Lua script (atomic on the Redis server) | a lock inside one process cannot protect state used by two processes |
| Balance (billing v1, phase 4) | PostgreSQL row lock or conditional `UPDATE` | money needs the database's transaction guarantees |
| Shutdown | `context` cancelled by the signal handler; `sync.WaitGroup` for background loops | one signal reaches every goroutine |

Avoided: `sync.RWMutex` on hot paths (atomic snapshots are faster and simpler for read-mostly data);
goroutines without an owner or a way to stop; unbounded channels or queues.
(`http.ServeMux` is the URL router, not a concurrency primitive.)
