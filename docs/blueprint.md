# Blueprint: every capability, how each module is built, tested and kept fast

One place that lists **everything the gateway does**, which module does it and how, how each module
is tested on its own, how the pieces are proven to work together, how performance is tested and
bottlenecks found, and how data is backed up, kept and logged. Design of each module in depth:
[module-design.md](module-design.md). Every limit and timer: [controls.md](controls.md).
Priorities and phases per feature: [features.md](features.md). Written 2026-11-23.

## 1. Capability inventory

Grouped by domain. "Store" says where the state lives: **mem** (process memory), **Redis**,
**PG** (PostgreSQL), **disk** (files), **—** (stateless).

### 1.1 API and protocol

| Capability | Module | Store | Phase |
|---|---|---|---|
| `POST /v1/chat/completions`, streaming (SSE) and non-streaming | protocol, proxy | — | 1 |
| Tools / function calls, structured output, reasoning fields passed through | protocol | — | 1 |
| Usage on every response; usage forced upstream, hidden when not asked (P1-7) | proxy | — | 1 |
| OpenAI error format with stable codes; `x-request-id`, `x-client-request-id` | protocol, server | — | 1 |
| `GET /v1/models` filtered by key, with context length and capabilities | auth, upstream | mem | 4 |
| Parameter and model-name mapping per channel; thinking-flag normalization | upstream | mem | 3 |
| Vision input, Responses API; Anthropic `/v1/messages` later | protocol | — | 11 / later |

### 1.2 Identity and keys

| Capability | Module | Store | Phase |
|---|---|---|---|
| Accounts; keys belong to accounts; key shown once, stored as SHA-256 | auth, store | PG → mem snapshot | 4 |
| Key settings: allowed models, expiry, RPM, TPM, concurrency, spend caps, class | auth | PG → mem | 4 |
| Key rotation with overlap; revoke | admin, auth | PG | 6 |
| Two-level identity: key + client IP (+ subnet) via `CF-Connecting-IP` from Cloudflare only | server, guard | — | 7 / 11 |

### 1.3 Rate limiting and quotas

| Capability | Module | Store | Phase |
|---|---|---|---|
| RPM per key (sliding window) | limiter | Redis | 4 |
| TPM per key (**token bucket**; reserve estimate, correct after) | limiter | Redis | 4 |
| Concurrent streams per key (leases that expire) | limiter | Redis | 4 |
| Per IP / subnet within a key; per model; global caps | limiter | Redis / mem | 7 |
| Rate-limit headers (`x-ratelimit-*`, `retry-after`) | limiter | — | 4 |
| Local fallback when Redis is down | limiter | mem | 4 / 8 |
| Fair queuing between keys and IPs; priority classes | router (admission) | mem | 7 |

### 1.4 Billing and money

| Capability | Module | Store | Phase |
|---|---|---|---|
| Model prices (input, cached input, output; versioned, effective time) | billing, admin | PG → mem | 4 |
| Token estimation before the request (bytes ÷ 4; tokenizer as a knob) | billing (estimator) | — | 4 |
| Reserve → settle, idempotent by request id; disconnect billed for tokens produced | billing | per strategy | 4 |
| Three reservation strategies: PG row lock, Redis Lua, local lease | billing | PG / Redis / mem | 4–5 |
| Append-only ledger; balance as projection; hourly rollups | billing, store | PG | 4–6 |
| Cached-input pricing from upstream `cached_tokens` | billing | — | 4 |
| Reconciliation: ledger vs balance; our counts vs upstream usage | billing, admin | PG | 6 |

### 1.5 Upstreams and cloud endpoints

| Capability | Module | Store | Phase |
|---|---|---|---|
| Channel registry: kind (self-hosted / cloud), base URL, secret reference, models, capabilities | upstream, admin | PG → mem | 3 |
| **Cloud endpoint management**: per provider endpoint, API key pool, provider limits (RPM/TPM/concurrency), cooldown on 429 | upstream | PG + mem | 3 |
| **Cloud cost**: provider price per token per model (what we pay), cost per request recorded | billing (cost side), upstream | PG | 3–4 |
| **Budget management**: third-party spend caps per channel (hour / day / run) and global; kill switch | router (filter), billing (spend counter) | Redis / mem + ledger | 3 |
| Upstream keys encrypted at rest; never logged | store, upstream | PG + env | 4 |
| Health: active probes + passive error rate; auto-disable and recover; circuit breaker | control | mem | 3 / 8 |

### 1.6 Routing and GPU scheduling

