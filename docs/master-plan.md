# Master plan

One page that ties the project together: who builds what, which backend practices each part
teaches, how everything is tested, which decisions the owner must make so the whole system stays
correct and fast, and how the project ends in something the owner can finish and explain.
Details live in the linked documents; this page is the map. Written 2026-11-23.

## 1. Who does what (D-37)

- **The AI writes all code**: core path, policies, stores, tools, tests, deploy scripts; plus a brief
  before each module and a walk-through after it.
- **The owner decides** (design.md §6): module boundaries and contracts, invariants, failure
  behaviour, budgets, which policy is the default for each knob, which experiments to run, every
  optimization, scope. The owner approves a module only after it can explain it in two minutes.
- **The code is built for ablation** (design.md): every core decision is a knob with a baseline, so
  any part can be switched off or replaced and its effect measured with the same trace and seed.

## 2. Backend practices the project teaches

| Practice | Where | Proof (the owner can explain it and the test shows it) |
|---|---|---|
| HTTP server internals, timeouts, size limits | server, proxy | slowloris and huge-body tests pass |
| Streaming (SSE), flushing, backpressure from slow clients | proxy | 10,000 streams; slow-client test bounded memory |
| Cancellation with `context` across goroutines | proxy, router | disconnect cancels upstream 100%; no goroutine leak |
| Connection pooling and reuse | proxy (`http.Transport`), store (pgx pool), Redis | pool metrics; no new TCP per request |
| Lock-free reads, sharded state, atomic snapshots | router, auth, control | `-race` clean; benchmark allocs/op |
| Load balancing with stale signals | router | four-policy chart (scorecard §3) |
| Admission control, bounded queues, deadlines | router | overload test: latency bounded, clean 429s |
| SQL transactions, isolation levels, row locks, idempotency | billing, store | hot-key test billed exactly |
| Append-only ledger, reconciliation | billing | ledger sum = balance, checked after every test |
| Schema design, indexes, migrations | store | `EXPLAIN` on every hot query; up and down migrations |
| Redis atomic scripts, TTLs, pipelining | limiter, billing v2 | 500-goroutine reserve test |
| Cache consistency (memory snapshot of database config) | auth, control | key revoke takes effect within the refresh interval |
| Durable async writes, batching, fsync | journal | kill -9 mid-load: nothing acknowledged is lost |
| Resilience: retry budget, circuit breaker, graceful shutdown | proxy, upstream, server | chaos tests (§3) |
| Observability: counters, histograms, percentiles, pprof | telemetry | one real hotspot found and fixed with numbers |
| Security: hashed keys, secrets outside the repo, origin trust | auth, server | no secret in logs or journal (grep test) |
| Operations: systemd, zero-downtime restart, backups, restore | deploy | restore drill; restart during load loses no request |

## 3. How it is tested

Six layers; each module brief says which apply and what "pass" means.

| Layer | Tool (standard library first) | Runs | Example |
|---|---|---|---|
| Unit | `testing`, table-driven, fake clock | every change | load score, token bucket refill, price math, SSE parser |
| Fuzz | `testing.F` (Go native fuzzing) | before each phase ends | SSE parser and request JSON never panic |
| Concurrency | `go test -race`, stress loops, goroutine count before/after | every change | 500 goroutines reserve on one balance; no leak after 2,000 streams |
| Integration | real PostgreSQL and Redis in Docker | every change to store / billing / limiter | migrations up/down; Lua script under contention |
| End-to-end and chaos | gateway + `mockllm` + `loadgen` | each phase | disconnect cancels upstream; Redis down; PostgreSQL down; one backend killed; journal disk full; slow client |
| Performance | `go test -bench` + `benchstat`, `loadgen` open loop, pprof | each phase and before/after every optimization | added latency p50/p99, streams per instance, memory per stream (scorecard §1) |

Two kinds of checks run after **every** load test, because they catch silent damage:

- **Invariant checks**: ledger sum = balance; no key spent beyond its limit (plus the documented
  lease window); journal record count = request count; goroutines back to baseline.
- **Accuracy checks**: billed tokens = tokens the mock actually produced.

Soak: 8 hours at ~70% load on the deployed server before the open run.

## 4. Decisions the owner must make (so the whole stays correct and fast)

These are the decisions that, if left implicit, cause the bugs that appear only in production.
Each is made in the brief of the module named, recorded in `decisions.md`, and has a test.

