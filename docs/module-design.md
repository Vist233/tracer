# Module design

The whole gateway, module by module: what each one is responsible for, what decision it hides, its
interface, how it works inside, its state and concurrency, its knobs, how it fails, and how it is
tested. Principles: [design.md](design.md). Limits and timers: [controls.md](controls.md).
Status of each module: [modules.md](modules.md). Written 2026-11-23; phase-1 cards updated to the
built code on 2026-11-24.

## 1. The whole picture

```
                         ┌──────────────────────── cmd/gateway (composition root) ───────────────────────┐
                         │ reads config, builds every module, wires stages in order, starts listeners    │
                         └───────────────────────────────────────────────────────────────────────────────┘
 client ─► server ─► pipeline: ┌─────────┬────────┬────────┬────────┬─────────┬────────┬───────┐ ─► client
 (HTTP)    listeners,          │ parse   │ auth   │ guard  │ limiter│ billing │ router │ proxy │   (SSE)
           ids, limits,        │(protocol)│        │        │        │         │        │   │   │
           client IP           └─────────┴────────┴────────┴────────┴─────────┴────────┴───┼───┘
                                    finalizers run in reverse: settle billing, commit limits,│
                                    release router slots, record metrics, submit journal     ▼
                                                                                   upstream (channel)
                                                                                   vLLM ×3 / cloud APIs
 background:  control (scrape vLLM /metrics, health, config reload) ──► atomic snapshots read by stages
 async:       journal writer ◄── bounded channel ◄── finalizer          telemetry ◄── every module
 stores:      store (PostgreSQL: keys, prices, ledger; Redis: limits, reservations)
 private:     admin API (+ CLI) on its own listener; ops listener (/metrics, /healthz, pprof)
```

Stage order: **parse → auth → guard → estimate → limiter → billing → router → proxy.** The estimate
(input tokens + max output, from the `estimator` knob of billing) runs before the limiter because the
TPM limit and the credit reservation both need it.

**One request is one `RequestContext` passed through an ordered list of stages.** Each stage reads
the facts written by earlier stages, adds its own, and may end the request with a typed error.
A stage that takes something (a limit slot, credit, a backend slot) registers a **finalizer** that
gives it back; finalizers always run, in reverse order, however the request ends.

## 2. Dependency rules (what may import what)

```
cmd/*  ──►  anything internal (wiring only)
stage packages (parse, auth, guard, limiter, billing, router, proxy, upstream)
           ──►  reqctx, protocol, telemetry, clock          (never each other)
pipeline   ──►  reqctx, protocol, telemetry, clock
server     ──►  reqctx, protocol, telemetry, clock, config
observe    ──►  reqctx, protocol, telemetry, clock
control, admin  ──►  … + store;  journal, store  ──►  reqctx, telemetry, clock, config
reqctx     ──►  protocol only (it carries the parsed request)
protocol   ──►  jsonscan only
leaves: jsonscan, telemetry, config, clock  (import nothing internal)
```

- **Stages never import each other.** They communicate only through `RequestContext`, so every stage
  is replaceable (a knob) without touching the others, and there are no import cycles.
- **Interfaces ("ports") sit only at the edges**: upstream HTTP, PostgreSQL, Redis, journal sink,
  clock. Each has a real implementation and a test double.
- The exact table lives in `internal/archtest/imports_test.go`; a new package must be added there, and
  a forbidden edge or a third-party module outside D-32 fails `make test`.

## 3. The shared record: `reqctx.RequestContext`

Built (phase 1). Fields for later stages are added with the step that introduces each stage.

