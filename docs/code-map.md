# Code map: every planned code file, its module, and what it encapsulates

File-level plan of the gateway (written 2026-11-23, before code; updated as files are created).
Module design: [module-design.md](module-design.md). Directory tree: architecture.md §2a.
Convention: each package has a `doc.go` (what it hides, its invariants, its knobs) and `_test.go`
files next to the code they test. "Phase" = when the file is first written.

## Leaf packages (import nothing internal)

### `internal/reqctx` — the shared request record (phase 1)

| File | Encapsulates |
|---|---|
| `context.go` | `RequestContext` (ids, variant, client IP, facts of every stage), `OnFinish` and finalizer order |
| `marks.go` | `Marks`: monotonic timestamps (`Recv`, `Parsed`, …, `ClLast`) and derived durations (TTFT, TPOT, queue wait, gateway overhead) |
| `facts.go` | the fact types stages exchange: `Request`, `Principal`, `Identity`, `Verdict`, `Estimate`, `LimitResult`, `CreditHold`, `Decision`, `Outcome`, `Usage` |
| `snapshot.go` | `WorldSnapshot`: backends, channels, keys, prices, routes as published by `control` |

### `internal/jsonscan` — the scanner (phase 1, D-42)

| File | Encapsulates |
|---|---|
| `scan.go` | single-pass validating JSON scanner (pull style): full grammar check, values and byte positions on request, escaped keys unescaped, depth bound; `Valid`, `Unescape` |

### `internal/protocol` — wire formats (phase 1)

| File | Encapsulates |
|---|---|
| `chat.go` | `ParseChat`: one scan validates the whole body and records `model`, `stream`, `stream_options`, `max_tokens`/`max_completion_tokens`, `n`, message structure, and the byte positions needed for edits; duplicate fields rejected |
| `rewrite.go` | `Apply`: splice edits at recorded positions (replace if the key exists, insert if not); no copy when nothing changes |
| `sse.go` | `SSEReader` (event boundaries only, any line ending, size bound, `[DONE]`, raw bytes kept for forwarding), `StreamError` (P1-5) |
| `chunk.go` | `ClassifyChunk`: structural scan of an event's (or a response's) top-level `usage`, `choices`, `error` |
| `errors.go` | `Error{Status, Code, Message, Param}`, the stable code list (P1-1), `WriteError`, `StreamError` |
| `models.go` | `/v1/models` response shape |

### `internal/telemetry` — numbers and logs (phase 1)

| File | Encapsulates |
|---|---|
| `metric.go` | `Counter`, `Gauge` handles (atomics), registry of label sets created at start |
| `histogram.go` | fixed-bucket histogram, one atomic per bucket, quantile estimate for reports |
| `expose.go` | Prometheus text exposition written by hand (`/metrics`) |
| `requestlog.go` | one JSON line per request from `RequestContext` (no prompt text), daily file rotation |
| `slog.go` | process logger setup |

### `internal/config` — static configuration (phase 1)

| File | Encapsulates |
|---|---|
| `config.go` | config types: listeners, timeouts (P1-2), limits (P1-4), upstreams, knob choices, paths |
| `load.go` | read JSON file + flags + environment secrets; defaults |
| `validate.go` | reject impossible configs at start (with the field name) |

### `internal/clock` — determinism (phase 1)

| File | Encapsulates |
|---|---|
| `clock.go` | `Clock` interface (`Now`, `Since`, `NewTimer`), real and fake implementations; seeded random source |

## The skeleton

### `internal/pipeline` (phase 1)

| File | Encapsulates |
|---|---|
| `stage.go` | `Stage` interface |
| `pipeline.go` | `Serve`: run stages in order, time each, stop at the first error, write the error, run finalizers in reverse even after panics |

### `internal/server` (phase 1)