### 4.1 Invariants (written once, tested forever)

| Invariant | Module | Test |
|---|---|---|
| A key never spends more than its balance (or the bounded lease window, if leases are chosen) | billing | hot-key test + invariant check |
| A request acknowledged to the client is always in the journal | journal | kill -9 test |
| A client disconnect always cancels the upstream request | proxy | mock counts cancellations |
| The hot path does no disk or database I/O (one Redis round trip allowed); the only exception is the PostgreSQL row-lock billing strategy, the baseline that shows why (module-design.md M10) | all | pprof / trace of one request |
| Upstream keys and client keys never appear in logs, journal, errors or the repository | all | grep test over outputs |
| Every routing, limit and guard decision is recorded with a reason | router, limiter, guard | journal field present |

### 4.2 Failure policy per dependency

| When this fails | Owner chooses | AI suggestion |
|---|---|---|
| Redis | billing: fail closed or local lease; rate limits: fail open with local limits | billing fail closed, limits local |
| PostgreSQL | keep serving from snapshots and buffer ledger writes, or stop | serve, buffer to journal, reconcile later |
| A GPU backend | spill to third party, queue, or 429 | spill within budget, else queue, else 429 |
| Third-party quota or user balance exhausted | queue, next place or refuse | next place, else 429 with `Retry-After` (quota) or 402 (balance) |
| Journal disk | stop admitting (no silent loss) — already decided (architecture §9) | — |

### 4.3 Budgets (what "fast" means, set before coding)

| Budget | Target (scorecard) | Owner sets per stage |
|---|---|---|
| Added latency p50 / p99 | < 0.5 ms / < 2 ms | split across parse, auth, limiter, router, proxy |
| Memory per open stream | < 100 KB | buffer sizes, pools |
| Streams per instance | ≥ 10,000 on 4 vCPU / 4 GB | |
| Queue deadline, max queue length | from GPU measurements (O-3) | |
| Retry budget | ≤ 10% of requests | |

### 4.4 Contracts that are expensive to change later

Database schema and key format; public error codes and headers; channel and price model;
journal record format (it is replayed later). Decided in phase 1 (errors, headers) and phase 4
(schema, keys).

### 4.5 The optimization rule

**Every optimization is the owner's decision.** The AI measures, proposes and implements; it never
keeps a change for speed without the owner's yes. Each optimization follows one loop and leaves one entry in
`docs/perf-log.md`:

```
measure (benchmark or load test) → hypothesis (pprof shows X) → owner decides → change
→ re-measure with benchstat → keep or revert → entry: before, after, why
```

No optimization without a number before and after. This log becomes interview material.

## 5. Finishing and explaining

Scope is cut into four milestones, so the project is useful (and shown) before it is complete.

| Milestone | Phases | Result |
|---|---|---|
| **A. Works on the domain** | 0, 1, 2, 3 (split + P2C), 4 (row-lock billing), deploy basics | usable by the owner's own agents at `llm.<domain>` |
| **B. Correct under concurrency** | 5, 8 | three billing strategies compared; no-loss journal; chaos tests pass |
| **C. Smart** | 3b (prefix affinity), 7 (limits per IP, fair queuing, guard) | four-policy chart; abuse tests |
| **D. Proven** | 9, 10, 11, 12 | tuned numbers, new-api comparison, open run report |

Each module is finished only when it has: code, tests, its number in `scorecard.md`, its ablation
result (with vs without), a decision entry, and a **two-minute explanation** the owner gives without notes (problem → options → choice →
number). At the end these become five interview stories:

1. Streaming at scale: 10,000 streams, cancellation, no leaks.
2. **The core**: allocation as one definition of worth (highlights.md §3), what the study removed and why; then scheduling GPUs from outside and the chart.
3. The hot-account problem: row lock vs Redis Lua vs leases; the table.
4. Never losing a record without slowing requests: the journal.
5. Behaviour under overload and failure: admission, budgets, chaos results.

## 6. Order of work from here

1. Phase 0 brief and mock (AI) → owner predicts the latency curve, then runs it.
2. Phase 1 brief → owner decides error contract and timeouts (§4.4, §4.3) → AI writes the proxy → owner walk-through.
3. Continue phase by phase; each phase opens with its brief and its §4 decisions.
