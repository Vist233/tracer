# First principles

Why this project exists, what it must therefore do, and how experiments turn it into evidence.
Every other document follows from this one. Written 2026-11-23 from the owner's stated goals and the
survey (survey.md). Full list of controls: [controls.md](controls.md).

Core allocation problem and algorithm: [allocation.md](allocation.md).

## 1. What the owner actually wants

Stripped of features, the owner asked for four things:

| # | Want | Said as |
|---|---|---|
| W1 | **A signature project for job hunting** that an interviewer believes | "个人的标志项目之一用于求职", D-17 |
| W2 | **A real system**, deployed on the owner's domain and used every day by the owner's own agents | "和真的一模一样就是真的", "能够真实使用" |
| W3 | **Backend skill in a real setting**: PostgreSQL, Redis, concurrency | "学习后端知识 使用 redis 以及 pgsql" |
| W4 | **Ownership by understanding**: the owner makes every core decision and can explain every module | "所有关键的决策都给我", D-37 |

An interviewer believes a project when four things are true at once. These are the real
requirements; everything else is a means:

1. **It is real**: running, reachable, used by real clients, survives real traffic (W1, W2).
2. **The problem is hard for a reason** the interviewer recognises, not hard because of
   accidental complexity (W1, W3).
3. **Every claim has a number**, measured against a fair baseline, reproducible (W1).
4. **The owner can defend every decision**: options, trade-off, why this one, what the data said (W4).

## 2. What the system fundamentally is

**The gateway is a resource allocator.** Two scarce resources are shared by many clients:

| Resource | Why scarce | Unit it is spent in |
|---|---|---|
| **GPU time on three 4090s** | prefill is compute-bound (cost ∝ input tokens), decode is bandwidth-bound (each extra stream slows every stream), KV memory caps concurrency | input tokens (prefill), output tokens × concurrent streams (decode), resident tokens (KV) |
| **Money for third-party APIs** | paid per token, capped budget (O-2) | currency, via price per input / cached-input / output token |

Everything else is either **protecting the gateway itself** (connections, memory, CPU) or
**proving what happened** (timings, journal, ledger).

From this, every feature answers one of five questions:

| Question | Features | Module |
|---|---|---|
| **Who** is asking, and may they? | keys, accounts, IP identity, guard | auth, guard |
| **How much** may they take? | RPM, TPM, concurrency, spend caps, balances, budgets, global caps | limiter, billing |
| **Where** should it run? | split self-hosted / third-party, GPU choice, cache affinity, spill-over | router |
| **When** may it run? | admission, queue with deadline, fair queuing, priorities | router (admission) |
| **What happened?** | timings, metrics, journal, ledger, reconciliation | telemetry, journal, billing |

The service promise that defines "good" is already decided: **every stream ≥ 30 tok/s
(TPOT ≤ 33 ms) and TTFT p99 < 2 s** (D-9, D-29). So the single number that measures the allocator is:

> **Goodput** = requests per second that complete within both targets.
> Secondary: cost per good request (third-party money ÷ goodput), and the gateway's own overhead.

Throughput alone is the wrong metric: a GPU at 100% batch size that breaks the 30 tok/s floor for
everyone has high throughput and zero goodput.

## 3. Why the problem is hard (the parts an interviewer recognises)

