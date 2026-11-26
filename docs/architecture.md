# Architecture

Full feature list with priorities and phases: [features.md](features.md). Product surfaces: [product.md](product.md).

## 1. Goal and non-goals

Goal: one public entry point that accepts OpenAI-compatible requests (`/v1/chat/completions`,
`/v1/models`), sends each one to the best upstream, streams the answer back, and survives
real, uncontrolled public traffic.

Non-goals: model quality, training, a web UI, multi-region deployment.

## 2. Picture

```
                 public traffic
                       │
              ┌────────▼────────┐
              │  1. Ingress     │  TLS, connection limits, request size limits, parse & validate
              ├─────────────────┤
              │  2. Guard       │  identity, quotas, token-aware rate limit, abuse detection (§6)
              ├─────────────────┤
              │  3. Scheduler   │  choose an upstream (§5), admission control, queueing
              ├─────────────────┤
              │  4. Proxy       │  SSE relay, retries before first byte, cancellation, timeouts
              └───┬────┬────┬───┘
                  │    │    │
            vLLM-1 vLLM-2 vLLM-3      third-party A / B (fill-in, budget-capped)
                  ▲    ▲    ▲               ▲
              ┌───┴────┴────┴───────────────┴───┐
              │  Control plane (background)      │  scrape /metrics, health checks,
              │                                  │  circuit breakers, config reload, budgets
              └──────────────────────────────────┘
              Observability: Prometheus metrics, per-stage timings, structured logs, pprof
```

Each layer is a package with one job and a narrow interface; principles, knobs and baselines in design.md. The request path never blocks
on the control plane: the control plane publishes snapshots (atomic pointer swap) that the
scheduler reads lock-free.

## 2a. Repository layout (code and files)

One Go module (`github.com/Vist233/tracer`) for the gateway and its tools; the mock is a separate module (D-38).
Dependencies point inward (module-design.md §2); stages never import each other.

```
tracer/
├── cmd/                         binaries: only wiring, no logic
│   ├── gateway/                 the server: composition root (config → modules → stages → listeners)        [built]
│   ├── tracerctl/              admin CLI over the admin REST API (also usable by agents)
│   ├── migrate/                 applies database migrations (also run by gateway at start, optional)
│   ├── experiment/              runs variants on the same trace and seed; ablation tables
│   └── sim/                     discrete-event simulator: router policies + the mock's engine
├── internal/
│   ├── jsonscan/                leaf: one-pass validating JSON scanner (fields and positions, no decoding)   [built]
│   ├── protocol/                OpenAI request scan, splice rewrite, SSE reader, event classification, errors [built]
│   ├── reqctx/                  RequestContext and the fact types every stage shares                         [built]
│   ├── pipeline/                runs stages in order, times them, runs finalizers                           [built]
│   ├── parse/                   the parse stage (body → facts)                                              [built]
│   ├── server/                  listeners, timeouts, caps, request ids, client IP, drain                    [built]
│   ├── auth/                    API key → principal (account, key settings)
│   ├── guard/                   identity within a key, abuse signals and scores, banned words, content sampling
│   ├── limiter/                 RPM / TPM / concurrency: Redis Lua, local fallback
│   ├── billing/                 prices, estimator, reservation strategies, settlement, ledger, cloud cost and budgets
│   ├── router/                  filters, split, pick, affinity, admission queue, in-flight ledger
│   ├── proxy/                   upstream transports, relay loop, timers, keep-alive, usage; retries later  [built]
│   ├── upstream/                channels, cloud endpoints, key pools, parameter and thinking mapping
│   ├── control/                 background loops: scrape vLLM, health, config reload; publishes snapshots
│   ├── journal/                 full request records: async writer, gzip, AES-GCM, segments, overflow
│   ├── telemetry/               counters, histograms, Prometheus text, request log                          [built]
│   ├── observe/                 finished request → metrics + one log line (single place)                   [built]
│   ├── admin/                   admin REST handlers, audit log
│   ├── store/                   PostgreSQL (pgx, hand-written SQL), Redis (go-redis, scripts)
│   ├── config/                  static configuration: types, defaults, validation                            [built]
│   ├── clock/                   injectable clock and random source (determinism, tests)                      [built]
│   └── archtest/                test that enforces the import rules (and a Makefile dry run)                 [built]
├── migrations/                  numbered SQL files (up/down), embedded into the binary
├── scripts/                     e2e.sh, bench.sh [built]; redis/ Lua scripts later (embedded into the binary)
├── bench/                       saved benchmark baselines per step (no machine details)                      [built]
├── configs/                     example configs (no secrets): tracer.example.json, variants/*.json
├── deploy/                      systemd unit, docker-compose for PostgreSQL + Redis, backup script, logrotate
├── traces/                      recorded workloads for experiments (lengths and timing, no content)
├── results/                     experiment outputs: config copy, commit, metrics, tables (no personal data)
├── tools/mockllm/               simulated vLLM backends (separate module)
└── docs/                        design documents and phase briefs
```