```go
type RequestContext struct {
    ID       string     // gateway-generated, time-ordered 128-bit hex (D-41): trace, idempotency, ledger key
    ClientID string     // the client's x-request-id (sanitized), echoed as x-client-request-id
    ClientIP netip.Addr // CF-Connecting-IP only from trusted proxy ranges, else the TCP peer
    Variant  string     // experiment variant id (design.md P7)

    Marks     Marks                     // monotonic offsets: Recv … UpContent, ClContent … Done (controls.md §8)
    StageTime [MaxStages]time.Duration  // per stage, filled by the pipeline

    Body     []byte          // request body as received; ReleaseBody() at the first byte to the client
    Req      *protocol.Chat  // facts from the one-pass scan (parse stage)
    Upstream string          // which upstream served it
    Response Response        // status and bytes already sent (written by the server's tracking writer)
    Outcome  Outcome         // status, error code and class, ending stage, usage (+ source), finish
                             // reason, events, keep-alive
    // finalizers: OnFinish(f) registers, Finish() runs them once in reverse, even after a panic
}
```

Why one record: every fact about a request is in one place; metrics, the request log and later the
journal and ledger are derived from it by one recorder (`observe`), so nothing is computed twice and
the outputs cannot disagree.

```go
package pipeline
type Stage interface {
    Name() string
    Run(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) error // *protocol.Error ends the request
}
func New(c clock.Clock, stages ...Stage) (*Pipeline, error)          // order fixed in cmd/gateway
func (p *Pipeline) Serve(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext)
```

`Serve` times every stage into `StageTime`, stops at the first error, writes it in the protocol
format if nothing was sent yet (a client that left gets nothing), and runs the finalizers. The last
stage (proxy) writes the response itself.

## 4. Modules

Each card: **Responsibility · Hides · Interface · Inside · State and concurrency · Knobs ·
Failure · Tests and numbers · Phase**. Phase-1 cards describe the built code; later cards are plans.

### M1 `server`: the front door (built, step 1.5)

- **Responsibility**: accept HTTP safely and hand each request, with its body read, to the pipeline.
- **Hides**: listeners, timeouts, size limits, the open-request and body-memory caps, request ids,
  Cloudflare trust, panic recovery, shutdown order.
- **Interface**: `server.New(Options{Config, Clock, Chat Handler, Models, Admin, Metrics, OnDone, Logger})`,
  `Start()`, `Addrs()`, `Shutdown()`, `Err() <-chan error` (a listener that dies stops the process).
- **Inside** (`middleware.go`, in order, cheapest refusal first): route (404/405) → draining → open-request
  cap (CAS, 503) → time-ordered id and client IP → body read under the size limit, a real-time read
  deadline and the global body budget (CAS, 503; `body.go`) → handler → `OnDone`. A tracking writer
  records what was sent. Three HTTP/1.1 listeners (public, loopback admin, loopback ops with
  `/healthz`, `/readyz`, `/metrics`, pprof). Shutdown: not-ready → stop accepting → drain 30 s →
  cancel the rest.
- **State and concurrency**: atomics only (open requests, body bytes, draining); each request's
  goroutine owns its record. No locks.
- **Failure**: 413 / 408 / 431 / 503; a panic answers 500 for that request only.
- **Tests**: real TCP: slow headers, slow body, sizes by length and while reading, caps under chaos
  (200 clients), panic isolation, IP trust table, drain with a finishing and a straggling stream, HTTP
  corner cases (100-continue, CL+TE, HEAD, 431), listener failure.

### M2 `jsonscan` + `protocol`: the language (built, step 1.3)

- **Responsibility**: understand the OpenAI wire format just enough, without decoding it.
- **Hides**: JSON grammar, SSE framing, the error format, future protocols behind the same types.
- **Interface**:
  ```go
  jsonscan.New(data) // pull scanner: Object/Array, Key, Str/Bool/Int/Number/Null/Skip, End; Valid, Unescape
  protocol.ParseChat(body []byte) (*protocol.Chat, *protocol.Error) // one pass: validate all, read fields, record positions
  (*Chat).Apply(Rewrite{Model, IncludeUsage}) []byte                 // splice edits; original slice if nothing changes
  protocol.NewSSEReader(r, buf).Next() (Event, error)                 // event boundaries only, raw bytes kept
  protocol.ClassifyChunk(data) (Chunk, error)                         // structural: usage, choices, finish, content, error
  protocol.WriteError / StreamError / ModelList
  ```
