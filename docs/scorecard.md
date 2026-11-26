# Scorecard

What the finished gateway should be able to show, how each number is measured, and the phase that
produces it. Targets are estimates written before any code (2026-11-22); each one is replaced by the
measured value when its phase ends. Project goal: strong measured data and a defensible design (D-17).

## 1. Gateway performance (mock upstream, no GPU noise)

Measured with the Go load generator (phase 2) against the mock upstream (phase 0) on the gateway
server size chosen for deployment; the mock runs on another machine so it does not share CPU.

| Metric | Target | How | Phase | First look (step 1.6, laptop, not yet the load generator) |
|---|---|---|---|---|
| Added latency (gateway vs direct to mock), p50 / p99 | < 0.5 ms / < 2 ms | same request through the gateway and directly; difference of TTFT | 1, re-measured at 9 | **41 µs / 50 µs** (sequential, instant upstream, `TestAddedLatency`) |
| Concurrent streaming connections per instance | ≥ 10,000 on 4 vCPU / 4 GB | open-loop ramp until p99 added latency doubles or memory runs out | 1, 9 | 2,000 held at once in the leak test; the ramp is phase 2 (E2) |
| Memory per open stream | < 100 KB | heap and RSS at N streams ÷ N | 1, 9 | **63 KB heap**, 4 goroutines (all net/http) at 500 streams (`make e2e`); RSS in phase 2 |
| Non-streaming throughput with auth + limits + billing | several thousand to 10,000 req/s | closed loop, mock answers at once | 5, 9 | — |
| No goroutine leak | 0 extra goroutines after 2,000 streams close or clients disconnect | `runtime.NumGoroutine` before and after | 1 | **pass**: 2,000 at once, half abandoned, back to baseline |
| Client disconnect cancels upstream | 100% | mock counts cancelled requests | 1 | **100%** (40/40 fake upstream, 30/30 real mockllm) |

### 1.1 Cloud run (2026-11-25, Colab, 8 vCPU AMD EPYC 7B12; gateway on 4 vCPU = 2 cores; commit aaaa07d, **before** BUG-17..22 and step 3.1; a rerun on an Intel 2.2 GHz machine was running)

| Question | Number | Note |
|---|---|---|
| E1: gateway minus direct, time to first content, p50 | 0.69 ms at 50/s, 0.62 at 200/s, 0.51 at 500/s, 0.43 at 1,000/s, 0.37 at 2,000/s | difference of medians, client view; **above the 0.5 ms target at low rates**; falls with load, which points to wake-ups of an idle machine, not proven |
| E1: same, p99 | 0.87, 0.77, 0.64, 1.11, 0.93 ms | difference of p99s, not the p99 of the difference; target < 2 ms met |
| E1: the gateway's own time, mean | 0.13–0.20 ms | included connecting (BUG-19) |
| E1: CPU per 1,000 requests | 0.70 s at 2,000/s to 1.28 s at 50/s | 512 tokens in, 16 out |
| E2: streams at 5 tokens/s each | 6,060 open, all complete, valid | at 8,130 also all complete, but the generator was late (run invalid) |
| E2: memory per open stream | 72–87 KB RSS, 70–84 KB heap | target < 100 KB met |
| E2: 30 tokens/s each | 2,020 open (about 60,000 events/s), valid | at 2,500 and above the generator was late: its limit, not shown to be the gateway's; first-content p50 +2.3 ms, p99 +9 ms at 2,020 |
| E2: CPU | about 32 µs per forwarded event | 9.5 s per 1,000 requests of 300 tokens |
| repeatability, the same thing twice | TTFT p50 −0.6%, p99 −1.6% | within ±5% and ±15% |
| capacity of one simulated 4090 (estimate profile) | short 2.5/s, mixed 1.72/s, agent 0.48/s | 95% of requests within 2 s and 33 ms; long has none: even 0.1/s gives 75%, the long prompts alone take more than 2 s to prefill. The agent search met a noisy, non-monotone region (95.5% to 97.2%), so its figure is rough |

### 1.2 Cloud rerun (2026-11-25, Colab, 8 vCPU Intel 2.2 GHz, gateway on 4 vCPU; commit baaffc4: with step 3.1, before BUG-23..27)

Another and slower machine than §1.1 (direct alone takes 0.80 ms at 50/s here), so rows are comparable inside this table only. Repeatability and capacity were stopped before they finished.