| Capability | Module | Store | Phase |
|---|---|---|---|
| Hard filters: model, context fit, capability, health, budget | router | mem | 3 |
| **Split** self-hosted vs cloud (load threshold, length rule, cost) | router | mem | 3 |
| **Pick** a GPU backend: round robin · least requests · least prefill tokens · P2C | router | mem | 3 |
| In-flight ledger per backend: prefill tokens and streams (fresh) + scraped state (stale) | router, control | mem | 3 |
| **KV cache signals**: `kv_cache_usage_perc`, waiting, running from vLLM `/metrics` | control | mem | 3 |
| **Prefix (KV) cache affinity**, bounded by load; hit rate measured | router | mem | 3b |
| Admission queue with deadline; SSE keep-alive while queued; spill-over; 429 | router | mem | 3 |
| Retry before first byte with a retry budget | proxy | mem | 3 |
| **Capacity estimation** (see 1.7) feeds admission limits | router, control | config | 3 / 11 |

### 1.7 Capacity and cost estimation

| Capability | How | Module | Phase |
|---|---|---|---|
| **Self-hosted capacity per GPU**: max in-flight prefill tokens and streams at the 30 tok/s floor | from the measured matrix (inference-serving tuning-plan T1–T3); the mock's engine model predicts it between measurements | control (config), sim | 3 / 11 |
| **Live headroom**: how much more each GPU can take now | admission limit − (local in-flight + scraped waiting) | router | 3 |
| **KV capacity**: tokens that fit, per GPU | vLLM startup log / `/metrics`; 4090 ≈ 1.2M tokens (estimate) | control | 3 |
| **Cloud spend forecast**: spend per hour at current spill rate; time until budget runs out | spill tokens × provider price, moving window | billing, telemetry | 3 / 9 |
| **What-if** (how many users, how much cloud budget for a load level) | simulator over recorded traces | `cmd/sim` | 3 |

### 1.8 Abuse detection and content safety

| Capability | Module | Store | Phase |
|---|---|---|---|
| Behaviour signals, scores, actions, reason codes, block lists, observe vs enforce (architecture §6) | guard | mem | 7 |
| **Banned words**: keyword and regex list on the input (fast path, synchronous); hit → reject with a reason code | guard (content filter) | PG → mem snapshot (list editable via admin) | 7 |
| Banned words on the output (optional): scan the stream as it passes; hit → stop the stream with an error event | proxy hook + guard filter | mem | 7 |
| **Content monitoring**: sample requests to a small classifier model off the hot path; verdict raises the identity's score for later requests | guard (async worker) | journal + mem | 13 |
| Detector evaluation: every action is a metric and a journal field | guard, telemetry | mem, disk | 7 |

Filter matching uses a precompiled automaton (Aho-Corasick for keywords, compiled regexes), built
when the list changes, swapped atomically; cost target ≤ 20 µs for an 8K-token input.

### 1.8b Thinking (reasoning)

| Capability | Module | Phase |
|---|---|---|
| Thinking off by default for the public, on per request (D-24) | upstream (mapping) | 3 |
| Normalize client flags (`reasoning_effort`, Anthropic-style `thinking`, `enable_thinking`) to each channel's format (vLLM Qwen: `chat_template_kwargs.enable_thinking`) | upstream | 3 |
| Pass `reasoning_content` through in streams and responses, one normalized field | protocol, proxy | 1 |
| Reasoning tokens billed as output tokens (D-24) | billing | 4 |
| Reasoning time visible: time to first reasoning token vs first answer token | proxy marks | 1 |

### 1.8c Local records (what stays on the gateway server)

Request log, request journal, metrics, audit log: §5. Everything is local to the gateway server
first; copies leave the server only as encrypted backups (§5.1).

### 1.9 Observability and records

| Capability | Module | Store | Phase |
|---|---|---|---|
| Live metrics (counters, histograms; Prometheus text) | telemetry | mem → Prometheus | 1 / 9 |
| Per-stage timings, TTFT, TPOT, queue wait, gateway overhead | pipeline, proxy | mem → journal | 1 |
| One structured log line per request (no prompt text) | server, telemetry | disk (log) | 1 |
| Full request journal (input, output, all decisions), encrypted | journal | disk | 8 |
| Admin audit log | admin | PG | 6 |
| Dashboards (Grafana), alerts | ops | Prometheus | 9 |
| pprof on the ops listener | server | — | 1 |

### 1.10 Operations

