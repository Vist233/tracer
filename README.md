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

**Resume here (2026-11-26, late night: step 4 v2 built: budget, optional Redis, scale-out; D-61..D-64).** Main is the only branch. Nothing is pushed.

Built and tested since the last resume point:
- `internal/budget` (D-62, six rules in phases/step-4-accounts.md §14): limits and money admitted in memory (`Take`), settled once (`Settle`), one loop for PostgreSQL; blocks are a quarter of the free money, at least $0.1 (D-64); the output cap reaches the upstream.
- Optional Redis (`store.redis_env`): limits shared by blocks (Lua with Redis `TIME`), concurrency slots scored by the request's deadline; Redis down → per gateway.
- Scale-out: two gateways share money exactly; kill -9 → the other serves at once, the lease returns in ~60 s; stores stopped under load; the same in Docker compose (`make deploy-test`, D-61: no real deployment yet).
- No cache salt (D-63). No Co-Authored-By lines (D-61).
- Defects BUG-44..54 fixed, each with a test that failed first; 23/23 mutations caught; budget coverage 95.7%.
- Measured: `Take`+`Settle` 0.37 µs (limits) / 1.19 µs (money); +3.0–3.5 µs per request end to end (target 50 µs).

Verification of this state (written before a context compaction, 2026-11-26 night):
- `make check` all ok on 978253c. `make deploy-test` passed (Docker compose: two gateway containers, money for exactly 100, kill -9, stores under load).
- Local `make release` (started with `LLMGW_DOCKER=1`, log in the session scratchpad) is still running. Everything ok so far except `stress`: every failed request was status 0 (client side, out of local sockets) while other tests ran on the same machine at the same time; the gateway had no error, nothing leaked; `TestStressAHold` (5,000 streams) passed. **Rerun `scripts/stress.sh plain` alone after the release ends.**
- Colab 4 (`colab` session `lgw-rel4`, 8 vCPU, 50 GB, native PostgreSQL and Redis, Go 1.26.11, main at 978253c) is still running: ok so far (races, depth-11 interleavings, mutations, stores, large-race). Read its summary with `colab exec -s lgw-rel4 -f <scratchpad>/c4/peek.py`; when done, download `/content/release-logs.tgz`, write the results to docs/scorecard.md (a §1.6 like §1.5) and **stop the session** (`colab stop -s lgw-rel4`).
- A session-only 12-minute check job was created; it dies with the session.

**Unmerged fixes:** branch `fix-review4` (worktree in the session scratchpad, commit bacaa4b): BUG-57..64 and BUG-67 from the second review agent, each with a test that failed first (BUG-63 not reproduced, hardened). Merge it into main **after the local release ends** (fast-forward), then run `make check`.

Next, in this order:
1. Wait for both releases; merge `fix-review4`; rerun stress alone; fix any real failure (D-56).
2. BUG-65 and BUG-66 (need `scripts/test.sh`, not to be edited while a release runs): set `LLMGW_DOCKER=1` in the release `stores` step, print "redis skipped" when no Redis; in the Redis outage test check that the fallback counter stops rising after the restart.
3. Coverage total with `-coverpkg=./internal/...,./cmd/...` in the release `coverage` step (store's admin functions are tested from `admin`).
4. Scorecard §1.6 from both runs; stop Colab; delete the check job.
5. Open-loop E1 with keys needs loadgen to send real keys (follow-up); today's number: +3.0–3.5 µs per request (in-process comparison).
6. Then the owner's go-ahead for a real deployment, and v3 (D-60): the request journal (not built; see below) and a simple fair queue.

Not built yet: **the request journal** (D-60, v3: full request record, local append-only, retention). What exists is the operational request log (`internal/telemetry/requestlog.go`: one JSON line per request without prompt text, daily files, gzip after two days, deleted after `keep_days`).

Key owner decisions: D-1..D-64 in `docs/decisions.md`. Read first: `docs/phases/step-4-accounts.md` §14, `docs/walkthroughs/step-4.md`, `docs/bugs.md`, the architecture page `docs/architecture-v2.html`.

Test process: `make quick` (commit hook), `make check` (push hook), `make release`. Work proceeds step by step: discuss → build → test → commit. Reply in Chinese, project files in English. Commits carry no `Co-Authored-By` line (D-61).