## 2b. Pipeline and state ownership

Every request flows through the same ordered stages, each a small type with one method. A failing
stage ends the request with a typed error; every stage writes its facts into the `RequestContext`,
which becomes the journal record at the end.

```
parse → authenticate → guard(limits, score) → estimate tokens → reserve credit
      → route(filter, score, queue) → proxy(stream, retry-before-first-byte)
      → settle → journal + metrics
```

| State | Owner | Where it lives | Hot-path access |
|---|---|---|---|
| keys, accounts, prices, channels, routing policies | PostgreSQL (source of truth) | cached in memory, refreshed by `control/` | atomic snapshot read, no I/O |
| balances and reservations | billing strategy | PostgreSQL row / Redis / local lease | one write per request (strategy-dependent) |
| rate-limit counters | limiter | Redis (shared), local fallback | one Redis round trip, pipelined |
| backend load (running, waiting, KV, prefill tokens) | router + control | memory: local in-flight counts + scraped metrics | lock-free |
| abuse scores per identity | guard | memory (sharded maps), periodic Redis sync later | lock-free/sharded |
| ledger, usage rollups | billing | PostgreSQL | async |
| journal | journal | encrypted segment files | async channel, never blocks |

## 3. Request lifecycle

1. Accept connection; enforce header/body size limits and read timeouts.
2. Parse the request; reject malformed JSON, unknown models, `max_tokens` over the cap.
3. Estimate cost: `input_tokens` (fast tokenizer or byte-based estimate) + `max_tokens`.
4. Authenticate the gateway key (no anonymous access, D-26); check global gates; check key / IP /
   model limits and reserve (one Redis call); reserve credit; run abuse scoring. Outcome: allow,
   degrade, throttle, reject. Exact order and every limit: controls.md §2–§5.
5. Scheduler picks an upstream and a fallback list. If nothing can admit the request, it waits
   in a bounded queue with a deadline, then gets `429` with `Retry-After`.
6. Proxy opens the upstream stream. Before the first byte it may retry on another upstream;
   after the first byte it may not (the client has already seen output).
7. Relay SSE chunks, flushing each one. Count output tokens from the stream (`usage` when present).
8. On client disconnect, cancel the upstream request immediately (context propagation), so
   the GPU stops working for someone who left.
9. Settle: refund or charge the token reservation with real usage, record metrics, cost, trace.

## 4. Upstreams

All upstreams speak the OpenAI chat protocol. Each has a static description and live state:

| Field | Self-hosted (vLLM) | Third-party |
|---|---|---|
| capacity signal | `/metrics`: running, waiting, KV cache usage | gateway-side in-flight count, provider 429s |
| max context | configured `max-model-len` (200K, D-25) | provider limit (e.g. 128K–1M) |
| cost | ~0 marginal | per input/output token |
| budget | none | none unless set; public use limited by user balance (D-51) |
| priority | primary | fill-in |

Upstream API keys live only in the gateway's environment. They are never sent to clients, never
logged, never in the repository.

## 5. Scheduling

> Placement follows [allocation.md](allocation.md) (D-51): one table, criteria in order. §5.1 to §5.3 below are the earlier design, kept for the reasoning; where they differ, allocation.md wins.

### 5.1 Routing rules (in order)

1. **Hard constraints**: model alias must match; `input_tokens + max_tokens` must fit the
   upstream's context; the upstream's breaker must not be open; third-party budget must remain.
2. **Primary first**: among self-hosted upstreams that pass, pick by score (5.2). If the best
   score is under the saturation threshold, send it there.
3. **Spill over**: when every self-hosted upstream is saturated, or the request is too long for
   them, choose a third-party upstream by `cost × expected latency`, subject to its budget.
4. **Queue or shed**: if nothing admits the request, queue with a deadline; past the deadline, `429`.
5. **Class of traffic**: requests flagged by the guard (§6) are routed to self-hosted only
   (never spend third-party budget on suspicious traffic), with lower priority.