| Capability | Module / tool | Phase |
|---|---|---|
| Config: static file + database-backed dynamic config with reload | config, control | 1–6 |
| Migrations | store | 4 |
| Graceful shutdown and drain; zero-downtime restart | server, ops | 1 / 11 |
| Kill switches: cloud off, shared key off, maintenance | admin, router | 8 |
| Backups, retention, logs (§5) | ops | 11 |

## 2. Per module: abstraction, implementation, isolated test, performance

"Isolated test" = the module alone, with test doubles only at its ports. "Perf" = the benchmark that
guards its speed, with its budget (share of the < 0.5 ms p50 total).

| Module | Abstraction (what callers see) | Implementation | Isolated test: what and with which doubles | Perf benchmark and budget | Main bottleneck risk |
|---|---|---|---|---|---|
| server | `New`, `Run` | `net/http` servers, middleware | fake handler; slow client, huge body, panic, drain with open streams | request-id + IP middleware ≤ 5 µs, 0–2 allocs | none expected |
| protocol | `ParseChat`, `Rewrite`, `SSEReader`, `WriteError` | partial JSON decode, pooled SSE reader | table + fuzz; golden SSE and error bytes | `ParseChat` on an 8K-token body ≤ 50 µs; SSE `Next` ≤ 1 µs/event, 0 allocs | JSON decoding of large bodies (allocations) |
| pipeline / reqctx | `Stage`, `RequestContext`, finalizers | loop + timers | fake stages that fail, panic, cancel; finalizers always run | overhead per stage ≤ 0.2 µs | allocations per request |
| proxy | the last stage | transport per upstream, relay loop | in-process fake upstream (httptest) with scripted streams: errors, cuts, stalls; client cancel | relay throughput, added TTFT ≤ 100 µs; memory per stream < 100 KB; 10,000 streams | flush syscalls per token; buffer sizes; connection reuse |
| upstream | `Channel.Prepare`, `KeyPool` | mapping tables | golden request bodies per provider; key cooldown with fake clock | `Prepare` ≤ 10 µs | body rewrite allocations |
| control | `State()` snapshot | ticker loops, Prometheus text parser | real vLLM metric text fixtures; fake HTTP backends going stale; fake clock | parse 1 scrape ≤ 200 µs; snapshot read 1 atomic load | scrape frequency vs CPU |
| router | `Splitter`, `Picker`, `Affinity`, `Admission` | pure policies + atomic ledger + mutex queue | **pure functions: table tests and the simulator**; ledger returns to zero; queue cancel | `Route` ≤ 2 µs at 3 backends; queue ops ≤ 1 µs; under 10,000 goroutines no mutex hot spot | queue mutex contention under overload |
| auth | stage | hash lookup in snapshot | fixture keys; revoke timing with fake reload | ≤ 2 µs (SHA-256 of the key + map lookup) | none |
| limiter | `Reserve`, `Commit` | one Redis Lua call; local fallback | **contract tests run against both real Redis and the local implementation**; fake clock for windows | 1 Redis round trip p99 ≤ 300 µs on the private network; local ≤ 1 µs | Redis round trip; Lua script cost per key count |
| billing | `Estimator`, `Strategy.Reserve/Settle` | row lock / Redis Lua / lease | **same contract tests for all three strategies**; accuracy checker; settle twice = once | E7: reservations/s and p99 per strategy, hot key and cold keys | PG row lock under one hot key (by design) |
| store | repositories, scripts | `pgx`, `go-redis`, embedded migrations | real PG and Redis in Docker; migrations up/down | pool sizing; query `EXPLAIN` on hot queries | connection pool exhaustion |
| guard | stage | sharded maps, decay | synthetic signal sequences with fake clock | ≤ 3 µs per request | shard contention |
| journal | `Submit` (never blocks) | channel → writer → gzip → AES-GCM → segment | fake slow / failing disk; kill -9; overflow path | `Submit` ≤ 1 µs; writer ≥ 20,000 records/s | disk fsync rate; compression CPU |
| telemetry | handles, exposition | atomics, fixed buckets | golden exposition; concurrent observe | `Observe` ≤ 20 ns, 0 allocs | label cardinality |
| admin | REST + CLI | handlers over store | HTTP tests against real PG | not on the hot path | — |

## 3. Testing strategy: separate modules, proven together

### 3.1 Layers

| Layer | Scope | Doubles | When it runs |
|---|---|---|---|
| Unit | one function or type | none | every change |
| Contract | every implementation of one interface (knob or port) passes the **same** test table | real and fake adapters both | every change |
| Component | one module through its public interface | fakes at its ports | every change |
| Integration | modules + real PostgreSQL and Redis (Docker) | none for stores | every change to store, limiter, billing |
| End to end | gateway binary + `mockllm` + load | none | each phase |
| Chaos | e2e with failures (Redis, PG, backend, disk, slow clients) | mock faults | phase 8, before deploys |
| Performance | microbenchmarks, load tests, profiles | mock (`instant` and calibrated) | each phase, before and after each optimization |
| Soak | 8 h at 70% load on the real server | — | before the open run |

