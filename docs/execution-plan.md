# Execution plan

Every step from now to the end of the project, in order. It turns the design (first-principles,
controls, design, module-design, code-map, blueprint) and the survey into concrete work.
Written 2026-11-24. Phase 0 is done (mock upstream, D-38).

## 0. The loop every step follows

```
brief (AI) → owner decisions → build (AI) → tests (unit, contract, -race, fuzz)
→ e2e against the mock + invariant checks → numbers (benchmarks, experiment) → walk-through
→ owner can explain it in two minutes (walkthroughs/) → record (decisions.md, scorecard.md, status,
bench/<step>.txt, optimizations.md for measured candidates) → `make full` at the end of a module → next step
```

A step is finished only when all of these are true: tests pass with `-race`; invariants hold after
the e2e run; its numbers are recorded; the owner has approved. Each step ends in a small set of
commits (when the owner asks for commits; none are made automatically).

Hard rules carried through every step: standard library + `pgx` + `go-redis` only (D-32); hot path
does no disk or database I/O except the row-lock baseline; every core decision is a knob with a
baseline; every optimization is the owner's decision with numbers before and after.

## 1. Milestone A — works on the owner's domain

### Step 1.1 · Repository skeleton
- **Done 2026-11-24.**
- **Build**: `go.mod` (`github.com/Vist233/tracer`), `go.work` (gateway + `tools/mockllm`), `Makefile` (`test`,
  `it`, `e2e`, `bench`, `load`), `internal/archtest`, `internal/clock`, `internal/config`,
  `configs/tracer.example.json`, package `doc.go` files.
- **Tests**: archtest enforces import rules; config validation table.
- **Exit**: `make test` green on an empty skeleton.

### Step 1.2 · Shared record and skeleton (phase 1)
- **Done 2026-11-24**: 52 ns per stage.
- **Build**: `reqctx` (`context.go`, `marks.go`, `facts.go`), `pipeline`.
- **Tests**: finalizers run on error, panic and cancel, in reverse order; stage times sum to total.
- **Bench**: pipeline overhead per stage ≤ 0.2 µs.

### Step 1.3 · Protocol (phase 1)
- **Done 2026-11-24** (D-42): one-pass scanner `jsonscan`; 8K-token body 22 µs, SSE 85 ns/event, 0 allocations.
- **Owner decides**: P1-5 (error event after the first byte; recommended).
- **Build**: `protocol` (`chat.go`, `rewrite.go`, `sse.go`, `errors.go`, `models.go`).
- **Tests**: table tests (events split across reads, CRLF, long lines, `[DONE]`, usage, error
  events); golden error JSON; fuzz both parsers.
- **Bench**: `ParseChat` on an 8K-token body ≤ 50 µs; SSE `Next` ≤ 1 µs per event, 0 allocations.

### Step 1.4 · Telemetry basics (phase 1)
- **Done 2026-11-24** (built with step 1.6, plus `observe`): `Observe` 3.5 ns, 0 allocations.
- **Build**: `telemetry` (`metric.go`, `histogram.go`, `expose.go`, `requestlog.go`, `slog.go`).
- **Tests**: exposition golden file; concurrent observe under `-race`; request log has no prompt text.
- **Bench**: `Observe` ≤ 20 ns, 0 allocations.

### Step 1.5 · Server (phase 1)
- **Done 2026-11-24** (D-41).
- **Build**: `server` (`server.go`, `middleware.go`, `clientip.go`, `ops.go`).
- **Tests**: slow headers, huge body (413), panic → 500 for that request only, drain with open
  streams, client IP trusted only from configured ranges.

### Step 1.6 · Proxy and the first gateway binary (phase 1)
- **Done 2026-11-24** (D-43, D-44): results in phases/step-1.6-proxy.md §11; review and concurrency hardening in bugs.md (BUG-1..15).
- **Build**: `proxy` (`stage.go`, `transport.go`, `headers.go`, `relay.go`, `usage.go`),
  `cmd/tracer/main.go` (one upstream from config).