- **Inside**: the scanner validates the whole body in one pass and stops only at the members the
  caller reads; escaped keys are unescaped before comparison and every field the gateway reads may
  appear once (parser-differential defence, D-42); `messages` is checked for structure, its text never
  decoded; optional fields sent as `null` mean "not set".
- **State and concurrency**: stateless.
- **Tests and numbers**: fuzzed against `encoding/json` (validity, keys, no differential in
  `ParseChat`), SSE identical however the stream is split, 93,595 ShareGPT requests; 8K-token body
  22 µs (stdlib 113 µs), SSE 85 ns/event, classification 290 ns/event.

### `parse`, `pipeline`, `reqctx`: the skeleton (built, steps 1.2 and 1.6)

- **Responsibility**: run the stages in order over one record; the parse stage turns the body into
  facts (`rc.Req`) and refuses non-stream `logprobs` (D-44).
- **Inside**: a loop over stages with per-stage timing; finalizers in reverse with `defer`
  semantics (one panicking finalizer does not stop the others).
- **Tests and numbers**: finalizers on error, panic and cancel; stage times sum to the total; 52 ns
  per stage, one allocation per request.

### M3 `proxy`: the relay (built, step 1.6; since 3.1 a sender that decides nothing)

> `Sender.Send(ctx, w, rc, upstream, body) (Failure, error)`: which upstream, which body and what a failure means belong to `dispatch`.

- **Responsibility**: send the request upstream and relay the answer back, event by event, recording
  what happened.
- **Hides**: connection pooling, header hygiene, per-phase timers, the relay loop, usage handling,
  non-stream buffering and keep-alive, upstream error mapping.
- **Interface**: `proxy.NewUpstream(name, baseURL, key, opts)`; `&proxy.Stage{Up, Clock, T, MaxResponseBytes,
  SettleBytesPerToken, M}` is the last pipeline stage.
- **Inside**:
  1. Body: `Apply` once (forced usage on streams, P1-7); headers from a whitelist only (D-43,
     wire-contract.md); one pooled transport per upstream, compression off, no redirects.
  2. One cancellation tree: client gone, shutdown, total time, a phase timer (response headers 15 s
     for streams only → first content 120 s → idle 60 s, `Reset` per event), and a failed write
     all cancel one context; the upstream request carries it.
  3. Relay loop: split → classify → forward the exact bytes → flush; a usage-only event the
     gateway forced is dropped; TTFT at the first content flushed; the body released at the first byte.
  4. Waiting long before the first byte: keep-alive after 30 s (status 200, then a space for JSON or
     an SSE comment for streams, every 20 s), so Cloudflare's 100 s idle cut never fires (D-44, BUG-11).
  5. Errors: before the first byte a normal error response; after it an SSE error event, then close
     (P1-5); every upstream message sanitized (no address or key, BUG-14).
  6. No usage from the upstream: estimate in the client's favour, marked `estimated` (D-43).