### 3.2 How separately built modules are guaranteed to work together

1. **Typed boundary**: modules meet only through `RequestContext` fields and small interfaces; the
   compiler checks the shapes, the import-graph test checks the direction.
2. **Contract tests at every port**: the same test table runs against the real adapter (Redis,
   PostgreSQL, HTTP upstream) and the fake used in unit tests, so the fake cannot drift from reality.
3. **Invariants checked after every e2e and load run**: ledger sum = balance; billed tokens = the
   mock's exact usage; router in-flight counters back to zero; limiter concurrency leases back to
   zero; journal records = requests; goroutines back to baseline. A run that passes its latency
   target but breaks an invariant fails.
4. **One end-to-end test per phase** that exercises every stage built so far, kept forever.
5. **Variants as configs**: each experiment variant also runs the e2e suite, so a knob
   implementation is never "fast but wrong".

### 3.3 Test infrastructure

- `make test` → `go vet`, `go test -race ./...` (unit, contract, component).
- `make it` → `docker compose` (PostgreSQL, Redis) + integration tests.
- `make e2e` → builds the gateway and `mockllm`, runs scenario scripts, checks invariants.
- `make bench NAME=...` → every microbenchmark saved to `bench/NAME.txt` (CPU line dropped) for comparison between steps.
- `make fuzz` → every fuzz target (`FUZZTIME`, default 30 s); `make corpus` → real ShareGPT requests through the parser (dataset outside the repository, test skipped without it).
- `make race` → the concurrency-heavy packages 5× on 1, 4 and 8 CPUs under the race detector; `make linux` → build and vet for linux/amd64 and arm64; `make e2e` → the real gateway and mock binaries over TCP.
- `make full` → `test` + `linux` + `race` + `fuzz` + `corpus` + `e2e` + saved benchmarks: run at the end of every module (with all earlier modules) and before a release.
- `make load PROFILE=...` → `loadgen` against gateway + mock, writes a result folder (phase 2).
- CI on the private remote runs `test`, `it`, `e2e`; performance runs on a fixed machine, not CI.

## 4. Performance: how it is tested and how bottlenecks are found

### 4.1 Three levels

| Level | Tool | Answers |
|---|---|---|
| Microbenchmark per stage | `go test -bench -benchmem` + `benchstat` | ns/op and allocs/op of one piece; regressions between commits |
| Gateway load | `loadgen` (open loop) against gateway + `instant` mock | added latency p50/p99, max streams, memory per stream, req/s, CPU per 1,000 req/s (E1, E2) |
| System load | `loadgen` against gateway + calibrated mock (later real GPUs) | goodput, TTFT/TPOT under policies (E3–E6) |

Open loop (arrivals on a schedule, not "send next when done"), so overload is visible and
coordinated omission does not hide latency (learning.md phase 2).

### 4.2 Finding a bottleneck: the procedure

1. **Locate by stage**: per-stage timers (`StageTime`) show which stage grew. If none did, the time
   is outside the stages (network, GC, scheduler).
2. **Ablation ladder (E1)**: run with every knob at its baseline, then add one stage at a time; the
   step where latency or throughput jumps is the culprit.
3. **Resources (USE method)**: for CPU, memory, network, file descriptors, Redis, PostgreSQL, disk:
   utilization, saturation (queues), errors. A saturated resource is a bottleneck; a busy one is not.
4. **Scaling curve**: throughput and p99 vs offered load. The knee is where a resource saturates;
   Little's law (in flight = rate × latency) checks that the numbers agree.
5. **Profile at the knee**: `pprof` CPU (where time goes), heap and `allocs` (GC pressure), `mutex`
   and `block` profiles (contention), goroutine dump (leaks, stuck waits), `go tool trace`
   (scheduler latency, GC pauses).
6. **Hypothesis → owner decides → change → re-measure with `benchstat`** (master-plan §4.5);
   result and decision go to `docs/perf-log.md`.

### 4.3 Expected bottlenecks, in order of likelihood (to confirm, not assume)