| Hard part | Root cause | Our answer | Evidence |
|---|---|---|---|
| Requests have wildly different cost | an 8K prompt ≈ 16 short ones in prefill; output length unknown in advance | count in-flight **prefill tokens**, reserve `max_tokens`, correct after | E3 |
| Load information is stale | metrics are scraped every few hundred ms; many requests arrive in between | one gateway's own counts are exact and bridge the gap; P2C matters with several instances | E3, sim |
| Locality vs balance | cache hits make a busy GPU attractive | both are in one number: queue plus *uncached* tokens (allocation.md §2) | E4 |
| Places bill differently | GPU seconds, dollars, credits, tokens, requests | one definition of worth: what a unit saves elsewhere | research-allocation.md, E6 |
| Overload must degrade, not collapse | admitting more than the floor allows breaks every stream | admission control with deadline; spill-over within budget | E5, E6 |
| Money under concurrency | hundreds of writers on one balance | reserve → settle; three strategies compared | E7 |
| Limits are distributed state | several checks per request, shared across instances, must be atomic and fast | one Redis Lua call, reserve-before / correct-after, local fallback | E8 |
| Fairness | one heavy client can starve others on a shared key | per-IP limits, deficit round robin in the queue | E9 |
| Thousands of long-lived streams | goroutines, buffers, cancellation, slow readers | streaming proxy with bounded buffers, context cancellation | E1, E2 |
| Never lose a record, never block | disk is slower than traffic in bursts | async journal with spill and stop-admitting | E11 |

Each of these maps to a known body of knowledge (load balancing, admission control, transactions,
distributed rate limiting, fair queuing, backpressure). That is what makes them defensible.

## 4. How the design satisfies each requirement

| Requirement | Design response | Where |
|---|---|---|
| Real | deploy on `llm.<domain>` behind Cloudflare; own agents use it daily from milestone A; stays up before it gets clever (D-35) | master-plan §5 |
| Hard for a reason | the nine parts in §3, nothing else added for show | features.md priorities |
| Every claim has a number | every core decision is a knob with a baseline; ablation runs on the same trace and seed; offline simulator for sweeps | design.md §4 |
| Defensible | one decision entry per choice; brief before, walk-through after; two-minute explanation per module | modules.md §1 |
| Fast | hot path in memory plus one Redis round trip; per-stage timing; budgets set before code | master-plan §4.3 |

## 5. Experiments that produce the data

Rules for good data: fair baselines (the simplest reasonable policy, not a strawman); same trace,
seed and machine; one knob changed at a time; spread over repeated runs reported; configs and raw
results kept; simulation compared with reality.

| # | Question | Variants (knobs, design.md §4) | Workload | Main metric |
|---|---|---|---|---|
| E1 | What does the gateway itself cost, stage by stage? | direct to mock · gateway with every knob at baseline · add one stage at a time | short streams, open loop | added latency p50/p99 per stage |
| E2 | How many streams does one instance hold? | full system | ramp of slow streams | streams at p99 doubling, memory per stream, goroutines |
| E3 | Which GPU choice gives the most goodput? | round robin · least requests · least prefill tokens · P2C prefill | mixed: short chats + 10–20% 8K prompts | goodput, TTFT p99, share meeting the floor |
| E4 | Does cache affinity pay off? | load only · load + uncached tokens (the table) · forced affinity | agent sessions (long shared prefixes) | prefix-cache hit rate, TTFT p50/p99, load imbalance |
| E5 | What does admission control buy under overload? | admit all · queue with deadline | arrival rate 0.5× → 2× capacity | goodput curve vs offered load |
| E6 | What is the cost of keeping the promise, and does pricing GPU time pay? | no spill · greedy (GPU while the promise holds) · resource price | overload + long prompts | goodput, cost per good request, budget used |
| E7 | Which billing strategy, and at what price? | row lock · Redis Lua · local lease | one hot key × 500 concurrent; 10,000 cold keys | reservations/s, p99, billing error |
| E8 | Which limiter is accurate enough and fast enough? | fixed window · sliding window · token bucket; count-after vs reserve-before | bursts at window edges; huge requests | overshoot vs limit, added latency |
| E9 | Does fair queuing protect normal users? | FIFO · deficit round robin by key / IP | one heavy client + many normal | normal clients' TTFT p99 |
| E10 | How does it behave when parts fail? | — | Redis, PostgreSQL, one GPU, journal disk, slow client | errors confined, recovery time, invariants hold |
| E11 | What does full recording cost? | journal off · on | E1 workload at high rate | added latency, throughput |
| E12 | Head-to-head | ours (production config) · new-api | E1, E3, E7 workloads | survey §4 failure modes |

