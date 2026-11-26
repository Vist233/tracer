# Code map: every planned code file, its module, and what it encapsulates

File-level plan of the gateway (written 2026-11-23, before code; updated as files are created).
Module design: [module-design.md](module-design.md). Directory tree: architecture.md §2a.
Convention: each package has a `doc.go` (what it hides, its invariants, its knobs) and `_test.go`
files next to the code they test. "Phase" = when the file is first written.

## Leaf packages (import nothing internal)

### `internal/reqctx` — the shared request record (phase 1)

| File | Encapsulates |
|---|---|
| `context.go` | **built**: `RequestContext` (ids, client IP, body and its release, parsed request, upstream, response progress, `Outcome`), `OnFinish` / `Finish` |
| `marks.go` | **built**: `Marks` (monotonic offsets `Recv` … `UpContent`, `ClContent` … `Done`) and TTFT, TTFB, TPOT, queue wait |
| `facts.go` | phase 4+: `Principal`, `Identity`, `Verdict`, `Estimate`, `LimitResult`, `CreditHold`, `Decision` (added with each stage) |
| `snapshot.go` | phase 3: `WorldSnapshot` published by `control` |

### `internal/jsonscan` — the scanner (phase 1, D-42)

| File | Encapsulates |
|---|---|
| `scan.go` | single-pass validating JSON scanner (pull style): full grammar check, values and byte positions on request, escaped keys unescaped, depth bound; `Valid`, `Unescape` |

### `internal/protocol` — wire formats (phase 1)

| File | Encapsulates |
|---|---|
| `chat.go` | `ParseChat`: one scan validates the whole body and records `model`, `stream`, `stream_options`, output limit, `n`, `logprobs`, message structure, and the byte positions needed for edits; duplicate fields rejected; null optional fields mean not set |
| `rewrite.go` | `Apply`: splice edits at recorded positions (replace if the key exists, insert if not); no copy when nothing changes |
| `sse.go` | `SSEReader` (event boundaries only, any line ending, size bound, `[DONE]`, raw bytes kept for forwarding), `StreamError` (P1-5) |
| `chunk.go` | `ClassifyChunk`: structural scan of an event's (or a response's) top-level `usage`, `choices`, `error` |
| `errors.go` | `Error{Status, Code, Message, Param, RetryAfter}`, the stable code list (P1-1), `WriteError`, constructors |
| `models.go` | `/v1/models` response shape |

### `internal/telemetry` — numbers and logs (phase 1)

| File | Encapsulates |
|---|---|
| `metric.go` | registry; `Counter`, `Gauge`, `GaugeFunc`, `CounterVec` handles on atomics; label sets created on first use |
| `histogram.go` | fixed-bucket histogram, one atomic per bucket, `Within(edge)`; bucket sets with edges at the promise |
| `expose.go` | Prometheus text exposition written by hand (`/metrics`) |
| `requestlog.go` | queue + one writer, daily files, gzip of finished days (append), 14-day pruning, drops counted, safe late writes |
| (`slog.go`) | not needed: `cmd/gateway` sets up `log/slog` in two lines |

### `internal/config` — static configuration (phase 1)

| File | Encapsulates |
|---|---|
| `config.go` | config types and defaults: listeners, timeouts incl. keep-alive, limits (body and response derived from the context), trusted proxies, upstream, estimate divisors, request log |
| `load.go` | JSON over defaults (unknown fields rejected), secrets from the environment, `Derive` |
| `validate.go` | reject impossible configs at start (with the field name) |

### `internal/clock` — determinism (phase 1)

| File | Encapsulates |
|---|---|
| `clock.go` | `Clock` interface (`Now`, `Since`, `NewTimer`), real and fake implementations; seeded random source |

## The skeleton

### `internal/pipeline` (phase 1)

| File | Encapsulates |
|---|---|
| `pipeline.go` | `Stage` interface and `Serve`: run stages in order, time each, stop at the first error, write the error, run finalizers in reverse even after panics |

### `internal/server` (phase 1)