- **Tests**: e2e against `mockllm`: stream, non-stream, upstream 5xx, cut, stall, timeouts (P1-2),
  usage forced and hidden (P1-7), client cancel at random points → mock counts 100% cancelled;
  2,000 concurrent streams then all closed → goroutines back to baseline.
- **Numbers (first look)**: added TTFT p50/p99 vs direct (`instant` profile); memory per stream.
- **Exit**: phase 1 done; walk-through of server, protocol, proxy.

### Step 2 · Load generator and experiment runner (phase 2)
- **Owner decides**: the standard workloads (short chat, long input, mixed, agent sessions) and
  their length distributions; open-loop arrival rates.
- **Status 2026-11-25**: built (D-45); first cloud numbers in scorecard.md §1.1; rerun on current code pending.
- **Build** (built as `tools/loadgen`): `cmd/loadgen` (open loop, Poisson and bursty arrivals, length distributions, many keys
  and IPs, report with percentiles), trace format, `cmd/experiment` (variants, same trace and seed,
  result folder with config copy and commit).
- **Tests**: two identical runs agree within a stated spread; coordinated omission check (an
  artificial stall shows up in open loop, not hidden).
- **Experiments**: **E1** (added latency, stage by stage) and **E2** (streams per instance, memory per
  stream) properly measured. First entries in `scorecard.md`.

### Step 3.1 · Channels and control (phase 3) — built 2026-11-25 (brief §8), walk-through: walkthroughs/step-2-and-3.1.md
- **Brief**: phases/step-3.1-channels.md; built as 3.1a–3.1h (its §6).
- **Decided**: Command Code only, no budget setting, no capacity numbers (D-51).
- **Build**: profiles, translation as pieces, verdicts, reserve/settle with windows, policy seam and decision record (allocation.md §10); `control` (scrape, Prometheus parser)
  moves to 3.2 with the GPUs.
- **Tests**: golden request bodies per provider (thinking flags too); parser on real vLLM metric text;
  staleness; key cooldown with a fake clock.