- **State and concurrency**: per request, plus the shared transport; no goroutine of its own per
  stream (timers live in the runtime's heap); a mutex makes keep-alive stop a write barrier.
- **Knobs**: `retry` (phase 3).
- **Tests and numbers**: 30+ component and regression tests against a fake upstream (timers, cuts,
  keep-alive, races under stress); whole-gateway and `make e2e` with the real mock binary; added time
  to first byte 41 / 50 µs (p50 / p99); 63 KB heap per open stream; 100% of disconnects cancel the
  upstream.

### M5 `provider`: how one provider spells things (built, step 3.1)

- **Hides**: parameter names, thinking spellings, error dialects, reset-time formats.
- **Interface**: `Parse(raw) (*Profile, error)`, `p.Translate(chat, model) (Pieces, *Error)`, `p.Classify(failure, now) Verdict`, `v.RestUntil(now, fails, rnd)`.
- **Inside**: a profile is JSON (built in or written in the configuration): rules on top-level members (`when`, `set`, `rename`, `clamp`, `drop`, `default`, `refuse`) and error rules.
  Pure functions; no clock, network or state. A profile is tried on a request when it is loaded, so a bad rule fails the load.
- **Not here**: whether a place is free, what to do next, how bytes are sent.
- **Tests**: recorded bodies, the measured table, every operation, bad profiles, two fuzz targets. **Cost**: 0.37 µs per 8K request, constant in size.

### M5b `capacity`: who can take a request now (built, step 3.1)

- **Hides**: in-flight counts, rests, half-open probes, strikes.
- **Interface**: one `Channel` per configured channel: `Ready`, `Reserve → Lease`; `lease.Answered / Success / Fail / Cancel`.
- **Inside**: one mutex per place; a failure counts as another one only if it was sent after the last was known (`streak`); state belongs to a configuration (BUG-24).
- **Invariants**: a lease is given back exactly once; failures only lengthen a rest; exactly one probe when it is over. A leaf: imports nothing internal.
- **Tests**: every interleaving of three requests, a reload and the clock (1.5 million histories), 1,000 requests at the reset instant, chaos of 64 users, ten mutations. **Cost**: 47 ns alone, 290 ns with 8 cores on one place.

### M5c `route`: the order (built, step 3.1; the algorithm is 3.2)

- **Interface**: `Policy func(rows []Row) []int`; `Apply` keeps the seam's promises whatever the policy does (feasible, each once, panic → plain order). Only `Ordered` exists.

### M5d `dispatch`: the stage that joins them (built, step 3.1)

- **Responsibility**: table → policy → reserve → translate → send → classify → give back → maybe the next place. The only package that knows all four.
- **Invariants**: at most 3 sends, none after the client received anything; one table per request; the body is never copied; every lease comes back.
- **State**: `atomic.Pointer` to an immutable table; an unchanged channel keeps its `capacity.Channel` across reloads, a changed one gets a new one.
- **Failure**: no place → 503 with `Retry-After`; unknown model → 404; our credentials or limits at a provider are never shown to the client.
- **Tests**: all 512 failure sequences, reload under load with real servers, panics, bad policies. **Cost**: 0.9 µs per request including translation (two places).

### M6 `control`: the eyes

- **Responsibility**: learn the state of the world in the background and publish it.
- **Hides**: scrape intervals, Prometheus text parsing, health probes, staleness, config reload.
- **Interface**: `control.State() *reqctx.WorldSnapshot` (backends: running, waiting, KV usage,
  prefix hit rate, health, breaker; channels; keys; prices; routes), swapped atomically.
- **Inside**: one goroutine per loop with a `time.Ticker`: scrape each vLLM `/metrics` (every
  250–500 ms), active health probe, reload keys/prices/channels from PostgreSQL (every few seconds,
  or on an admin "reload"), compute breaker state from recent errors. Each loop builds a new
  snapshot and swaps it in; readers never lock.
- **State and concurrency**: owns the snapshot; `atomic.Pointer` swap; loops stop with `context`.
- **Knobs**: scrape interval (an experiment parameter for E3: how stale may data be?).
- **Failure**: a backend that does not answer scrapes is marked stale, then unhealthy; PostgreSQL
  down → keep the last snapshot (requests keep working), alert.
- **Tests**: parser against real vLLM metric text; staleness marking; snapshot swap under `-race`.
- **Phase**: 3 (config reload from PostgreSQL in 4).

### M7 `router`: the brain

> Design now: allocation.md §2, §7. One `Policy(facts, rows) → order` replaces Splitter, Picker and Affinity; the interfaces below are the earlier design. Admission stays (step 3.2).

- **Responsibility**: decide **where** and **when** each request runs.
- **Hides**: the scheduling policy and the in-flight accounting.
- **Interface**:
  ```go
  type Splitter  interface{ Split(f *Facts, w *World) Pool }                        // self-hosted vs third-party
  type Picker    interface{ Pick(f *Facts, cands []BackendView, rnd *rand.Rand) (int, Reason) }
  type Affinity  interface{ Prefer(f *Facts, cands []BackendView) (int, bool) }
  type Admission interface{ Admit(ctx context.Context, f *Facts, b Backend) (release func(), err error) }
  ```
  The stage combines them: filter (model, context fit, capability, health, budget) → split →
  affinity (bounded by load margin) → pick → admit (wait in queue ≤ deadline, else spill, else 429)
  → `rc.Route` + finalizer that releases the slot.
- **Inside**: in-flight ledger per backend with atomics: on dispatch `prefillTokens += input`,
  `streams++`; at first token `prefillTokens -= input`; at the end `streams--`. Load score =
  fresh local counts + stale scraped values (architecture §5.2). P2C samples two candidates.
  Admission queue: mutex-protected queue per model; each waiting request blocks on its own channel
  and `ctx.Done()`; fair queuing (phase 7) chooses which waiter goes next.
- **State and concurrency**: atomics for the ledger; mutex for the queue and the affinity LRU.
- **Knobs**: `router.split`, `router.pick`, `router.affinity`, `router.admission` (design.md §4).
- **Failure**: no eligible backend → spill if allowed, else 503 `overloaded` / 429 with `Retry-After`.
- **Tests**: policies are pure functions → table tests and the simulator; ledger invariants
  (returns to zero after every test); E3–E6.
- **Phase**: 3 (affinity 3b, fair queuing 7).

### M8 `auth`: who is asking

- **Responsibility**: turn an API key into a `Principal` (key, account, settings).
- **Hides**: key format, hashing, lookup, revocation timing.
- **Interface**: stage `auth.Stage{Keys}`; `rc.Principal`.
- **Inside**: key `sk-<8-char prefix>-<32-char secret>`; the database stores SHA-256 of the key and
  the prefix; lookup in the in-memory snapshot by hash (no database call per request).
- **State and concurrency**: snapshot from `control` (`atomic.Pointer`).
- **Knobs**: none.
- **Failure**: missing or unknown key → 401; expired or revoked → 401; model not allowed → 403.
  Revocation takes effect within the reload interval (documented; admin "reload" makes it immediate).
- **Tests**: table tests; revocation timing; keys never logged (grep test).
- **Phase**: 4.

### M13 `guard`: is the asker behaving

- **Responsibility**: identity within a key, abuse signals, scores and actions.
- **Hides**: signal computation, scoring weights, thresholds, block lists.
- **Interface**: stage `guard.Stage{...}`; `rc.Identity`, `rc.GuardVerdict` (action + reason codes).
- **Inside**: identity = key + client IP (/32 or /64) + subnet (/24 or /48); cheap signals
  (architecture §6.2) in sharded in-memory maps with exponential decay; verdict = allow, degrade
  (self-hosted only, lower priority, smaller `max_tokens`), throttle (429), block.
- **State and concurrency**: sharded maps with a mutex per shard.
- **Knobs**: `guard` (off · observe · enforce).
- **Failure**: guard errors never fail a request (fail open, counted).
- **Tests**: synthetic abusive clients from `loadgen`; E9.
- **Phase**: 7.

### M9 `limiter`: how much may they take

> **Adopted (D-58, phases/step-4-accounts.md §11)**: M9 and M10 are one module, `budget` (escrow: decisions from local blocks in memory, blocks from PostgreSQL leases and, optionally, Redis). `store` holds every adapter. Below is the earlier design, kept for the reasoning.

- **Responsibility**: RPM, TPM and concurrency per key, IP, model; reserve before, correct after.
- **Hides**: algorithms (sliding window, token bucket, leases) and where counters live.
- **Interface**:
  ```go
  type Limiter interface {
      Reserve(ctx context.Context, f *Facts) (Reservation, error) // all limits in one call
      Commit(ctx context.Context, r Reservation, actual Usage)     // correct TPM, release concurrency
  }
  ```
  Stage: `Reserve`, set rate-limit headers, register `Commit` as a finalizer.
- **Inside**: one Redis Lua script checks and reserves every applicable limit atomically and
  returns remaining values (one round trip); time from Redis `TIME`; concurrency slots are leases
  in a sorted set (expire if the gateway crashes). Fallback: local sharded buckets when Redis is down.
- **State and concurrency**: Redis (shared across instances); local fallback behind sharded mutexes.
- **Knobs**: `limiter` (off · local token bucket · Redis sliding window · Redis token bucket).
- **Failure**: limit hit → 429 + `Retry-After` + `x-ratelimit-*`; Redis down → local limits (fail
  open, bounded; owner decides in phase 4).
- **Tests**: E8 (overshoot at window edges, huge requests), 500-goroutine contention, Redis-down test.
- **Phase**: 4 (IP and fair limits in 7).

### M10 `billing`: who pays how much

> **Adopted (D-58)**: merged into `budget` with M9; the lease is the design, row lock and Redis balances are only comparisons in `tools/storebench` and E7; no database I/O on the hot path, no exception.

- **Responsibility**: price, estimate, reserve credit, settle exactly once, keep the ledger.
- **Hides**: price versions, token estimation, reservation strategy, ledger writing.
- **Interface**:
  ```go
  type Estimator interface{ Estimate(req *reqctx.Request) reqctx.Estimate }
  type Strategy  interface {
      Reserve(ctx context.Context, account string, amount Money, reqID string) (Hold, error)
      Settle(ctx context.Context, h Hold, actual Money) error // idempotent by reqID
  }
  ```
  Stage: estimate → reserve (402 if not enough) → finalizer settles with `rc.Outcome.Usage`.
- **Inside**: three strategies behind one interface (product.md §4.2):
  row lock (conditional `UPDATE` in PostgreSQL, **the one deliberate exception to "no database I/O on
  the hot path"**: it is the baseline that shows the cost), Redis Lua (reserve in Redis, ledger
  written asynchronously), local lease (each instance spends a pre-reserved block in memory).
  The ledger is append-only; the request id is its idempotency key.
- **State and concurrency**: per strategy: PostgreSQL row, Redis key, or in-memory lease (mutex).
- **Knobs**: `billing` (off · row lock · Redis Lua · local lease), `estimator` (bytes ÷ 4 · tokenizer).
- **Failure**: store unreachable → fail closed (no free GPU time when money is unknown); settle
  failure → retried from the journal; reconciliation finds drift.
- **Tests**: E7; billing accuracy checker (billed = mock's exact usage); idempotency (settle twice).
- **Phase**: 4–5.

### M11 `store`: the persistent state

- **Responsibility**: PostgreSQL and Redis access, schema, migrations, scripts.
- **Hides**: SQL, connection pools, migration order, Lua script loading.
- **Interface**: small repositories used by `control`, `billing`, `admin`
  (`Keys.All(ctx)`, `Ledger.Append(ctx, entries)`, `Accounts.Credit(...)`); Redis scripts as typed functions.
- **Inside**: `pgx` pool, hand-written SQL (D-32), embedded migration files applied in order with a
  version table; Redis via `go-redis`, scripts loaded with `SCRIPT LOAD` and called with `EVALSHA`.
- **State and concurrency**: connection pools (safe for concurrent use).
- **Knobs**: none.
- **Failure**: errors wrapped with context; callers decide policy.
- **Tests**: integration tests against real PostgreSQL and Redis in Docker; migrations up and down.
- **Phase**: 4.

### M14 `journal`: the memory of every request

- **Responsibility**: keep a full record of every request, never lose one, never block a request.
- **Hides**: record format, batching, compression (gzip), encryption (AES-GCM), segment rotation,
  overflow handling.
- **Interface**: `journal.Submit(rec *Record)` (never blocks); `journal.Run(ctx)`; metrics.
- **Inside**: finalizer builds the record from `RequestContext` (+ request and response bodies) and
  sends it on a bounded channel; one writer goroutine batches, compresses, encrypts, appends to the
  current segment, `fsync`s per batch; when the channel is full, records go to an overflow file;
  if that fails too, the gateway stops admitting (architecture §9.2).
- **State and concurrency**: channel (pipeline: many producers, one consumer).
- **Knobs**: `journal` (off · async segments), for E11.
- **Failure**: disk slow → backlog metric; disk failing → stop admitting, never silent loss.
- **Tests**: kill -9 under load (every acknowledged request present); E11 cost.
- **Phase**: 8.

### M15 `telemetry` + `observe`: the numbers (basic form built, step 1.6)

- **Responsibility**: live metrics and the request log, free on the hot path; one place decides what
  is recorded about a request.
- **Hides**: metric storage, labels, exposition format, log files, rotation, retention.
- **Interface**: `telemetry.NewRegistry()`; `Counter`, `CounterVec.With`, `Gauge`, `GaugeFunc`,
  `Histogram(Vec)` with fixed buckets; `Handler()` writes Prometheus text; `NewRequestLog(dir, queue,
  keepDays, now, reg)` with `Write` (never blocks) and `Close`. `observe.New(reg, log, clock, stages).Done(rc)`.
- **Inside**: one atomic per counter and per histogram bucket; bucket edges at the service promise
  (TTFT 2 s, TPOT 33 ms) so "share within the promise" is an exact count; no per-key labels; the request
  log is a bounded queue drained by one writer into daily files, finished days gzipped (appending, never
  truncating), 14 days kept; `observe` derives TTFT, TTFB, TPOT, overhead and stage times from the marks.
- **State and concurrency**: atomics; a read-write lock only where label sets are created and where
  `Close` must exclude late writes (BUG-9).
- **Failure**: none on the hot path; a full log queue drops and counts.
- **Tests and numbers**: exposition golden file, concurrent observation and label creation, rotation,
  restart and pruning, write-after-close; `Observe` 3.5 ns, 0 allocations.
- **Phase**: 1 (basic, built), 9 (full: hourly rollups, D-34).

### M12 `admin`: the control panel (also the agent interface, D-33)

- **Responsibility**: let the owner (and agents) manage keys, accounts, prices, channels, routing,
  guard settings, and look up requests.
- **Hides**: storage details and authorization of admin actions.
- **Interface**: REST on the private listener (product.md §2.3), admin token; `cmd/gatewayctl` CLI.
- **Inside**: handlers over `store`; every write appends to the audit log; changes trigger a
  `control` reload.
- **Knobs**: none.
- **Failure**: admin listener down does not affect the data plane.
- **Tests**: every endpoint scripted; audit log complete.
- **Phase**: 6.

## 5. Tools (outside the request path)

| Tool | Role | Status |
|---|---|---|
| `tools/mockllm` | simulated vLLM backends, calibrated (D-38) | done |
| `tools/loadgen` | open-loop load, traces, standard workloads, report (D-45); abusive profiles in step 7 | built 2026-11-25 |
| `tools/loadgen/cmd/experiment` | runs variants on the same trace and seed, capacity search, tables | built 2026-11-25 |
| `cmd/sim` | drives router policies with the mock's engine in virtual time | phase 3 |
| compare harness | new-api head-to-head | phase 10 |

## 6. Is each module deep? (design.md P1)

| Module | Interface size | Hidden inside |
|---|---|---|
| server | 2 calls | three listeners, timeouts, limits, IP trust, drain |
| protocol | 5 functions | JSON layout, SSE framing, error formats, future protocols |
| proxy | 1 stage | pooling, headers, relay, 6 timeouts, usage, mid-stream errors, retries |
| router | 4 small policy interfaces | filtering, ledger, scoring, P2C, affinity, queue, spill |
| limiter | 2 methods | algorithms, Lua, leases, fallback |
| billing | 2 + 2 methods | prices, estimation, 3 strategies, ledger, idempotency |
| journal | 1 call | format, batching, compression, encryption, overflow, durability |
| telemetry | handles + 1 handler | storage, exposition |

## 7. What the owner should be able to explain per module

| Module | The two-minute explanation covers |
|---|---|
| server | why per-phase timeouts; how client IP is trusted; how shutdown keeps streams |
| protocol | why the body is forwarded as received; how SSE events are found; error contract |
| proxy | what one stream costs; how cancellation reaches vLLM; why retries stop at the first byte |
| router | why prefill tokens; fresh vs stale signals; why P2C; affinity bound; admission vs spill |
| limiter | reserve-before vs count-after; one round trip; what happens when Redis is down |
| billing | the hot-account problem and the three strategies; idempotency; reconciliation |
| journal | how nothing is lost and nothing blocks |
| telemetry | why atomics and fixed buckets; what each latency number means |
