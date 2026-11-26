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

## Status (2026-11-26)

**Resume here (2026-11-26, after v1 complete + R1–R13 + live + Colab 3 release + BUG-44..46 from the review of that work).** Main is the only branch that matters (`fix-open-errors` is merged; delete it when convenient). Nothing is running; all Colab sessions are stopped. Nothing is pushed.

Built and tested: phase 0 (mock upstream), phase 1 (working gateway), step 2 (loadgen & experiments), step 3.1 (provider/capacity/route/dispatch), step 4 v1 complete (A3 done: keys before the body, admin API, `gatewayctl`, public listener allowed with store) and the store side of v2a (leases, ledger, heartbeat, wanted money). All defects BUG-1..46 and second-review R1–R13 are fixed (`docs/bugs.md`). Go is 1.26.11 in every module (`govulncheck`: 0 vulnerabilities); `staticcheck` and `govulncheck` in `bin/tools` (`make tools`). Serving model confirmed (Qwen3.6-35B-A3B, D-31); GPUs deferred (D-53) until hardware is ready.

- **Local verification**: `make check` 18/18 ok (with PostgreSQL `stores`); `scripts/mutate.sh` 15/15 caught (one for `dispatch` since BUG-46); `LIVE=1 make live` passed 100% on Command Code (BUG-31 verified: 0 reasoning tokens by default; BUG-42 fixed nested JSON error unwrapping).
- **Cloud verification (Colab 3 `lgw-rel` on `edfd00f`, Go 1.26.11 + native PostgreSQL 16)**: 46/48 passed (all 15 races, depth-11 interleavings 10.7M histories, 14/14 mutations, `stores`, `stress` plain+race 5,000 open streams / 113,516 race-chaos reqs / 0 races, all 5 fault experiments including `failover`, `bench`, `govulncheck` clean, 88.2% coverage); the 2 failures (`fuzz-FuzzParseChat` + `coverage` re-running its corpus file) were one test bug (BUG-43: `"streAm":true` vs case-insensitive struct unmarshal), fixed in `fead6be` (3.82M fuzz execs, 0 failures). Full tables in `docs/scorecard.md` §1.5 and `docs/highlights.md` §3.9.

Key owner decisions: D-1..D-61 in `docs/decisions.md` (stdlib + `pgx` + `go-redis` D-32; REST admin API for agents D-33; AI writes code, owner decides D-37; small new-api scope D-55; 7-step bug process D-56; escrow design + optional Redis D-58; v3 journal + simple fair queue D-60; no Co-Authored-By, no deployment for now, local Docker as the deployment test D-61). Open questions (when needed: `docs/execution-plan.md` §5): O-2..O-7, O-21.

Read first: `docs/highlights.md`, `docs/scorecard.md` §1.5, `docs/walkthroughs/step-4.md`, `docs/bugs.md`, and `docs/phases/step-4-accounts.md` §13.

**Next, when resuming (owner paused here on 2026-11-26):**
1. **Plan (§13, order per D-61):** the plan for B–F is shown to the owner first and written only after the owner agrees → B1–B6 `budget` (five files: bucket, wallet, budget, stage, sync; written against R1 and R8) → C1 optional Redis (`store.redis_env` names an environment variable; two files) → D1 scale-out with the budget (F1 cache salt dropped, D-63) → deployment test in local Docker (E1 on a real host is **not** done now) → v3 (D-60: full journal and a simple fair queue). Measure every step locally first (D-61).
2. Optional lower-priority test additions (deferred unless wanted): stress with keys and database, interleavings with "broken answer"/"timeout", mutations for `provider`/`dispatch`/`auth`/`store`; Docker image pull (`golang:1.26.11-bookworm`).

Online: for the owner after A3 (done) + deploy (E1, deferred by D-61); for invited people after `budget` (no cache salt, D-63); for strangers after v3.

Test process: `make quick` (commit hook), `make check` (push hook), `make release`. Work proceeds step by step: discuss → build → test → commit. Reply in Chinese, project files in English. Commits carry no `Co-Authored-By` line (D-61).