### Step 3.2 · Router and simulator (phase 3): **deferred (D-53)**
- **Core design**: allocation.md (one table, policy seam); the seams are built in 3.1, the algorithm here.
- **Build**: `control` (scrape vLLM), GPUs as rows of the table, admission queue, `cmd/sim` (router policies + the mock's engine in virtual time).
- **Tests**: policies as pure-function tables; ledger returns to zero after every e2e; queue cancel;
  SSE keep-alive while queued.
- **Experiments**: **E3** (four pick policies), **E5** (admission on/off under overload), **E6**
  (overflow vs cost; greedy vs resource price, repeating the study) — simulator sweep first, then on three mock backends.
- **Owner decides**: whether anything beats greedy by enough to keep.
- **Exit**: four-policy chart (sim + mock).

### Step 3.3 · Prefix-cache affinity (phase 3b): **deferred (D-53)**
- Cache belief per session and place; T5 on the real GPU sets the cached-prefill weight (allocation.md §4).
- **Build**: cache belief (which place holds how much of a session); mock with prefix caching on (`4090-35b` profile).
- **Experiment**: **E4** on agent-session workloads: hit rate, TTFT, load imbalance;
  load only vs uncached tokens vs forced affinity. Nothing to tune.

### Step 4 · ← next. Plan: [phases/step-4-accounts.md](phases/step-4-accounts.md), which replaces the sketches below where they differ

### Step 4.1 · Store, keys, auth (phase 4)
- **Owner decides**: schema, key format, default limits for new keys (controls.md §10).
- **Build**: `migrations/`, `store` (PostgreSQL, Redis, migrate), `auth`, `cmd/migrate`,
  `deploy/compose.yaml` (PostgreSQL + Redis for development and tests), `/v1/models` per key.
- **Tests**: integration against real PostgreSQL and Redis; migrations up/down; revocation timing;
  keys never in logs (grep test).

### Step 4.2 · Limiter (phase 4)
- **Owner decides**: O-21 (per-request Redis first as baseline, then local-first leases;
  recommended); algorithm per limit (sliding window RPM, token bucket TPM); Redis-down behaviour.
- **Build**: `limiter` (`redis.go` + `scripts/redis/limits.lua`, `local.go`, `stage.go`), estimate stage.
- **Tests**: contract tests run on both Redis and local implementations; 500-goroutine contention;
  Redis killed mid-run.
- **Experiment**: **E8** (overshoot at window edges, huge requests, added latency).

### Step 4.3 · Billing v1 (phase 4)
- Two ledgers (our cost, the client's charge); the client pays what the provider reports, except for a move we made (allocation.md §4). Launch gate: allocation.md §8.
- **Owner decides**: money unit, the reservation cap (D-42), price list (official prices, D-23),
  store-down behaviour (fail closed recommended).
- **Build**: `billing` (`estimate.go`, `price.go`, `money.go`, `strategy.go`, `rowlock.go`,
  `ledger.go`, `stage.go`), billing accuracy checker.
- **Tests**: hot key with 500 concurrent requests billed exactly; settle twice = once; ledger sum =
  balance after every e2e.
- **Experiment**: **E7** first row (row lock).

### Step 4.4 · Deploy basics — **Milestone A done**
- **Owner decides**: gateway server size; when the GPU server is ready.
- **Build**: `deploy/tracer.service`, `deploy/backup.sh` (daily dump + WAL to local disk,
  weekly restore test, D-40), `deploy/logrotate.conf` (request log 14 days), Cloudflare origin rules
  (only Cloudflare ranges, Authenticated Origin Pulls), runtime file layout (blueprint §5.4).
- **Serving side**: deploy vLLM on the 3 × 4090 and run `inference-serving/docs/tuning-plan.md`
  T0–T3; recalibrate the mock (`go run ./cmd/calibrate`) with the 4090 numbers; set O-3.
- **Exit**: the owner's own agents use `llm.<domain>` daily; restore test passed once.

## 2. Milestone B — correct under concurrency

### Step 5 · Billing v2 and v3 (phase 5)
- **Build**: `billing/redislua.go` + `scripts/redis/reserve.lua`, `billing/lease.go`, `limiter/lease.go`.
- **Tests**: the same contract tests as v1; Redis AOF restart test for v2; lease overspend bound.
- **Experiment**: **E7** complete (row lock vs Redis Lua vs lease; hot key and 10,000 cold keys);
  **E8** with local-first limits.
- **Owner decides**: production billing and limiter strategy (O-21 closed).

### Step 6 · Admin API, CLI, reconciliation (phase 6)
- **Owner decides**: endpoint list (written before code), admin auth.
- **Build**: `admin`, `cmd/tracerctl`, audit log, `/me` endpoints, hourly rollups, reconciliation
  report, banned-word list management.
- **Tests**: every endpoint scripted; audit log complete; reconciliation finds an injected drift.

### Step 8 · Journal and resilience (phase 8) — **Milestone B done**
- **Owner decides**: O-7 (journal retention), store-down policies confirmed, kill switches.
- **Build**: `journal` (record, writer, segment with gzip + AES-GCM, overflow), circuit breakers,
  retry budget, graceful shutdown, kill switches.
- **Tests (chaos)**: kill -9 under load (every acknowledged request in the journal); Redis down;
  PostgreSQL down; one backend killed; journal disk full; slow clients.
- **Experiments**: **E10** (failures confined), **E11** (cost of full recording).

## 3. Milestone C — smart

### Step 7 · Guard, fairness, content safety (phase 7) — **Milestone C done**
- **Owner decides**: O-4 (observe vs enforce for the open run), thresholds, actions, banned-word
  list, priority classes.
- **Build**: `guard` (identity, signals, SimHash, banned words, score, stage), IP and subnet limits,
  `router/fair.go` (deficit round robin), priority classes, abusive profiles in `loadgen`.
- **Experiment**: **E9** (noisy neighbour: normal clients' TTFT p99 with and without fair queuing);
  abuse detection > 95% caught, < 1% false positives.

## 4. Milestone D — proven

### Step 9 · Profiling and tuning (phase 9)
- **Procedure**: blueprint §4.2 (stage timers → ablation ladder → USE → scaling curve → pprof →
  hypothesis → owner decides → benchstat). Each change one entry in `docs/perf-log.md`.
- **Build**: Grafana dashboards, alerts, full metric set.

### Step 10 · Head-to-head with new-api (phase 10)
- **Owner decides**: the comparison method, written before running (survey §4 failure modes).
- **Build**: comparison harness; both at default production settings; configs and raw results kept.
- **Experiment**: **E12**.

### Step 11 · Real backends (phase 11)
- **Build**: real vLLM channels and cloud channels, vision input, Responses API, zero-downtime restart.
- **Experiments**: **E3–E6** repeated on the real GPUs; simulator vs reality gap reported.

### Step 12 · Open run and scaling (phase 12) — **Milestone D done**
- **Owner decides**: O-5 (date, window, success criteria), budget for the run, observe/enforce.
- **Checklist**: architecture §10 preconditions; 8-hour soak at 70% passed; restore test passed.
- **Run**: 8 hours of public traffic; then the report (scorecard §7).
- **Then**: two gateway instances sharing PostgreSQL and Redis; repeat E7/E8 across instances.

## 5. Decision calendar (when each open decision is needed)

| Decision | Needed before | Recommendation |
|---|---|---|
| ~~P1-5 error after the first byte~~ | step 1.3 | decided (D-42) |
| Standard workloads | step 2 | short, long, mixed, agent sessions |
| O-2 cloud providers and budgets | step 3.1 | providers chosen (D-46, D-48); no budget setting (D-51) |
| O-3 capacity thresholds | step 3.1 (provisional), step 4.4 (from 4090 runs) | GPUs prefill-token based; APIs RPM/TPM, plans by windows (D-47) |
| Does anything beat greedy? | end of step 3.2 | from E3/E5/E6 |
| Schema, key format, default limits | step 4.1 | in the step 4.1 brief |
| O-21 state on the hot path | step 4.2 | per-request Redis baseline first, then leases |
| Money unit, reservation cap (D-42), store-down policy | step 4.3 | integers; fail closed |
| Gateway server size, GPU server date | step 4.4 | — |
| Production billing / limiter strategy | end of step 5 | from E7/E8 |
| Admin endpoint list | step 6 | in the step 6 brief |
| O-7 journal retention | step 8 | 30 days on the server |
| O-4 guard mode for the open run | step 7 | observe + act on very high scores |
| Comparison method | step 10 | written first |
| O-5 open-run date and success | step 12 | report with the scorecard numbers |
| O-6 final names | any time | — |

## 6. Work that runs alongside

- **Serving side**: when the GPU server is ready, `inference-serving/docs/tuning-plan.md` T0–T6;
  results feed O-3 and the mock's `4090-35b` profile.
- **Docs**: after every step, `README.md` status, `modules.md` status, `code-map.md` (files created),
  `scorecard.md` (measured values), `decisions.md`, `memo/projects-map.md`.
- **Learning**: each step's brief lists the two or three ideas it needs (learning.md); the owner's
  two-minute explanation closes the step.

## 7. Gaps found in the audit of 2026-11-25 (documents against code)

| Gap | Where it belongs |
|---|---|
| no client keys: whoever reaches the address can spend. Since today a channel with a key refuses to start on a non-loopback address | 4.1 — **done** (step 4) |
| the body is read before anybody is authenticated | 4.1 (P4-3) — **done** |
| thinking is not off by default for APIs, although D-24 says so | P4-8 — **done** (BUG-31) |
| no output cap when the client sets none | 4.3 (P4-7) — **done** (BUG-54, 58, 81) |
| `capacity` has a spent counter that nothing fills; highlights claimed otherwise (corrected). `GET /admin/channels` leaves it out; money per model is in `GET /admin/usage` | 4.3, or delete it |
| a resting channel is visible in the request log only, not in `/metrics` | **done**: `tracer_places_resting` (read at scrape time) and `GET /admin/channels` |
| no check that a prompt fits a model's context; the provider's 400 is passed on | **decided (D-65)**: one limit, 1M tokens, enforced by the body bound without false refusals; a smaller model answers with its own 400 |
| answers cut without a word never rest a channel | **done** (BUG-28, 29) |
| attempts that fail are not priced | 4.3, second ledger |
| with one channel, a rest can outlive a short outage by up to 36 s | measured in `failover`; OPT-6 |
| `config` constants and `Estimate` for reservations exist and are unused until 4.3 | 4.3 |
| no dependency or vulnerability scan (`govulncheck`, `staticcheck` not downloaded) | **done** (both in check/release) |
| no CI server; the hooks and `make release` are the process | **done**: `make check` on GitHub Actions with PostgreSQL and Redis (`.github/workflows/check.yml`); the release stays on Colab |
| origin TLS (L11), backups, service file | 4.5 |

Order after step 4: journal (8, D-8) → fairness and abuse (7) → comparison with new-api (10) → open run (12). Admin REST API (6) when something other than the owner's shell needs it.

## 8. Scope and versions: a small new-api (D-55; replaces the order of steps 4–12 above, whose contents stay the reference)

| Version | Contents | Interview point | Online for |
|---|---|---|---|
| **v1 keys** | PostgreSQL schema and migrations; keys (4.1); REST admin API for accounts, keys, channels (read), with an audit log and `tracerctl` over it (D-33); deploy (4.5) | transactions, schema, snapshot and revocation, separate private listener | the owner and the owner's agents |
| **v2 limits and money** | Redis limits by one Lua script with a local fallback (4.2); reserve and settle in PostgreSQL, two ledgers, output cap (4.3); prices and credit in the admin API; cache salt (4.4) | atomic scripts, conditional update, idempotency, what happens when a store dies; E7 (row lock against Redis script), E8 | invited people |
| **v3 journal and queue** (D-60) | full journal: every request and answer, encrypted, one writer, never blocks the request, never loses a line (8; E11); a simple fair queue: while no channel can take a request it waits, round robin between keys, up to a deadline (E9). Abuse detection and leak prevention later | async durable writes, kill −9, fairness | readers of the journal |
| **v4 proof** | comparison with new-api (E12); soak; 8-hour open run; report | one honest table, real traffic | the open run |

**The queue without GPUs**: what is scarce is a channel's concurrency and the seconds until a rest ends. A request that no place can take now waits, if the earliest time is within its deadline, in a queue that is fair between keys; otherwise 429/503 with the time.
The channel's concurrency is a fact of its contract (one optional setting per channel). Built in v3, because fairness needs keys.

**Where Redis and PostgreSQL stand** (D-58, phases/step-4-accounts.md §11): money must be exact and durable → PostgreSQL, always. Limits are shared, short-lived and may be approximate → Redis, **optional**: without it limits count per instance. Neither is on the request path (escrow). E7 also runs money in Redis, to show why not. Each step is built, tested and measured (step ledger, §12 there).

| Like new-api, kept | Left out |
|---|---|
| OpenAI chat in and out, several channels with failover, model mapping | 40+ provider formats, Anthropic and Gemini formats, images, audio, embeddings, rerank, realtime, task APIs |
| keys with models, limits, expiry; accounts with a balance | user sign-up, OAuth logins, groups and ratios, teams, invitations |
| prices per model, ledger, usage queries | payments, top-up, redemption codes, subscriptions, invoices |
| REST admin API, command line | web console, themes, announcements, chat page, playground |
| request log and full journal | drawing logs, data boards |
| ours only: measured overhead, defined concurrency, abuse scoring, fair queue, fault experiments | GPUs, simulator, cache belief (D-53); local leases; response cache; plugins |

Can it go online after 4.1? 4.1 alone no; **v1** for the owner (the provider plan bounds the damage of a lost key, revoked within 5 s); invited people need v2; strangers need v3.

Estimated size (a guess from what was built so far): v1 and v2 about the size of step 3.1 each, v3 somewhat larger.