E3–E6 run first in the simulator (seconds per sweep), then on the mock, then on the real GPUs in
phase 11. Expected headline results are hypotheses, not claims, until measured.

## 6. What the owner needs to understand, in order

The owner does not write code but must be able to explain the system to the level of detail of
this list. Each item is covered by a module brief and a walk-through.

1. How an LLM server spends its time (prefill vs decode, batching, KV cache) — why tokens, not
   requests, are the unit. *(phase 0, mock)*
2. How a streaming proxy works and what one stream costs the gateway. *(phase 1)*
3. How to measure latency honestly: open loop, percentiles, coordinated omission. *(phase 2)*
4. How the router chooses, why with stale data, and what each knob does. *(phase 3, E3–E6)*
5. How money stays correct under concurrency. *(phases 4–5, E7)*
6. How every limit is checked in one round trip and released even on crashes. *(phases 4, 7, E8)*
7. How fairness and abuse detection work. *(phase 7, E9)*
8. How nothing is lost and nothing blocks. *(phase 8, E10–E11)*
9. How to find and prove a performance improvement. *(phase 9)*

## 7. The system as data flow, and the optimizations that follow

Seen from first principles the gateway moves three kinds of data. Each has a floor cost that cannot
be removed, and every optimization either approaches that floor or removes work from a slower flow.

| Flow | What moves | Floor cost | Where it is spent per request |
|---|---|---|---|
| **Bytes** | request body in, tokens out | two network hops and one copy | parsing, buffering, flushing |
| **State** | decisions that need shared facts: limits, credit, backend load | reading memory | Redis / PostgreSQL round trips (100 µs – ms) |
| **Compute** | GPU work: prefill and decode | the tokens the client really needs | seconds per request |

The scale difference decides the priorities: the gateway's own byte work is microseconds, a state
round trip is hundreds of microseconds, and GPU work is seconds. **The largest gains come from
removing GPU work, then from removing state round trips, then from byte work.**

### 7.1 Compute: the cheapest token is the one not computed

- **Prefix-cache affinity** sends a request where its prefix is already computed (agent sessions
  resend the whole history every step): saves prefill seconds (E4).
- **Cancellation** stops decode for clients that left.
- **Admission control** refuses work that would break the floor for everyone (goodput, not throughput).
- **Right-sizing output**: a default `max_tokens` cap; thinking off by default (D-24).
- Later, measured first: exact-match response cache; deduplicating identical in-flight requests.

### 7.2 State: coordinate per batch, not per request

Per-request coordination (one Redis call for limits, one PostgreSQL update for credit) puts a
network round trip on every request. The deeper design is **local-first state with asynchronous
coordination**: each gateway instance holds a lease (a block of tokens or credit) in memory, spends
it with no I/O, and refills or returns it in batches through Redis or PostgreSQL. The hot path then
touches only memory; the cost is a bounded overspend window per instance (the size of one lease),
which is documented and measured.

This is the same idea as the "local lease" billing strategy, applied to rate limits too. It is
compared, not assumed: per-request Redis is the baseline, local-first is the candidate (E7, E8).
Decision O-21.

With one gateway instance (the first deployment), Redis is not needed for correctness at all; it is
used because instances will be added (phase 12) and because it is a learning goal (D-18).

### 7.3 Bytes: touch each byte once

- Forward the request body as received; never decode and re-encode it (module-design.md M2).
- Extract the few needed fields with one pass; estimate tokens from the byte length of the body
  (the same rule as the mock), so the hot path never decodes `messages`.
- In the stream, find event boundaries only; decode just the usage event at the end.
- Pooled buffers; no extra goroutine per stream.
- Flush per event (latency first); coalescing flushes is a measured, owner-approved change only.

### 7.4 Records: write sequentially, off the path

Logs, journal and ledger entries are appended sequentially by background writers in batches;
nothing on the request path waits for a disk.
