# Module design

The whole gateway, module by module: what each one is responsible for, what decision it hides, its
interface, how it works inside, its state and concurrency, its knobs, how it fails, and how it is
tested. Principles: [design.md](design.md). Limits and timers: [controls.md](controls.md).
Status of each module: [modules.md](modules.md). Written 2026-11-23, before any gateway code.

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
cmd/*  ──►  server, pipeline, all stage packages, control, admin, store, telemetry, config
stage packages (auth, guard, limiter, billing, router, proxy)  ──►  reqctx, protocol, telemetry, ports
pipeline  ──►  reqctx, protocol, telemetry
control   ──►  reqctx (snapshot types), store, telemetry
adapters (store, upstream)  implement ports; imported only by cmd/*
leaf packages: protocol, telemetry, config, clock  (import nothing internal); reqctx imports only protocol
exact table: internal/archtest/imports_test.go (a new package must be added there)
```

- **Stages never import each other.** They communicate only through `RequestContext` fields, whose
  types live in the leaf package `reqctx`. This prevents import cycles and keeps every stage
  replaceable (a knob) without touching the others.
- **Interfaces ("ports") sit only at the edges**: upstream HTTP, PostgreSQL, Redis, journal sink,
  clock, randomness. Each has a real adapter and a test double.
- A test (`internal/archtest`) parses the import graph and fails on a forbidden edge.

## 3. The shared record: `reqctx.RequestContext`

```go
package reqctx

type RequestContext struct {
    ID        string        // gateway-generated, 128-bit hex: idempotency and ledger key (P1-6)
    ClientID  string        // client's x-request-id, echoed as x-client-request-id
    Variant   string        // experiment variant id (design.md P7)
    ClientIP  netip.Addr    // from CF-Connecting-IP, trusted only from Cloudflare ranges
    Marks     Marks         // monotonic timestamps, controls.md §8
    StageTime [NumStages]time.Duration

    Req       *Request      // parsed fields + original body bytes (protocol)
    Principal *Principal    // key, account, key settings (auth)
    Identity  Identity      // key + IP + subnet buckets (guard)
    GuardVerdict Verdict    // allow / degrade / throttle / block + reasons (guard)
    Estimate  Estimate      // input tokens, max output tokens (billing estimator)
    Limits    LimitResult   // which limits were checked, remaining, reservation handle (limiter)
    Credit    CreditHold    // reserved amount and strategy handle (billing)
    Route     Decision      // target, fallbacks, reason, queue wait (router)
    Outcome   Outcome       // status, usage, finish reason, error class (proxy)

    finalizers []func(*RequestContext)  // run in reverse at the end
}

func (rc *RequestContext) OnFinish(f func(*RequestContext))
```

Why one record: every fact about a request is in one place, so the finalizers, the metrics and
the journal record (architecture §9) are all built from it, and nothing is computed twice.

```go
package pipeline

type Stage interface {
    Name() string
    Run(ctx context.Context, w http.ResponseWriter, rc *reqctx.RequestContext) error // *protocol.Error ends the request
}

type Pipeline struct{ stages []Stage }               // order fixed in cmd/gateway
func (p *Pipeline) Serve(w http.ResponseWriter, r *http.Request, rc *reqctx.RequestContext)
```

`Serve` times every stage into `StageTime`, stops at the first error, writes the error in the
protocol format, then runs the finalizers. The proxy stage is the last and writes the response itself.

## 4. Modules

Each card: **Responsibility · Hides · Interface · Inside · State and concurrency · Knobs ·
Failure · Tests and numbers · Phase**.

### M1 `server`: the front door

- **Responsibility**: accept HTTP safely and hand each request to the pipeline.
- **Hides**: listener setup, timeouts, size limits, Cloudflare trust, shutdown order.
- **Interface**: `server.New(cfg, publicHandler, adminHandler, opsHandler) *Server`; `Run(ctx) error`.
- **Inside**: three `http.Server`s (public, admin, ops) with `ReadHeaderTimeout`, `MaxHeaderBytes`,
  body limit (`http.MaxBytesReader`), idle timeout. A thin wrapper creates the `RequestContext`:
  generates `ID`, reads `x-request-id`, resolves `ClientIP` (only from Cloudflare ranges in
  production), sets `x-request-id` on the response, recovers panics into a 500. Shutdown: stop
  accepting, wait for open streams up to the drain deadline (30 s), then cancel them.
- **State and concurrency**: none of its own; `net/http` gives each request a goroutine.
- **Knobs**: none (infrastructure).
- **Failure**: header or body too large → 431/413; slow client → connection closed by the read
  timeouts; panic in a handler → 500 for that request only.
- **Tests**: slowloris and huge-body tests; panic recovery; drain with open streams.
- **Phase**: 1.

### M2 `protocol`: the language

- **Responsibility**: understand the OpenAI wire format just enough, and speak errors and SSE.
- **Hides**: JSON layout, SSE framing, error format, future protocols (Anthropic `/v1/messages`,
  Responses API) behind the same internal `Request`.
- **Interface**:
  ```go
  func ParseChat(body []byte) (*reqctx.Request, error)         // decodes only needed fields, keeps body
  func (r *Request) Rewrite(opts RewriteOpts) []byte            // minimal edits: model id, include_usage
  type SSEReader struct{...}; func (s *SSEReader) Next() (Event, error)   // one event at a time
  type Error struct{ Status int; Code, Message, Param string }
  func WriteError(w http.ResponseWriter, e *Error)              // OpenAI error JSON
  func StreamError(w io.Writer, e *Error)                       // error as an SSE event (P1-5)
  ```
- **Inside**: `ParseChat` decodes into a small struct (`model`, `stream`, `stream_options`,
  `max_tokens`, `max_completion_tokens`, `n`, `messages` as raw JSON) and keeps the original bytes;
  the body is forwarded as received unless a rewrite is needed (P1-7). `SSEReader` reads with a
  pooled buffer, splits on blank lines, bounds the event size (1 MB), recognises `[DONE]`, usage
  events and error events without decoding token chunks.
- **State and concurrency**: stateless; buffers from `sync.Pool`.
- **Knobs**: none.
- **Failure**: malformed JSON → 400 `invalid_request`; oversized SSE event → upstream error.
- **Tests**: table tests (events split across reads, CRLF, comments, long lines), fuzz both parsers.
- **Phase**: 1.

### `pipeline` and `reqctx`: the skeleton

- **Responsibility**: run the stages in order, time them, end requests cleanly, run finalizers.
- **Hides**: stage ordering mechanics, timing, error-to-response mapping.
- **Interface**: §3.
- **Inside**: a loop over stages; per-stage `time.Since`; finalizers in reverse with `defer`
  semantics (they run even after a panic recovered by `server`).
- **State and concurrency**: one `RequestContext` per request, owned by its goroutine; never shared.
- **Knobs**: which implementation fills each stage (design.md §4) is decided in `cmd/gateway`.
- **Tests**: finalizers always run (error in any stage, panic, client cancel); stage timings sum
  to the total within 1%.
- **Phase**: 1.

### M3 `proxy`: the relay

- **Responsibility**: send the request to the chosen upstream and stream the answer back.
- **Hides**: HTTP client details, connection pooling, header hygiene, relay loop, per-phase
  timeouts, mid-stream errors, usage interception, retry before the first byte.
- **Interface**: it is the last stage: `proxy.Stage{Transports, Clock}.Run(ctx, rc)` writes the
  response; `rc.Outcome` gets status, usage, finish reason, error class; `rc.Marks` get
  `UpConn`, `UpFirst`, `ClFirst`, `UpLast`, `ClLast`.
- **Inside**:
  1. Build the upstream request from `rc.Route.Target` (base URL, credentials, model mapping from
     `upstream`), with the client's context; copy safe headers only.
  2. One `http.Transport` per upstream: 1,024 idle connections, 90 s idle timeout, 3 s dial,
     15 s response-header timeout (P1-2, P1-8).
  3. Before the first byte: on connect error or 5xx, try the next target in `rc.Route.Fallbacks`
     (phase 3; retry budget ≤ 10%).
  4. Relay loop in the handler goroutine: `SSEReader.Next()` → write bytes → flush; per write a
     30 s deadline via `http.ResponseController`; an idle timer (60 s) and a first-token timer
     (120 s) cancel the upstream context when they fire.
  5. Usage event: recorded in `rc.Outcome.Usage`; dropped before the client if the client did not
     ask for it (P1-7). Without usage, tokens are counted from the stream (fallback).
  6. Error after the first byte: write an SSE error event, close (P1-5).
  7. Client gone: the context is cancelled, the upstream request closes, vLLM aborts.
- **State and concurrency**: transports are shared (safe for concurrent use); everything else is
  per request. No extra goroutine per stream.
- **Knobs**: `retry` (none · before first byte with budget).
- **Failure**: mapped to 502 `upstream_error` / 504 `upstream_timeout` before the first byte;
  SSE error event after.
- **Tests**: end-to-end against `mockllm` and an in-process fake: stream, non-stream, upstream
  error, cut, stall, client cancel at random points (100% upstream cancelled), 2,000 streams
  without goroutine leaks; E1 added latency, E2 memory per stream.
- **Phase**: 1 (retry in 3).

### M5 `upstream`: the channels

- **Responsibility**: describe every upstream and adapt requests to it.
- **Hides**: provider differences: base URLs, auth headers, model ids, parameter names
  (`max_tokens` ↔ `max_completion_tokens`), thinking flags (`reasoning_effort`, `thinking`,
  `chat_template_kwargs.enable_thinking`), capability limits, several API keys per provider.
- **Interface**:
  ```go
  type Channel struct{ ID, Kind string; BaseURL string; Models map[string]string; Caps Capabilities; ... }
  func (c *Channel) Prepare(req *reqctx.Request) (body []byte, header http.Header, err error)
  type KeyPool interface{ Pick() (key string, release func(status int)) }   // cooldown on 429
  ```
- **Inside**: one OpenAI-compatible adapter plus a per-channel mapping table (data, not code);
  capabilities discovered from vLLM `/v1/models` where possible; key pool rotates keys and cools a
  key down after a provider 429.
- **State and concurrency**: channel list in the config snapshot (`atomic.Pointer`); key-pool state
  behind a small mutex per channel.
- **Knobs**: none (data-driven).
- **Failure**: no key available → channel not eligible (router sees it).
- **Tests**: mapping tables per provider (golden bodies); key pool cooldown.
- **Phase**: 3.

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

### M15 `telemetry`: the numbers

- **Responsibility**: live metrics and logs, cheap on the hot path.
- **Hides**: metric storage, label handling, exposition format, log setup.
- **Interface**: `telemetry.NewCounter(name, labels...)`, `NewHistogram(name, buckets, labels...)`
  return handles; `Observe`/`Inc` are atomics; `telemetry.Handler()` writes Prometheus text;
  `slog` logger with one line per request.
- **Inside**: handles are created once per label combination (no map lookup per request);
  histograms have fixed buckets with one atomic counter each; the variant label is set at start.
- **State and concurrency**: atomics only.
- **Knobs**: none.
- **Failure**: none on the hot path (no I/O).
- **Tests**: exposition format golden test; concurrent observe under `-race`.
- **Phase**: 1 (basic), 9 (full).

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
| `cmd/loadgen` | open-loop load, length distributions, many keys and IPs, abusive profiles | phase 2 |
| `cmd/experiment` | runs variants on the same trace and seed; ablation tables | phase 2 |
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