| File | Encapsulates |
|---|---|
| `server.go` | three HTTP/1.1 `http.Server`s (public, admin, ops), timeouts and limits, `Start`, `Shutdown` (drain), `Err` (listener failure) |
| `middleware.go` | hop 1 order: route → draining → open-request cap (CAS) → id and client IP → body → handler; panic recovery; `trackingWriter` |
| `id.go` | time-ordered 128-bit request id (48-bit ms + 80 random bits, D-41); client id sanitizing |
| `body.go` | body read under the size limit, a real-time read deadline and the global body budget; `casAdd` (never passes a limit, BUG-10) |
| `clientip.go` | client IP from `CF-Connecting-IP` only when the peer is in Cloudflare's ranges (list loaded from config) |
| `ops.go` | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/` on the ops listener |

## Request-path stages

### `internal/parse` (phase 1)

| File | Encapsulates |
|---|---|
| `stage.go` | the parse stage: `ParseChat` → `rc.Req`; non-stream logprobs refused (D-44) |

### `internal/observe` (phase 1)

| File | Encapsulates |
|---|---|
| `observe.go` | the one place that turns a finished request into metrics and a request-log line |

### `internal/proxy` (phase 1; a sender since 3.1)

| File | Encapsulates |
|---|---|
| `stage.go` | the proxy stage, the cancellation tree, `Timeouts`, `Metrics`, the phase timer |
| `transport.go` | `Upstream`: one `http.Transport` per upstream (dial 3 s, 1,024 idle, 90 s idle, compression off, no redirects, P1-8) |
| `headers.go` | the upstream header whitelist; stream response headers |
| `relay.go` | streams: wait for headers, keep-alive before the first event (BUG-11), the event loop, write deadlines, mid-stream errors |
| `usage.go` | usage from the upstream, or the estimate in the client's favour when absent (D-43) |
| `nonstream.go` | buffered non-stream answers under the derived limit; the shared `keepAlive` (space for JSON, comment for SSE) |
| `errors.go` | causes on the upstream context; mapping of connect, status, non-stream-reply and stream failures; `sanitize` (key, URL, host) |

### `internal/auth` (phase 4)

| File | Encapsulates |
|---|---|
| `key.go` | key format `sk-<prefix>-<secret>`, generation, SHA-256 hashing, parsing from `Authorization` |
| `stage.go` | lookup in the snapshot, expiry, model allowed; fills `Principal` |

### `internal/guard` (phase 7)

| File | Encapsulates |
|---|---|
| `identity.go` | key + IP (/32, /64) + subnet (/24, /48) identity |
| `signals.go` | per-identity sliding counters, EWMA, z-score, shape flags (sharded maps, decay) |
| `simhash.go` | SimHash of the normalized prompt, near-duplicate counting |
| `words.go` | banned-word filter: Aho-Corasick automaton + compiled regexes, rebuilt on list change, swapped atomically |
| `score.go` | score with decay, thresholds → action (allow, degrade, throttle, block), reason codes |
| `stage.go` | the guard stage; observe vs enforce mode |
| `sampler.go` | content monitoring: sample requests to the async classifier, apply verdicts later (phase 13) |

### `internal/billing` (phases 4–5)

| File | Encapsulates |
|---|---|
| `estimate.go` | `Estimator` knob: bytes ÷ 4 (baseline), tokenizer later; the estimate stage |
| `price.go` | versioned prices (input, cached input, output; reasoning = output), cost of a usage |
| `money.go` | integer money type (micro-units), no floating point in money |
| `strategy.go` | `Strategy` interface (`Reserve`, `Settle`), contract tests shared by all strategies |
| `rowlock.go` | strategy 1: conditional `UPDATE` in PostgreSQL |
| `redislua.go` | strategy 2: reserve in Redis with Lua, ledger written asynchronously |
| `lease.go` | strategy 3: per-instance credit lease in memory, batched refill and return |
| `ledger.go` | append-only ledger entries, idempotency by request id, async batch writer |
| `stage.go` | the billing stage: reserve, finalizer settles with real usage |
| `cloudcost.go` | what we pay providers per request; spend counters per channel; budget checks used by the router |

### `internal/limiter` (phase 4; IP and fair limits in 7)

| File | Encapsulates |
|---|---|
| `limiter.go` | `Limiter` interface (`Reserve`, `Commit`), `Facts`, rate-limit headers |
| `redis.go` | one Lua call for all limits: sliding window (RPM), token bucket (TPM), concurrency leases |
| `local.go` | in-memory token buckets and windows (sharded mutexes): fallback and baseline |
| `lease.go` | local-first variant: per-instance allowance from Redis, batched (O-21) |
| `stage.go` | the limiter stage; finalizer commits real tokens and releases concurrency |

### `internal/router` (phase 3; affinity 3b; fair queuing 7)

Planned files change with allocation.md: one `policy.go` (table and order) instead of split, pick and affinity; `record.go` for decisions.

| File | Encapsulates |
|---|---|
| `facts.go` | routing facts: model, estimated prefill tokens, prefix hash, session id, priority |
| `filter.go` | hard filters: model, context fit, capability, health, budget |
| `split.go` | `Splitter` knob: self-hosted only (baseline), load threshold, length rule, cost |
| `pick.go` | `Picker` knob: round robin, least requests, least prefill tokens, P2C |
| `affinity.go` | `Affinity` knob: prefix-hash LRU map → preferred backend, followed within a load margin |
| `ledger.go` | in-flight accounting per backend (atomics): prefill tokens, streams; must return to zero |
| `admission.go` | `Admission` knob: admit all (baseline) or bounded queue with deadline; waiter channels |
| `fair.go` | deficit round robin between keys and IPs inside the queue (phase 7) |
| `stage.go` | the router stage: filter → split → affinity → pick → admit; writes `Decision`; finalizer releases |

### Placement (step 3.1, built)

| File | What it does |
|---|---|
| `internal/provider/classify.go` | failure → verdict (kind, scope, time); default rests |
| `internal/provider/profile.go`, `profiles/*.json` | profiles: rules, checks, translation |
| `internal/capacity/capacity.go` | leases, rests, probes, rows of failures, per configured channel |
| `internal/route/route.go` | rows, policy seam, plain order |
| `internal/dispatch/dispatch.go` | table, attempts, reload, decision record |
| `internal/store/store.go`, `migrations/*.sql` | PostgreSQL: identity, migrations under an advisory lock, snapshot of keys and prices |
| `internal/store/admin.go` | audited writes: accounts, keys, prices; errors in the store's words |
| `internal/store/money.go` | escrow: grant, flush, give back, heartbeat, release the dead, wanted accounts, credit; every money statement under `locked` |
| `internal/auth/auth.go` | key format, generation, immutable key table, `Who` before the body |
| `internal/admin/admin.go` | REST admin API on the loopback listener |
| `cmd/gatewayctl` | command line over the admin API |

## Background and side modules

### `internal/control` (phase 3; reload from PostgreSQL in 4)

| File | Encapsulates |
|---|---|
| `control.go` | owns the `WorldSnapshot`, `State()`, atomic swap, starts and stops loops |
| `scrape.go` | scrape each vLLM `/metrics`: running, waiting, KV usage, prefix hits |
| `promtext.go` | minimal Prometheus text parser for the metrics we read |
| `health.go` | active probes, passive error rates, breaker state, staleness |
| `reload.go` | reload keys, prices, channels, routes, banned words from PostgreSQL |
| `capacity.go` | per-backend admission limits from measured capacity; live headroom |

### `internal/journal` (phase 8)

| File | Encapsulates |
|---|---|
| `record.go` | the journal record built from `RequestContext` plus request and response bodies |
| `writer.go` | bounded channel → one writer goroutine; batches; `fsync` per batch; backlog metric |
| `segment.go` | segment files: rotation by hour or size, gzip, AES-GCM encryption |
| `overflow.go` | spill to the overflow file when the channel is full; stop-admitting signal |

### `internal/store` (phase 4)

| File | Encapsulates |
|---|---|
| `pg.go` | `pgx` pool setup, transaction helper |
| `keys.go`, `accounts.go`, `prices.go`, `channels.go`, `ledger.go`, `audit.go`, `words.go` | hand-written SQL per table, small repository functions |
| `migrate.go` | embedded migrations, version table, up/down |
| `redis.go` | `go-redis` client, script loading (`SCRIPT LOAD`, `EVALSHA`) |

### `internal/admin` (phase 6)

| File | Encapsulates |
|---|---|
| `server.go` | admin router, admin-token auth, audit wrapper |
| `keys.go`, `accounts.go`, `prices.go`, `channels.go`, `routing.go`, `guard.go`, `requests.go`, `system.go` | one file per resource (product.md §2.3) |

### `internal/archtest` (phase 1)

| File | Encapsulates |
|---|---|
| `imports_test.go` | the dependency table (module-design.md §2) checked on `go list` output; third-party allow-list (D-32); Makefile dry run (BUG-6) |

## Binaries (`cmd/`, wiring only)

| File | Encapsulates |
|---|---|
| `cmd/gateway/main.go` | **built**: composition root: config → request log → upstream → parse + proxy pipeline → recorder → server; gauges; stops on signal or listener failure |
| `cmd/gateway/*_test.go` | whole-gateway tests (end to end, 2,000 streams, shutdown under load, added latency); `e2e_test.go` (build tag `e2e`) against the real binaries |
| `cmd/gatewayctl/main.go` | admin CLI commands over the admin API |
| `cmd/migrate/main.go` | apply or roll back migrations |
| `tools/loadgen/trace` | trace file, arrival processes, ShareGPT and Mooncake sources, prompt text |
| `tools/loadgen/workload` | the four standard workloads |
| `tools/loadgen/load` | open-loop runner, own SSE reader, result classes |
| `tools/loadgen/report` | percentiles, goodput, validity |
| `tools/loadgen/experiment` + `cmd/experiment` | fresh processes per run, sweeps, capacity search, tables |
| `experiments/*.json` | experiment specs (`make load SPEC=...`) |
| `scripts/stress.sh`, `cmd/gateway/stress_test.go` | `make stress`: held streams, overload, chaos; plain and race builds |
| `scripts/docker.sh`, `scripts/colab_run.py` | the same on Linux: container, Colab CPU runtime |
| `tools/storebench` | own module: one Redis Lua round trip, one PostgreSQL reserve and settle, alone and on one hot account (P4-10's numbers) |
| `scripts/mutate.sh` | damages `capacity` rule by rule; every damage must be caught (14) |
| `cmd/sim/main.go` | router policies + mock engine in virtual time (phase 3) |

## Non-Go files

| Path | Content |
|---|---|
| `migrations/0001_init.up.sql` … | schema: accounts, keys, prices, channels, routes, ledger, rollups, audit, banned words |
| `scripts/redis/limits.lua`, `reserve.lua` | atomic limit and reservation scripts |
| `configs/gateway.example.json`, `configs/variants/*.json` | example config, experiment variants |
| `deploy/llm-gateway.service`, `deploy/compose.yaml`, `deploy/backup.sh`, `deploy/logrotate.conf` | operations |
| `Makefile` | `test`, `race`, `linux`, `fuzz`, `corpus`, `e2e`, `bench`, `full` (built); `it`, `load` later (blueprint.md §3.3) |
| `scripts/e2e.sh`, `scripts/bench.sh` | end-to-end run with the real binaries; saved benchmark baselines in `bench/` |

## Phase 1 created (built 2026-11-24)

`jsonscan/scan.go`, `protocol/{chat,rewrite,sse,chunk,errors,models}.go`,
`reqctx/{context,marks}.go`, `pipeline/pipeline.go`, `parse/stage.go`,
`server/{server,middleware,body,id,clientip,ops}.go`,
`proxy/{stage,transport,headers,relay,nonstream,usage,errors}.go`,
`telemetry/{metric,histogram,expose,requestlog}.go`, `observe/observe.go`, `config/*.go`,
`clock/clock.go`, `archtest/imports_test.go`, `cmd/gateway/main.go`, `configs/gateway.example.json`,
`Makefile`, `scripts/{e2e,bench}.sh`. Planned but not needed: `reqctx/facts.go` (comes with phase 4),
`telemetry/slog.go`, `pipeline/stage.go` (merged into `pipeline.go`).
