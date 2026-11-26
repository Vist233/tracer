# Modules and approval

The gateway is split into modules with one responsibility each. **No module is coded before the
owner approves it.** Approval means the owner can explain, without notes, what the module does,
why it is designed that way, which alternatives were rejected, and how it is measured.
Full design of every module: [module-design.md](module-design.md). Survey behind the choices: [survey.md](survey.md). Architecture: [architecture.md](architecture.md).

## 1. Approval process (per module)

1. **Brief** (AI, one page): problem, the two or three ideas it needs, options found in existing
   products (survey.md), recommendation, interface, failure modes, how it is tested and measured.
2. **Walk-through** (owner asks, AI answers) until the owner can explain it back.
3. **Owner decides**: approve, change, or reject. Recorded as a `D-` entry in decisions.md.
4. **Build**: the AI writes the code (D-37), following design.md (knobs with baselines, pure policies,
   ports at the edges); the owner reviews the result against the brief.
5. **Verify**: tests, `-race`, and the module's numbers in scorecard.md; the measured value replaces
   the estimate.

## 2. The three levels of "scheduling"

The phrase covers three different jobs; only two are ours.

| Level | Who does it | Example |
|---|---|---|
| Inside one GPU | vLLM (continuous batching, chunked prefill, KV-cache paging) | which tokens run in the next step |
| Across our GPUs | **gateway: router + admission** | which of the three 4090s gets the request, or whether it waits |
| Across providers | **gateway: spill-over** | self-hosted vs a paid cloud API, under a budget |

The gateway steers the GPUs from outside: it reads their metrics, counts in-flight prefill tokens,
and admits only as much work as keeps every stream above the 30 tok/s floor (D-29). Tuning inside the
GPU belongs to `inference-serving/docs/tuning-plan.md`.

## 3. Modules

Order follows the request path. "Writes" = who writes the code (D-37: the AI writes all code). Knobs per module: design.md §4. "Phase" = roadmap.md.

| # | Module (package) | One responsibility | Writes | Phase | Approval |
|---|---|---|---|---|---|
| M0 | `engine` + `mockllm` (tool) | behave like a vLLM server under load: prefill cost ∝ input tokens, decode slows with batch size, queueing | AI | 0 | done 2026-11-23 (`tools/mockllm`, D-38) |
| M1 | `server` | listeners (public, admin, ops), timeouts, size limits, Cloudflare trust, graceful shutdown, open-request and body-memory caps (D-41) | AI | 1 | **approved by the owner 2026-11-24** after the walk-through (walkthroughs/server.md) |
| M2 | `protocol` + `jsonscan` | one-pass validating scan of the request (fields and positions), byte-splice rewrite, SSE reader, structural event classification, error format (D-42) | AI | 1 | **approved by the owner 2026-11-24** after the walk-through (walkthroughs/protocol.md) |
| M3 | `proxy` (+ `parse` stage, `cmd/gateway`) | stream relay, flush, one cancellation tree, usage interception and estimate, non-stream keep-alive (D-43, D-44); retry before first byte in phase 3 | AI | 1 | **approved by the owner 2026-11-24** after the walk-through (walkthroughs/proxy.md, foundation.md) |
| M4 | `loadgen` (tool) | open-loop load with real length distributions, many keys and IPs, abusive profiles | AI | 2 | built 2026-11-25 (`tools/loadgen`), walk-through pending |
| M5 | `provider`, `capacity`, `route`, `dispatch` | profiles and error meaning; leases and rests; the policy seam; the stage that joins them (D-52) | AI | 3.1 | built 2026-11-25, walk-through pending |
| M6 | `control` | background loops: scrape vLLM `/metrics`, health checks, config reload; publish snapshots | AI | 3 | pending |
| M7 | `router` | **the core**: one placement table, two predicted numbers per place, criteria in order, policy seam and decision record, admission queue (D-36, D-51, allocation.md) | AI | 3 | pending |
| M8 | `auth` | key lookup by hash, account, key settings; in-memory snapshot | AI | 4 | built 2026-11-26 (v1, `walkthroughs/step-4.md`), owner approval pending |
| M9–M10 | `budget` (merged limiter + billing, D-58) | RPM / TPM / concurrency + balance by escrow blocks; reserve worst, settle actual, flush batched | AI | 4 | built 2026-11-26 (D-62, `step-4-accounts.md` §14, `walkthroughs/step-4.md` §5.4), owner approval pending |
| M11 | `store` | PostgreSQL schema, migrations, keys, prices, audit, leases, ledger, heartbeat; optional Redis source | AI | 4 | built 2026-11-26: PostgreSQL (v1, v2a) and the optional Redis source (`redis.go`, `lua/`), owner approval pending |
| M12 | `admin` + `gatewayctl` | admin REST API (also the agent interface, D-33), CLI, audit log | AI | 4 | built 2026-11-26 (v1, `walkthroughs/step-4.md`), owner approval pending |
| M13 | `guard` | identity (key + IP), abuse signals and scores, banned words, content sampling, actions with reason codes (fair queuing lives in the router) | AI | 7 | pending |
| M14 | `journal` | full record per request, async append-only segments, never lost, encrypted | AI | 8 | pending |
| M15 | `telemetry` + `observe` | live metrics in memory, exposition, request log (basic, built 2026-11-24); hourly rollups (D-34) later | AI | 1 (basic), 9 | basic form **approved by the owner 2026-11-24** (walkthroughs/telemetry.md); rollups later |
| M16 | `compare` (tool) | new-api head-to-head harness on the same mock and load | AI | 10 | pending |

## 4. Rules every module follows

- **The hot path does no disk or database I/O** (exception: the row-lock billing baseline, module-design.md M10). Allowed per request: memory, one pipelined Redis
  round trip (limits / reservation), the upstream call. Everything else is asynchronous
  (survey §2.2: LiteLLM's synchronous spend logs are its known bottleneck).
- **Each module owns its state**; others read snapshots (`atomic.Pointer`) or call its interface.
- **Every decision a module makes is a metric and a journal field** (route chosen and why, limit hit,
  guard action), so the project's numbers come from the system itself, live.
- **Dependencies**: standard library + `pgx` + `go-redis` only (D-32).
