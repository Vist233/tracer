# llm-gateway (working name)

A private, high-performance gateway in Go for OpenAI-compatible chat traffic. Self-hosted inference
(three RTX 4090s running vLLM, sibling repository `inference-serving`) carries the main load;
third-party APIs fill in under a budget. Deployed at `llm.<domain>` and used daily by the owner's agents.

At its core the gateway is a **resource allocator**: it shares GPU time and third-party money among
many clients so that every stream keeps ≥ 30 tok/s and TTFT p99 < 2 s, and it proves what happened.

## Goal and roles

- **Goal (D-17)**: a signature portfolio project: real, hard for recognised reasons, every claim
  measured against a fair baseline, every decision explainable by the owner.
- **Roles (D-37)**: the AI writes all code, tests and tools; the owner makes the core decisions and
  approves each module only after it can explain it.

## Reading order

| # | Document | What it answers |
|---|---|---|
| 0 | [highlights.md](docs/highlights.md) | interview notes: each key or elegant part from first principles, updated every step |
| 1 | [first-principles.md](docs/first-principles.md) | what the owner wants, what the system is, why it is hard, experiments E1–E12 |
| 2 | [controls.md](docs/controls.md) | every limit, quota, billing rule, cache, timer and metric; order of checks |
| 3 | [design.md](docs/design.md) | design principles, what each module hides, knobs and baselines for ablation |
| 4 | [module-design.md](docs/module-design.md) | every module: responsibility, what it hides, interface, inside, concurrency, knobs, failure, tests |
| 4a | [code-map.md](docs/code-map.md) | every planned code file: its module and what it encapsulates |
| 4b | [modules.md](docs/modules.md) | module list, status and the approval process |
| 4c | [blueprint.md](docs/blueprint.md) | every capability; per module: abstraction, isolated tests, performance; bottleneck method; backups, retention, logs |
| 5 | [master-plan.md](docs/master-plan.md) | practices, testing, invariants, failure policies, budgets, milestones A–D |
| 5b | [execution-plan.md](docs/execution-plan.md) | every step from now to the end: decisions, files, tests, numbers, exit criteria, decision calendar |
| 6 | [roadmap.md](docs/roadmap.md) | phases 0–13 with decisions, experiments and milestones |
| 7 | [decisions.md](docs/decisions.md) | owner decisions (D-1…D-54), open questions, AI defaults |

Reference:
[allocation.md](docs/allocation.md) (the core algorithm), [research-allocation.md](docs/research-allocation.md) (papers, simulation, measurements behind it),
[architecture.md](docs/architecture.md) (layers, request lifecycle, scheduling, abuse detection, journal),
[product.md](docs/product.md) (surfaces, domain model, billing, deployment),
[features.md](docs/features.md) (feature catalog with priorities),
[scorecard.md](docs/scorecard.md) (target numbers),
[survey.md](docs/survey.md) (how existing products work and where they break),
[learning.md](docs/learning.md) (what the owner learns per phase),
[phases/](docs/phases/) (phase briefs: phase-0.md done, phase-1.md, step-1.6-proxy.md, step-3.1-channels.md),
[tools/mockllm](tools/mockllm/README.md) (mock upstream, calibration),
[walkthroughs/](docs/walkthroughs/) (plain-language explanation of every phase-1 module, in reading order),
[bugs.md](docs/bugs.md) (every defect and race found, cause, fix, guarding test),
[deploy-linux.md](docs/deploy-linux.md) (Linux settings to check before load tests and deployment),
[wire-contract.md](docs/wire-contract.md) (every header in and out),
[optimizations.md](docs/optimizations.md) (measured optimizations waiting for the owner),
`bench/` (saved benchmark baselines per step).

Checks: `make test` (every change, fast: `-short`), `make full` (end of a module and before a
release: tests, Linux build and vet, `make race` on 1/4/8 CPUs, all fuzz targets, the ShareGPT corpus
from `../datasets`, `make e2e` with the real binaries, saved benchmarks).

