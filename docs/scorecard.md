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
| Cost of one decision, 10 places | < 2 µs, 0 allocations | not measured | 3.1f |
| Building a translated body, 8K tokens | constant in size | 54 ns, 160 B (a copy: 2.0 µs, 33 KB) | 3.1d |
| Error of predicted time to first token | reported | not measured | 3.2 |
| Settings an owner has to make per channel | ≤ 10 | design: 6 kinds | 3.1a |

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