| Question | Number | Note |
|---|---|---|
| E1: first content from the actual send, gateway minus direct, p50 | 0.73 ms at 50/s, 0.63 at 200/s, 0.53 at 500/s, 0.47 at 1,000/s, 0.42 at 2,000/s | 3 repeats; target 0.5 ms missed below 1,000/s; same shape as §1.1 |
| E1: same, p99 | 0.82, 0.78, 0.65, 0.92, 2.18 ms | at 2,000/s the generator was nearly late (lag p99 7 ms, spread 16%), so that row says little; target < 2 ms met below it |
| E1: the gateway's own time, mean | 0.12–0.18 ms | without connecting (BUG-19 fixed); so most of the 0.4–0.7 ms is **not** the gateway's code (OPT-5) |
| E1: CPU per 1,000 requests | 0.79 s at 2,000/s to 1.48 s at 50/s | |
| E2: streams at 5 tokens/s | 4,060 open, valid, all complete; 8,240 also all complete but the generator was late | |
| E2: 30 tokens/s each | 1,520 open (about 45,000 events/s), valid | above: generator late |
| E2: memory per stream | 5 tokens/s: 77–100 KB RSS, 71–92 KB heap; 30 tokens/s: 113–137 KB RSS, 68–128 KB heap | target < 100 KB met for slow streams only |
| E2: CPU | about 36 µs per forwarded event | 10.9 s per 1,000 requests of 300 tokens |

### 1.3 A provider that fails 20% of its requests (experiment `flaky`, laptop, 200 requests/s, 3 repeats)