### 5.2 Score for a self-hosted backend

```
load  = in-flight prefill tokens / prefill rate      (local, always fresh)
      + w1 * running streams / stream limit          (local)
      + w2 * waiting + w3 * kv_cache_usage           (scraped, a few hundred ms old)
saturated when the backend's admission limit is reached (controls.md §4; O-3)
```

Measured on A100 (inference-serving/docs/results.md): one 8K-token request costs about as much as
16 short ones, and the backend is prefill-bound, not memory-bound. So the main load term is
**in-flight prefill tokens** (estimated input tokens sent but not yet past their first output token),
not request counts. Each term and the picker itself are knobs (design.md §4), compared in E3.

- `inflight` comes from the gateway (always fresh); `waiting` and `kv_cache_usage` come from
  scrapes (a few hundred ms old). The mix is the lesson: local counts are fresh but partial,
  scraped values are complete but stale.
- Use **power of two choices** (sample two healthy backends, take the lower score) rather than
  a global argmin, so a stale snapshot does not send a burst to one backend.

### 5.3 Prefix affinity (v1, phase 3b, D-36)

Requests sharing a long prefix (same system prompt, same conversation) are faster on the backend
that already holds that prefix in its cache. Hash the first N tokens (or the conversation id)
with consistent hashing to a preferred backend, and follow the preference only while that
backend's load is within a margin of the best. Measure prefix-cache hit rate before and after.

### 5.4 References from mature serving stacks

These systems route requests across vLLM replicas; read their designs before building §5:

- vLLM production-stack router: round-robin, session affinity, prefix-aware routing.
- llm-d inference scheduler (Gateway API Inference Extension): filters and scorers over queue depth,
  KV-cache usage and prefix-cache hits.
- NVIDIA Dynamo KV router: routes by KV-cache overlap and worker load.

Our scheduler differs in one way they do not cover: spill-over to paid third-party APIs under a budget.

## 6. Abuse detection

Public, uncontrolled traffic needs a detector. It runs in the guard layer, must cost
microseconds on the hot path, and must explain every decision (a reason code per action).

### 6.1 Identity

- Every request carries a gateway key (no anonymous access, D-26); the open run hands out a key with
  a quota, shared by many people. So identity is two-level: the key, and within it the client IP
  (IPv4 /32, IPv6 /64) plus a coarser bucket (IPv4 /24, IPv6 /48) to catch rotation.
- Client IP from `CF-Connecting-IP`, trusted only from Cloudflare's IP ranges (D-14, D-20).

### 6.2 Signals (cheap, per request)

| Signal | Method | Catches |
|---|---|---|
| request rate | sliding-window counters per identity and per subnet | floods |
| token rate | token bucket on estimated tokens | few huge requests |
| burstiness | EWMA of rate, z-score against that identity's own history | sudden spikes |
| duplicates | SimHash of the normalized prompt; count near-duplicates in a time window (Hamming distance ≤ 3) | scripted repetition, replay |
| shape | input length, `max_tokens` always at the cap, `n` > 1, no `stream` with long outputs | cost amplification |
| concurrency | open streams per identity | connection hogging |
| behaviour | client disconnects early and repeatedly; many 4xx | probing, broken bots |

### 6.3 Content (slower, off the hot path)

- Fast path, synchronous: a small keyword and regex set for clearly unacceptable content;
  hit means reject.
- Slow path, asynchronous: sample requests to a small guard classifier (a small safety model on
  the self-hosted fleet). Its verdict updates the identity's score for future requests; it does
  not delay the current one.

### 6.4 Decision

Signals combine into a score per identity with exponential decay (minutes-scale half-life):

| Score | Action |
|---|---|
| low | allow, any upstream |
| medium | self-hosted only, lower priority, smaller `max_tokens` cap |
| high | throttle (`429` with `Retry-After`) |
| very high | block identity / subnet for a cooling period |

Thresholds are configuration, tuned from the logs of each open run. Every action is a metric
(`guard_action_total{action,reason}`), so the detector itself can be evaluated.

## 7. Failure handling

- **Timeouts** per phase: connect, time to first byte, idle gap between chunks, total.
- **Circuit breaker** per upstream: open on consecutive failures or error rate; half-open probe.
- **Retries** only before the first byte, with a budget (retries ≤ 10% of requests) to avoid
  retry storms.