| File | Encapsulates |
|---|---|
| `server.go` | three `http.Server`s (public, admin, ops), their timeouts and limits, `Run` and graceful drain |
| `middleware.go` | hop 1 order: route → open-request cap → id and client IP → body → handler; panic recovery; `trackingWriter` (what was already sent) |
| `id.go` | time-ordered 128-bit request id (48-bit ms + 80 random bits, D-41); client id sanitizing |
| `body.go` | body read under the size limit, the read deadline and the global body-memory budget (D-41) |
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

### `internal/proxy` (phase 1; retry in 3)

| File | Encapsulates |
|---|---|
| `stage.go` | the proxy stage: build upstream request, call, relay, fill `Outcome` and marks |
| `transport.go` | one `http.Transport` per upstream: dial 3 s, header timeout 15 s, 1,024 idle, 90 s idle (P1-8) |
| `headers.go` | header hygiene: drop hop-by-hop and client auth, add upstream auth, `x-request-id` upstream |
| `relay.go` | the relay loop: read event, write, flush; write deadline; idle and first-token timers; client gone |
| `usage.go` | usage from the upstream, or the estimate in the client's favour when absent (D-43) |
| `nonstream.go` | buffered non-stream answers under the derived limit; keep-alive spaces after 30 s (D-44) |
| `errors.go` | causes on the upstream context; mapping of connect, status and stream failures; sanitizing |
| `retry.go` | retry before the first byte over `Route.Fallbacks`, retry budget (phase 3) |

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

### `internal/upstream` (phase 3)

| File | Encapsulates |
|---|---|
| `channel.go` | `Channel`: kind, base URL, secret reference, model map, capabilities, provider limits |
| `mapping.go` | parameter mapping per channel (`max_tokens` ↔ `max_completion_tokens`, unsupported fields) |
| `thinking.go` | thinking normalization (`reasoning_effort`, `thinking`, `enable_thinking` ↔ channel format) |
| `keypool.go` | several provider keys per channel, rotation, cooldown after 429 |
| `discover.go` | capabilities from vLLM `/v1/models` |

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
| `imports_test.go` | parses `go list -deps` output; fails on forbidden imports (module-design.md §2) |

## Binaries (`cmd/`, wiring only)

| File | Encapsulates |
|---|---|
| `cmd/gateway/main.go` | composition root: load config, build modules, choose knob implementations, order stages, start listeners and loops, shut down |
| `cmd/gatewayctl/main.go` | admin CLI commands over the admin API |
| `cmd/migrate/main.go` | apply or roll back migrations |
| `cmd/loadgen/main.go` + `profile.go`, `arrivals.go`, `report.go` | open-loop load, length distributions, abusive profiles, percentile report (phase 2) |
| `cmd/experiment/main.go` | run variants on one trace and seed, collect results (phase 2) |
| `cmd/sim/main.go` | router policies + mock engine in virtual time (phase 3) |

## Non-Go files

| Path | Content |
|---|---|
| `migrations/0001_init.up.sql` … | schema: accounts, keys, prices, channels, routes, ledger, rollups, audit, banned words |
| `scripts/redis/limits.lua`, `reserve.lua` | atomic limit and reservation scripts |
| `configs/gateway.example.json`, `configs/variants/*.json` | example config, experiment variants |
| `deploy/llm-gateway.service`, `deploy/compose.yaml`, `deploy/backup.sh`, `deploy/logrotate.conf` | operations |
| `Makefile` | `test`, `it`, `e2e`, `bench`, `load` targets (blueprint.md §3.3) |

## Phase 1 creates

`reqctx/{context,marks,facts}.go`, `protocol/{chat,rewrite,sse,errors,models}.go`,
`telemetry/{metric,histogram,expose,requestlog,slog}.go`, `config/*.go`, `clock/clock.go`,
`pipeline/*.go`, `server/*.go`, `proxy/{stage,transport,headers,relay,usage}.go`,
`archtest/imports_test.go`, `cmd/gateway/main.go`, `configs/gateway.example.json`, `Makefile`.