| Version | One channel answers | Reached the provider | Two channels answer |
|---|---|---|---|
| before BUG-27 (d11a47b) | 0 of 16,885 | 67 | 100% |
| overlap fixed only (42e8311) | 0% | 105 | 100% |
| **overlap and time (cbfec0b and later)** | **80.0%** (the provider's own rate) | all 18,089 | 100% (20% of them at the second place) |

One run of the first row ("two") was invalid (generator late); the 0% rows were valid.

### 1.4 Cloud runs of 2026-11-26 (Colab, 8 vCPU Intel 2.2 GHz, gateway on 4 vCPU)

Colab 1 ran the experiments on 2505b56 (before BUG-28..33); Colab 2 ran the whole release on Linux on bdbea2c (with them): 43 of 44 steps passed (race 15×, interleavings, mutations, fuzz, stress plain and race with 0 race reports), the 44th was the `failover` pass mark, now derived from the rule (1.12).

| Question | Number | Note |
|---|---|---|
| E1: gateway minus direct, first token p50 | 0.71 / 0.63 / 0.47 / 0.41 / 0.40 ms at 50 / 200 / 500 / 1,000 / 2,000 per s | same shape as §1.2 (OPT-5) |
| E2: streams at 5 tokens/s | 6,000 open valid (300/s); 8,000 at 400/s all complete, lag p99 10.25 ms at the validity line | 78–101 KB RSS per stream |
| E2: 30 tokens/s | 2,000 open valid (about 60,000 events/s); above, the generator is late | |
| repeatability | first token p50 +1.5%, p99 −0.1% | within ±5% |
| capacity, simulated 4090 | short 2.5/s, mixed 1.72/s, agent 0.48/s | as §1.1 |
| flaky | one channel 80.0% (the provider's own), two 100% | both versions |
| limit | 81.1–81.8% answered against 83.1% direct, with 18% fewer sends to the provider | |
| **failover, one channel** | **33.6% before BUG-30, 80.7% after** (the provider is down 10 of 60 s: 83.3% is the ceiling) | a guessed rest is 5–6 s when alone |
| failover, two channels | 100%; 1.101 sends per request | 5 s of double sends by design (BUG-27's rule) |
| overload, burst | as designed: no cap 100%; the 500 cap refuses above it | |

Local runs on the final branch: `make check` all ok (with the database tests), stress plain and race: 0 race reports, 0 panics.

Colab 3 (`lgw-rel`, Go 1.26.11 + native PostgreSQL 16 + `staticcheck` + `govulncheck`) ran `scripts/test.sh release` on `edfd00f` (with R1–R13 and BUG-42): **46 of 48 steps passed** — `format`, `vet`, `linux`, `static`, `staticcheck`, `unit-race`, `user-races`, `e2e`, `stores` (PostgreSQL 16), `races-cpu1/4/8` (15/15), `interleavings` depth 11 (10,697,813 histories), `mutations` (14/14), `users-long`, `large-race`, 8/9 60 s fuzz targets, `corpus`, `stress` plain+race (1,006 s, 0 race reports, 0 panics), `repeatable`, all 5 fault experiments (`flaky`, `limit`, `failover` 100% with 1.101 sends/req, `overload`, `burst`), `bench`, and `govulncheck` (0 vulnerabilities). The 2 failures (`fuzz-FuzzParseChat` and `coverage`, which re-ran the generated fuzz file) shared one test bug: `"streAm":true` matched Go's case-insensitive `encoding/json` struct decode (BUG-43, fixed in `fead6be` and re-fuzzed 20 s / 3.82M execs with 0 failures). Total statement coverage with PostgreSQL store tests: 88.2%. Live provider test (`LIVE=1 make live`, Command Code) passed 100% (BUG-31 verified: 0 reasoning tokens by default on stream and non-stream; BUG-42 fixed nested JSON error unwrapping). Colab session `lgw-rel` stopped.

## 2. Billing under concurrency (the hot-account problem)

One key, 500 concurrent requests; then 10,000 keys with light load each.

| Strategy | Reservations/s (target) | p99 reservation latency | Billing error |
|---|---|---|---|
| PostgreSQL row lock | thousands | grows with contention | 0 |
| Redis Lua | tens of thousands | flat | 0 (after ledger sync) |
| Local lease | hundreds of thousands | in-memory | bounded overspend window, documented |

Error is checked by the billing accuracy checker: expected cost from the mock's exact token counts
vs ledger total. Phase 4–5.

## 3. Scheduling (the design argument)

Same mock backends (three, with prefill cost proportional to input tokens, as measured in
`inference-serving/docs/results.md`), same mixed workload (short chats plus 10–20% 8K prompts).

| Policy | Expected result |
|---|---|
| Round robin | baseline; long prompts pile up on one backend and stall its streams |
| Least in-flight requests | better, but a backend with three 8K prompts looks "light" |
| Least in-flight prefill tokens | follows the measured cost |
| P2C on prefill-token load (final) | close to the best, robust to stale load data and to several gateway instances |
| P2C + prefix-cache affinity, bounded by load (D-36, phase 3b) | higher prefix-cache hit rate and lower TTFT on agent sessions without worse TTFT p99 (E4) |

Published as one chart (goodput is the main metric, first-principles.md §2): TTFT p99 and share of streams meeting the 30 tok/s floor vs offered load,
four lines. Expected gain of the final policy over round robin at high mixed load: tens of percent in
TTFT p99 (to be measured). Repeated on the real 4090 backends in phase 11. Phase 3.

## 3b. Allocation (the core; allocation.md)

| Metric | Target | First look (2026-11-25, rough simulation, not E6) | Step |
|---|---|---|---|
| API money of greedy against the best fixed price in hindsight | within 10% | within 7% (0.3× to 4× load, two Mooncake traces) | 3.2, E6 |
| API money against sending everything to the API | – | conversation 2.05 vs 11.33 at 0.3× load, 8.36 vs 11.33 at 4× | 3.2 |
| Cost of one decision, 10 places | < 2 µs, 0 allocations | ordering 0.15 µs (5 allocations); reserve and give back 0.18 µs; whole dispatch with 2 places 0.9 µs, 21 allocations: the **allocation target is not met** | 3.1f |
| Building a translated body, 8K tokens | constant in size | built: 0.26 µs, 536 B (0.37 µs with the Command Code rules); the bare idea measured 54 ns, 160 B; a copy 2.0 µs, 33 KB | 3.1d |
| Error of predicted time to first token | reported | not measured | 3.2 |
| Settings an owner has to make per channel | ≤ 10 | 6 (id, base_url, key_env, profile, models, access) | 3.1a |

## 4. Head-to-head with new-api

Same machine, same mock upstream, same load profiles, both at default production settings; configs
and raw results published (product.md §6). No result is assumed in advance: new-api is also Go, so
plain forwarding speed may be close.

| Compared | Why it matters |
|---|---|
| Added latency p50 / p99 | cost of the gateway itself |
| Maximum concurrent streams, memory per stream | how many users one server holds |
| CPU per 1,000 req/s | server cost |
| Billing accuracy under one hot key | correctness under concurrency |
| TTFT p99 under mixed load with three backends | load-aware scheduling vs weights / priorities |
| Features: abuse scoring, full request journal | present or not |

Phase 10.

## 5. Abuse detection

Synthetic abusive clients from the load generator (key sharing across many IPs, duplicate prompts,
request floods, max-length prompts) mixed into normal traffic.

| Metric | Target |
|---|---|
| Abusive clients throttled or blocked | > 95% |
| Normal clients affected (false positives) | < 1% |
| Normal clients' latency while abuse runs | unchanged within noise (fair queuing) |

Phase 7. Repeated on real traffic in the open run, where every decision is in the journal.

## 6. Resilience and the journal

| Metric | Target | Phase |
|---|---|---|
| Journal records lost under overload | 0 | 8 |
| Upstream killed mid-stream | only its own streams fail; new requests go elsewhere within one health interval | 8 |
| Graceful restart | in-flight streams finish; no request lost | 8, 11 |

## 7. The open run (8 hours, real traffic)

Capacity ceiling: the GPU side (3 × 4090, roughly 100+ short streams at the floor, see
`inference-serving/docs/tuning-plan.md`), plus third-party spill-over within the budget (O-2).
The gateway itself is not expected to be the limit.

Report contents: peak concurrency and request rate, TTFT / TPOT percentiles over time, share served
by self-hosted vs third-party, ledger reconciliation (target: exact), detector actions with examples
and false positives, incidents and what fixed them. Phase 12.

## 8. What the project will not claim

Multi-region deployment, distributed consensus, or very large QPS. Horizontal scaling is shown with
two instances sharing PostgreSQL and Redis (phase 12), as evidence for the scaling path.