| Suspect | Symptom | Lever |
|---|---|---|
| Allocations per request (JSON, buffers) | GC CPU %, heap churn in `allocs` profile | partial decode, `sync.Pool`, avoid re-encoding |
| Flush per token | syscalls dominate CPU at high token rates | measure; batching is a policy change (owner) |
| Redis round trip | limiter stage p99 | one Lua call, pipelining, local lease strategy |
| Mutex contention in admission queue under overload | `mutex` profile | sharding per model, shorter critical sections |
| PostgreSQL row lock on a hot account | billing stage p99 explodes with concurrency | the reason for strategies 2 and 3 (E7) |
| Journal disk | backlog metric grows | batch size, compression level, faster disk |
| Goroutine and memory per stream | RSS ÷ streams | buffer sizes, fewer goroutines |

## 5. Backups, local retention and logs

### 5.1 What exists and where

| Data | Where | Lost if the server dies? | Backup | Retention |
|---|---|---|---|---|
| Accounts, keys (hashes), prices, channels, routes, ledger, rollups, audit log | PostgreSQL | yes, without backup | **daily `pg_dump` (compressed, encrypted) + continuous WAL archiving for point-in-time recovery; weekly restore test** (D-27) | ledger and audit: forever; rollups: forever (small) |
| Limit counters, concurrency leases | Redis | no harm: rebuilt within one window | none (ephemeral) | TTL-based |
| Redis Lua billing reservations (strategy 2) | Redis | **yes**: in-flight reservations | Redis AOF `everysec`; ledger in PG is the source of truth; reconciliation after restart | until settled |
| Request journal (full prompts and answers) | gateway data disk, encrypted segments | yes | copied off the server after each run / daily | **O-7 (owner)**; proposal: 30 days on the server, archive per run off-server |
| Request log (one line per request, no prompt text) | local file, rotated | acceptable | not backed up | 14 days local (proposal) |
| Metrics | Prometheus on the gateway server | acceptable | snapshot exported per experiment run | 15 days (Prometheus default) |
| Experiment results | `results/<run-id>/` | no | in the repository (no personal data) | forever |
| Config files, migrations, code | repository | no | private Git remote (D-21) | forever |
| Secrets (upstream keys, master key, admin token) | server environment file (D-27) | yes | offline encrypted copy held by the owner | rotate on exposure |

### 5.2 Logs: three different things

| Log | Content | Purpose | Format |
|---|---|---|---|
| **Request log** | request id, key id, model, backend, status, timings, tokens, cost, guard action — **no prompt text** (A-7) | operations, quick search | JSON lines via `slog`, rotated daily, gzip |
| **Request journal** | everything, including prompts and answers | detector tuning, replay, reports | encrypted segments (architecture §9) |
| **Audit log** | every admin change: who, what, before, after | accountability | PostgreSQL table, append-only |
| Process log | start, stop, errors, reloads | debugging the service | JSON lines, journald on the server |

All logs exclude secrets: upstream keys and client keys never appear (key ids only); a test greps
every output for key patterns.

### 5.3 Decisions for the owner (operations)

| # | Question | Proposal |
|---|---|---|
| O-7 | Journal retention and where copies are kept | 30 days on the server; encrypted archive per run on the owner's own storage |
| D-40 | Backups and request-log retention | decided: backups local first (daily dump + WAL on the server's own disk, weekly restore test), off-server later; request log 14 days |

### 5.4 Files on the gateway server (runtime layout)

| Path | Content | Written by | Kept |
|---|---|---|---|
| `/etc/llm-gateway/gateway.json` | static config (listeners, timeouts, upstream addresses, knob choices) | owner / deploy | versioned in `configs/` (example, no secrets) |
| `/etc/llm-gateway/secrets.env` | upstream keys, master key, admin token, database password (mode 600, gateway user) | owner | offline encrypted copy (D-27) |
| `/var/lib/llm-gateway/journal/` | encrypted, compressed journal segments, one per hour or size limit | journal | O-7 |
| `/var/lib/llm-gateway/journal/overflow/` | records written when the journal channel is full | journal | until replayed into segments |
| `/var/log/llm-gateway/requests-YYYY-MM-DD.jsonl.gz` | one line per request, no prompt text | telemetry | 14 days (D-40) |
| journald (`llm-gateway.service`) | process log: start, stop, reloads, errors | systemd | journald default |
| `/var/lib/postgresql/` | database files | PostgreSQL | — |
| `/var/backups/llm-gateway/pg/` | daily `pg_dump` (compressed, encrypted) + WAL archive | backup script (systemd timer) | local first (D-40): 14 daily, 8 weekly |
| `/var/lib/redis/` | AOF (only needed for the Redis billing strategy) | Redis | — |
| `/var/lib/prometheus/` | metrics time series | Prometheus | 15 days |