- **Backpressure**: bounded queues everywhere; when a client reads slowly, the per-stream buffer
  is bounded and the stream is cut rather than buffering without limit.
- **Graceful shutdown**: stop accepting, let open streams finish up to a deadline, then cancel.
- **Kill switch**: one config flag turns off third-party spill-over; another disables the shared open-run key.

## 8. Observability

- Metrics: requests, TTFT, time per output token, end-to-end latency, tokens in/out, queue depth
  and wait time, upstream share, cost per upstream, breaker state, guard actions, goroutines, GC.
- Traces: no OpenTelemetry SDK in v1 (D-32); per-stage timings and the routing reason are fields of the journal record.
- Logs: structured, one line per request (operational log, no prompt text). The full record of
  every request, including prompt and answer, goes to the request journal (§9).
- Profiling: `pprof` on an internal-only port.

## 9. Request journal (owner decision: keep everything)

Every request is recorded in full: what came in, what went out, and every detection signal and
decision about it. This is the raw material for tuning the detector, replaying real traffic in load
tests, and the run report.

### 9.1 Record (one per request, JSON)

| Group | Fields |
|---|---|
| identity | request id, gateway instance, time received, client IP, subnet buckets, gateway key id, user agent, headers (minus secrets) |
| input | full request body as received (messages, parameters), estimated input tokens |
| guard | every signal value (rates, z-score, SimHash and duplicate count, shape flags, open streams), identity score before and after, action, reason codes, keyword-filter hits |
| routing | candidate upstreams with scores, chosen upstream and reason, fallback attempts and their errors, queue wait |
| output | full response text (assembled from the stream), reasoning text if any, finish reason, usage (input/output tokens), cost |
| timing | received, admitted, first upstream byte, first client byte, finished; TTFT, TPOT, total |
| end | outcome (completed, client disconnected, upstream error, rejected), HTTP status |
| later | asynchronous classifier verdict, joined by request id as a second record type |

Rejected and throttled requests are recorded too (input + guard + reason), since they are the
detector's evidence.

### 9.2 Writing without slowing the hot path

- The proxy builds the record while streaming (appending chunks to a pooled buffer) and hands the
  finished record to a journal writer through a channel. The request never waits on disk.
- The journal writer batches records into append-only segment files, compressed (gzip from the standard library, D-32), rotated by
  size and hour, with an fsync per batch.
- Nothing is dropped. When the channel fills (disk slower than traffic), records spill to an
  overflow file instead of being discarded; a metric reports the backlog, and if even that fails,
  the gateway stops admitting new requests rather than losing records silently. Loss is visible:
  `journal_records_written_total`, `journal_backlog`, `journal_errors_total`.
- Segments are later loaded into an analysis store (Parquet files or ClickHouse) for queries.

### 9.3 Where and how it is kept

- Stored on the gateway server's data disk, **outside every repository**; copied off the server
  after each run.
- Records contain strangers' prompts, answers and IP addresses: encrypted at rest, readable only
  by the owner, never published or committed. Upstream keys and client keys are never written
  (key ids only).
- Retention period: owner decision (O-7).

## 10. Open exposure run (planned)

The owner plans to expose the gateway publicly for about 8 hours to get real concurrency.
Preconditions before opening:

- Only the gateway port is open, and only to Cloudflare's IP ranges; SSH, `/metrics`, `pprof` and the
  vLLM ports stay private (the vLLM servers bind to the private network only).
- Third-party budget hard cap for the run is configured and tested; kill switch tested.
- Guard enabled in at least observe mode (score and log, act only on high scores).
- Dashboards running; request journal (§9) writing and verified with a test request.
- After the run: export metrics and guard decisions, write a short report (peak concurrency,
  latency percentiles, upstream share, cost, what the detector caught and missed).

## 11. Go-specific notes

- `net/http` server with explicit `ReadHeaderTimeout`, `MaxHeaderBytes`; HTTP/1.1 and h2.
- Custom proxy instead of `httputil.ReverseProxy`, to control SSE parsing, token counting,
  retries before first byte and cancellation. One shared `http.Transport` per upstream with
  tuned `MaxIdleConnsPerHost`, `IdleConnTimeout`, `ResponseHeaderTimeout`.
- `http.ResponseController` for flush and per-write deadlines.
- Lock-free hot path: `atomic.Pointer` snapshots, sharded counters; `sync.Pool` for buffers.
- Watch goroutine counts per stream; every goroutine owns a context that ends with the request.