## Status (2026-11-25)

Design complete and documented; phase 0 done (mock upstream); phase 1 built (2026-11-24): a working gateway (server, jsonscan, protocol, parse, proxy, telemetry, observe, cmd/gateway), `make e2e` against the mock binary. Serving model
confirmed (Qwen3.6-35B-A3B, D-31); the GPU server is not ready, so development runs against the mock.

Decided 2026-11-23: standard library + `pgx` + `go-redis` (D-32); agents use the REST admin API
(D-33); metrics in memory + Prometheus, journal, PostgreSQL rollups (D-34); no status page yet (D-35);
routing (D-36, refined by D-51): one placement table, the core of the project (highlights.md §3); AI writes
all code, owner decides (D-37); mock is a standalone tool (D-38); phase 1 contracts: error format,
timeouts, limits, request ids, forced usage, connection pool (D-39); backups local first, request log
14 days (D-40); hop 1 caps, derived body limit, time-ordered ids, HTTP/1.1 (D-41); one-pass scanner, splice rewrite, estimate ÷ 3.8, worst-case output reservation with a cap, structural SSE classification, P1-5 (D-42); proxy: header whitelist, one cancellation tree, TTFT at first content, usage estimate in the client's favour, metrics without per-key labels, full client IP in the log (D-43); keep-alive after 30 s for non-stream and (in review) stream waits, derived response limit, non-stream logprobs refused (D-44).

Open, with the step that needs each (execution-plan.md §5): step 3.1 brief §7 (default order, keys),
O-3 (step 3.1, from the step-2 capacity results), O-21 (step 4.2), O-7 (step 8), O-4 (step 7), O-5 (step 12), O-6 (any time).

**Resume here (2026-11-26).** Built: phase 1, step 2, step 3.1, BUG-1..33 (bugs.md). GPUs deferred (D-53); scope a small new-api (D-55, execution-plan §8). Branch `fix-open-errors` holds BUG-28..33 (each test failed on the old code first, D-56), the P4-10 proposal and these docs; **not merged into main yet**.
Read in this order: `docs/walkthroughs/step-2-and-3.1.md`, `docs/walkthroughs/concurrency.md` §1, `docs/walkthroughs/testing.md` (gates, the seven steps of a fix), `docs/phases/step-4-accounts.md` §10 (P4-10: limits and money by escrow, chosen from measured numbers), `docs/execution-plan.md` §8.

Running when this was written (check first): local `make release` on 2505b56 (before the fixes, a comparison); Colab `lgw` (E1, E2, capacity, fault experiments, 2505b56) and Colab `lgw2` (the whole release on Linux, bdbea2c), both download their results into `bin/` and must then be stopped; `tools/storebench` against `llmgw-postgres` and `llmgw-redis` after the local experiments (result `bin/storebench-1.md`).

Next, in this order:
1. Record the three runs (scorecard §1.3 for the experiments; bugs.md if anything failed); stop both Colab sessions; merge `fix-open-errors` into main after the Linux release is green.
2. Put the storebench numbers into P4-10 (they replace the two assumed round trips); the owner decides P4-10.
3. Owner reads the walk-through and approves step 2 and 3.1 (modules.md).
4. Build v1 (keys in PostgreSQL, key check before the body, REST admin API and gatewayctl, deploy) → v2 (escrow limits and money, two ledgers, E7, E8, E1 with them on) → v3 → v4.

Open, small: two suspected defects (bugs.md, end); free test additions (testing.md §4); `staticcheck` and `govulncheck` wait for a download yes; a real "limit reached" answer from Command Code; OpenCode needs a subscription.
Test process: `make quick` (commit hook), `make check` (push hook), `make release`. Work proceeds step by step: discuss → build → test → commit. Reply in Chinese, project files in English.
