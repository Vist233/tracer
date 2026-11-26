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

### 1.5 Full Linux release run (Colab 3 `lgw-rel`, 2026-11-26, commit `edfd00f`)

Environment: 8 vCPU Intel Xeon 2.20 GHz, 50 GB RAM, Linux amd64, Go 1.26.11, native PostgreSQL 16 (`127.0.0.1:5432/tracer`), `staticcheck` 2026.2.2, `govulncheck` v1.10.0. Includes R1–R13 and BUG-42. **46 of 48 steps passed**; the 2 failures (`fuzz-FuzzParseChat` and `coverage`, which re-ran the generated fuzz file) shared one test bug (BUG-43: `"streAm":true` matched Go's case-insensitive struct `json.Unmarshal`), fixed in `fead6be` (re-fuzzed 20 s / 3.82M execs, 0 failures; local `make check` 18/18 ok on `743a386`).

#### Correctness, security and stress (`scripts/test.sh release`)

| Check | Result | Key numbers |
|---|---|---|
| `format`, `vet`, `linux`, `static`, `staticcheck` | 5/5 ok | Linux amd64/arm64 build clean; 0 staticcheck warnings |
| `govulncheck` (Go 1.26.11) | ok | **0 vulnerabilities** (Go 1.26.4 had 18 on our paths) |
| `unit-race`, `user-races`, `e2e`, `stores` (PG 16) | 4/4 ok | e2e flaky 240/300, heap +64.5 KB/stream; all store/admin/gateway DB tests ok under `-race` |
| `races-cpu1/4/8` × 5 | 15/15 ok | 0 data races across 1, 4 and 8 CPUs |
| `interleavings` (depth 11) | ok | **10,697,813 histories**, 0 violations |
| `mutations` (`scripts/mutate.sh`) | ok | **14/14 caught** |
| `users-long` (5×), `large-race` (3×) | 2/2 ok | 0 leaks, 0 races |
| 60 s fuzzing (9 targets) | 8/9 ok | only fail: `FuzzParseChat` (BUG-43 test bug, fixed in `fead6be`, 3.82M execs ok) |
| `stress` plain (`TestStressA/B/C`) | ok | Hold **5,000 open streams**: 0 bad, **+67.8 KB/stream heap**, **+74.2 KB/stream RSS** (< 100 KB target), probe TTFT p50 +0.51 ms (201.69 vs 201.18 ms); Overload 7,500 vs 5,000 cap → 5,000 ok, 2,500 refused (**p50 470 µs**, p99 19.87 ms); Chaos 2 min: **45,605 reqs**, 0 panics, 0 leaks |
| `stress` race (`-race` build) | ok | Hold 1,500 open streams, 0 bad; Overload 2,400 vs 1,600 cap → 1,600 ok, 800 refused (p50 840 µs); Chaos 5 min: **113,516 reqs**, **0 race reports**, **0 panics**, 0 leaks |
| Statement coverage (with PG 16) | 88.2% total | `route` 100.0%, `observe` 97.1%, `capacity` 96.6%, `proxy` 94.5%, `admin` 93.4%, `protocol` 93.1%, `config` 91.6%, `telemetry` 90.4%, `provider` 90.3%, `dispatch` 89.2%, `parse` 88.9%, `jsonscan` 88.6%, `pipeline` 87.8%, `auth` 86.4%, `server` 86.3%, `store` 71.1%, `gateway` 69.6% |

#### Fault and repeatability experiments (Colab 3, 3 repeats each, 5/5 + repeatable passed)

| Experiment | Variant / rate | Good | Goodput/s | Gateway overhead (mean) | Highlights |
|---|---|---|---|---|---|
| `repeatable` | a / b (2/s) | 100.0% | 2.12 / 2.12 | 0.178 / 0.190 ms | TTFT p50 165.24 vs 167.34 ms (+1.3%), TPOT p50 10.66 vs 10.66 ms |
| `flaky` (20% fail) | one / two (200/s) | **80.0% / 100.0%** | 160.43 / 200.36 | 0.116 / 0.250 ms | matches provider's 80% single-channel ceiling; 100% with failover |
| `limit` | direct / gateway (200/s) | 83.1% / **81.1%** | 166.23 / 163.77 | 0.119 ms | **18.7% fewer upstream calls** (14,699 vs 18,089) |
| `failover` (10 s/60 s down) | one / two (200/s) | **80.6% / 100.0%** | 161.25 / 199.12 | 0.115 / 0.178 ms | single-channel near 83.3% ceiling; two-channel 35,975/35,975 ok, **1.101** sends/req (mark 1.12) |
| `overload` | cap500 / nocap (200/s) | 45.8% / 100.0% | 91.55 / 200.95 | 0.139 / 0.162 ms | cap500 holds peak open at exact 500 with flat TTFT p99 72.77 ms (vs 77.81 ms uncapped, 1,030 open) |
| `burst` | gateway (200 / 500/s) | **100.0% / 100.0%** | 168.79 / 420.26 | 0.145 / 0.143 ms | 47,779/47,779 ok at 500/s; added TTFT p50 +0.61 ms (1.66 vs 1.05 ms) |

#### Microbenchmarks on Linux Intel Xeon 2.20 GHz (Colab 3, Go 1.26.11)

| Benchmark | Measured | Comparison / note |
|---|---|---|
| `Valid32KB` vs `StdlibValid32KB` | **37.0 µs (860 MB/s, 0 B, 0 allocs)** | **3.3× faster** than `encoding/json.Valid` (121.4 µs, 262 MB/s) |
| `ParseChat8K` (32 KB) vs `StdlibUnmarshal8K` | **37.8 µs (841 MB/s, 688 B, 8 allocs)** | **7.2× faster, 48× less memory** than `json.Unmarshal` (271.0 µs, 33.1 KB) |
| `Translate` (2 KB / 31 KB / 800 KB) | **0.98 / 0.90 / 0.95 µs, 536 B, 9 allocs** | **O(1)** constant time and allocation up to 800 KB (byte splice) |
| `CommandCodeTranslate8K` | **1.31 µs, 696 B, 10 allocs** | profile rules + default thinking off |
| `SSENext` / `ClassifyChunk` | **227 ns (0 allocs)** / **807 ns (48 B)** | per SSE event |
| `Who` / `WhoWrongKey` | **470 ns / 448 ns (48 B, 1 alloc)** | ~2.1M key checks/s, **214 B/key** (`Snapshot10K`: 25.8 ms for 10,000 keys) |
| `Decide10` / `ReserveSuccess` / `Run8K` | **284 ns** / **274 ns** / **3.56 µs** | in-memory route + capacity + dispatch |
| `Observe` / `CounterInc` | **25.5 ns** / **9.45 ns** (0 allocs) | metrics hot path |
| `Grant` / `Flush1000` (PG 16) | **3.77 ms** / **43.5–46.1 µs/entry** | background-only PG writes (1,000 charges + 1,000 attempts in one statement) |

#### Live provider verification (2026-11-26, Command Code)

`LIVE=1 make live` passed 100% (43.3 s): BUG-31 verified (`reasoning_tokens = 0` by default on both stream and non-stream; `reasoning_effort: "low"` produces reasoning tokens), prefix cache hit observed (5,415 prompt → 5,376 cached), client cancel accounted cleanly, 0 secrets or prompts leaked in logs; BUG-42 (nested JSON error unwrapping) caught and fixed. Colab session `lgw-rel` stopped.

### 1.6 Full Linux release run with budget and Redis (Colab 4 `lgw-rel4`, 2026-11-26, commit `978253c`)

Environment: 8 vCPU Intel Xeon 2.20 GHz, 50 GB RAM, Linux amd64, Go 1.26.11, native PostgreSQL and Redis (`redis-server --maxmemory-policy noeviction`). Step 4 v2 (budget, optional Redis, scale-out), **before** the fix-review4 fixes (BUG-57..64, 67) and the rename to Tracer (module still `llmgateway`). **`RELEASE-EXIT 0`: 48 of 48 steps passed** (Docker steps skipped: no Docker on Colab; `live` not run). Logs: `bin/colab4/` (local, not committed).

The local `make release` on the same commit (macOS, Docker, other tests at the same time) failed only `stress` B/C and `experiment-overload`/`burst`, every failure a client-side status 0 (out of local sockets); the same four steps pass here on a quiet Linux machine, and `docker-stress` passed locally. So those were the laptop, not the gateway.

| Check | Result | Key numbers |
|---|---|---|
| `format`, `vet`, `linux`, `static`, `staticcheck`, `govulncheck` | 6/6 ok | 0 staticcheck warnings; **0 vulnerabilities** |
| `unit-race`, `user-races`, `e2e`, `stores` (PG + Redis) | 4/4 ok | e2e flaky 240/300, heap +64.9 KB/stream; `TestRedisSlots`, `TestTwoBudgetsShareRedis` ok; the two outage tests skipped (they stop Docker containers: BUG-65) |
| `races-cpu1/4/8` × 5 | 15/15 ok | 0 data races |
| `interleavings` (depth 11) | ok | **10,697,813 histories**, 0 violations |
| `mutations` | ok | **23/23 caught** (14 in §1.5, + 9 budget/escrow mutants) |
| `users-long`, `large-race`, `corpus` | 3/3 ok | 0 leaks |
| 60 s fuzzing (9 targets) | **9/9 ok** | BUG-43 fix confirmed on Linux |
| `stress` plain | ok | Hold **5,000 streams**: 0 bad, heap +69.4 KB, **RSS +74.2 KB/stream**, probe TTFT p50 +0.41 ms; Overload 7,500 vs 5,000 cap → 2,500 refused, **p50 250 µs** (p99 16.5 ms); Chaos 2 min: **45,981 reqs**, 0 panics |
| `stress` race | ok | Hold 1,500, 0 bad; Overload 800 refused (p50 510 µs); Chaos 5 min: **113,893 reqs, 0 race reports, 0 panics** |
| Statement coverage (PG + Redis) | 87.4% total | `route` 100%, `capacity` 99.1%, `observe` 97.1%, `proxy` 94.5%, `admin` 92.0%, `budget` 86.8% (per package; §1.7 counts across packages with `-coverpkg`), `store` 72.1%, `cmd/gateway` 69.6% |

Experiments (3 repeats, median; overload 2):

| Experiment | Result | vs §1.5 |
|---|---|---|
| `repeatable` a / b | 100% / 100%, TTFT p50 166.60 vs 166.62 ms | within ±5% |
| `flaky` one / two | **80.0% / 100.0%** (16,885/16,885) | same |
| `limit` direct / gateway | 83.1% / 81.1%, **18.7% fewer upstream calls** (14,710 vs 18,089) | same |
| `failover` one / two | **80.1% / 100.0%** (35,975/35,975), 1.101 sends/req | same |
| `overload` cap500 at 200/s | peak open exactly 500, TTFT p99 71.31 ms vs 75.61 ms uncapped (1,030 open) | same |
| `burst` 200 / 500/s | **100% / 100%** (47,779/47,779), overhead mean 0.10–0.11 ms | same |

Microbenchmarks (same VM shape as §1.5, but a faster draw: compare ratios, not absolutes):

| Benchmark | Colab 4 | Note |
|---|---|---|
| `ParseChat8K` vs `StdlibUnmarshal8K` | **29.7 µs, 688 B** vs 203.2 µs, 33.1 KB | **6.8× faster, 48× less memory** |
| `Valid32KB` vs stdlib | **28.9 µs (1.10 GB/s)** vs 95.2 µs | 3.3× |
| `Translate` 2 KB / 31 KB / 800 KB | 0.68 / 0.68 / 0.69 µs, 536 B | O(1) |
| `TakeSettleLimits` / `TakeSettleMoney` | **0.94 µs** / **3.4 µs** (1,547 B, 26 allocs) | laptop 0.37 / 1.19 µs; still ≪ 50 µs target |
| `RedisTake` (local Redis, Lua) | 54 µs | only once per block, never per request |
| `Flush1000` (PG) | 32.2 µs/entry | background |
| `Who` / `Decide10` / `ReserveSuccess` / `Run8K` | 0.36 / 0.22 / 0.21 / 2.8 µs | |
| `Observe` / `CounterInc` | 19.8 / 7.45 ns, 0 allocs | |

### 1.7 Full Linux release run on Tracer (Colab 5 `lgw-rel4`, 2026-11-26, commit `37a9235` + `02a4580` re-check)

Environment: same 8 vCPU Intel Xeon 2.20 GHz, 50 GB RAM, Linux amd64, Go 1.26.11, native PostgreSQL and Redis (`--maxmemory-policy noeviction`), after merging `fix-review4` (`d93ad5d`, BUG-57..64 & BUG-67), renaming the project to Tracer (`883a994`, module `github.com/Vist233/tracer`), and enabling cross-package `-coverpkg` coverage (`37a9235`). Logs: `bin/colab5/` (local, not committed). Colab session `lgw-rel4` stopped after verification.

**46 of 48 steps passed** (`RELEASE-EXIT 1`; Docker steps skipped: no Docker on Colab; `live` not run). Both failures (`stores` and `races-cpu8-3`) were the **same test bug** (`TestMoneySharedByTwoGatewaysWithTheDatabase`: `answered 100, refused 200, other 0, balance 1 (held 1)`, 0 data races, all 3 equations held): `paid()` called `call()`, which closed `resp.Body` immediately after 200 headers; under `-race` load, 1 of 100 streams disconnected after 1 content event and settled from the D-43 low estimate (cost 1 instead of 2). Fixed in `02a4580` (`paid()` uses `callWhole()`, along with BUG-65 and BUG-66) and verified immediately:
- **Linux (`lgw-rel4`, before shutdown)**: `TestMoneySharedByTwoGatewaysWithTheDatabase -race -count=10 -cpu 8` **10/10 PASS**; full `stores` step (`internal/store`, `internal/admin`, `cmd/tracer` with PG + Redis + `TRACER_SLOW=1`) **100% PASS** (`kill -9` lease returned in `1m0s`, `TestBUG63`/`TestBUG67`/`TestTwoBudgetsShareRedis` ok).
- **Local macOS Docker (`02a4580`)**: `TestPostgresStoppedUnderLoadWithTheDatabase` PASS (5,979 ok, 3,348 503, 1,644 503 after stale window, 5,980 charged, exact balance 988,040); `TestRedisStoppedUnderLoadWithTheDatabase` PASS (1,790 ok during outage, 24 fallbacks, 20/20 ok after restart + 1.5 s cooldown with 0 additional fallbacks — BUG-66 verified); `make check` 18/18 ok.

| Check | Result | Key numbers |
|---|---|---|
| `format`, `vet`, `linux`, `static`, `staticcheck`, `govulncheck` | 6/6 ok | 0 staticcheck warnings; **0 vulnerabilities** |
| `unit-race`, `user-races`, `e2e` | 3/3 ok | e2e flaky 240/300, heap +64.6 KB/stream |
| `stores` (PG + Redis) | fail → **ok on `02a4580`** | `paid()` test bug only; re-verified 10/10 (`-race -cpu 8`) + full `stores` on Linux + local Docker outage tests |
| `races-cpu1/4/8` × 5 | 14/15 ok (**0 data races**) | `races-cpu8-3` hit the same `paid()` test bug; 0 race reports across all 15 runs |
| `interleavings` (depth 11) | ok | **10,697,813 histories**, 0 violations |
| `mutations` | ok | **23/23 caught** |
| `users-long`, `large-race`, `corpus` | 3/3 ok | 0 leaks |
| 60 s fuzzing (9 targets) | **9/9 ok** | 0 failures |
| `stress` plain | ok | Hold **5,000 streams**: 0 bad, heap +67.4 KB, **RSS +74.5 KB/stream**, probe TTFT p50 +0.45 ms; Overload 7,500 vs 5,000 cap → 2,500 refused (**p50 320 µs**, p99 14.59 ms); Chaos 2 min: **45,744 reqs**, 0 panics |
| `stress` race | ok | Hold 1,500, 0 bad; Overload 800 refused (p50 640 µs); Chaos 5 min: **114,216 reqs, 0 race reports, 0 panics** |
| Statement coverage (`-coverpkg`, PG + Redis) | **92.9% total** | cross-package total across `./internal/...` and `./cmd/...` |

Experiments (3 repeats, median; overload 2):

| Experiment | Result | Note |
|---|---|---|
| `repeatable` a / b | 100% / 100%, TTFT p50 165.86 vs 168.21 ms (+1.4%) | within ±5% |
| `flaky` one / two | **80.0% / 100.0%** (16,885/16,885) | matches 80% ceiling; 100% with failover |
| `limit` direct / gateway | 83.1% / 80.2%, **19.3% fewer upstream calls** (14,598 vs 18,089) | |
| `failover` one / two | **80.6% / 100.0%** (35,975/35,975), **1.101** sends/req | mark 1.12 |
| `overload` cap500 at 200/s | peak open exactly 500, TTFT p99 71.93 ms vs 76.38 ms uncapped (1,030 open) | |
| `burst` 200 / 500/s | **100% / 100%** (47,779/47,779), overhead mean 0.11–0.12 ms | |

Microbenchmarks (Linux Intel Xeon 2.20 GHz, Go 1.26.11, `bin/colab5/bench/release.txt`):

| Benchmark | Colab 5 (median of 5) | Note |
|---|---|---|
| `ParseChat8K` vs `StdlibUnmarshal8K` | **30.1 µs, 688 B** vs 207.3 µs, 33.1 KB | **6.9× faster, 48× less memory** |
| `Valid32KB` vs stdlib | **29.1 µs (1.09 GB/s)** vs 96.6 µs | 3.3× |
| `Translate` 2 KB / 31 KB / 800 KB | **0.71 / 0.72 / 0.73 µs, 536 B** | O(1) |
| `TakeSettleLimits` / `TakeSettleMoney` | **0.98 µs** / **3.55 µs** (1,547 B, 26 allocs) | ≪ 50 µs target |
| `RedisTake` (local Redis, Lua) | 53.4 µs | once per block |
| `Flush1000` (PG) | 33.1 µs/entry | background |
| `Who` / `Decide10` / `ReserveSuccess` / `Run8K` | 0.36 / 0.23 / 0.22 / 2.93 µs | |
| `Observe` / `CounterInc` | 19.8 / 7.47 ns, 0 allocs | |

## 2. Billing under concurrency (the hot-account problem)

One key, 500 concurrent requests; then 10,000 keys with light load each.

| Strategy | Reservations/s (target) | p99 reservation latency | Billing error |
|---|---|---|---|
| PostgreSQL row lock | thousands | grows with contention | 0 |
| Redis Lua | tens of thousands | flat | 0 (after ledger sync) |
| Local lease | hundreds of thousands | in-memory | bounded overspend window, documented |

Error is checked by the billing accuracy checker: expected cost from the mock's exact token counts
vs ledger total. Phase 4–5.

**Measured (2026-11-26, laptop and `tools/storebench`; the design chose the third row, D-58/D-62):**

| Way | One reservation | Under contention (one account, 64 callers) | Error |
|---|---|---|---|
| PostgreSQL row per request | 0.48 ms | 12.8 ms p50, 87 ms p99, ≈ 3,400/s | 0 |
| Redis Lua per request | 0.18 ms | 1.5 ms p50 | lost on a Redis failover |
| escrow (budget) | **1.19 µs** (`Take`+`Settle`, money) | in memory, one mutex per account; PostgreSQL once per block and once a second | 0 in every test: exactly 100 of 100, every answered request charged once through an outage; overspend bounded by open requests after a crash |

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
