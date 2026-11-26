# Tracer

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
| 7 | [decisions.md](docs/decisions.md) | owner decisions (D-1…D-64), open questions, AI defaults |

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

**Resume here (2026-11-26, late night: Tracer step 4 v2 verified through Colab 4 & Colab 5 + BUG-57..67 closed; D-61..D-64).** Main is `02a4580` (plus doc update). Nothing is pushed.

Built and tested since the last resume point:
- `internal/budget` (D-62, six rules in phases/step-4-accounts.md §14): limits and money admitted in memory (`Take`), settled once (`Settle`), one loop for PostgreSQL; blocks are a quarter of the free money, at least $0.1 (D-64); the output cap reaches the upstream.
- Optional Redis (`store.redis_env`): limits shared by blocks (Lua with Redis `TIME`), concurrency slots scored by the request's deadline; Redis down → per gateway.
- Scale-out: two gateways share money exactly; kill -9 → the other serves at once, the lease returns in ~60 s; stores stopped under load; the same in Docker compose (`make deploy-test`, D-61: no real deployment yet).
- Renamed to Tracer (`883a994`, module `github.com/Vist233/tracer`, `cmd/tracer`, `cmd/tracerctl`, `TRACER_*` env/metrics/containers). No cache salt (D-63). No Co-Authored-By lines (D-61).
- Defects BUG-44..67 fixed (`d93ad5d` merged `fix-review4`; `02a4580` fixed BUG-65, BUG-66, and the `paid()` early-close test bug); 23/23 mutations caught; cross-package coverage **92.9%** (`-coverpkg`).
- Measured: `Take`+`Settle` 0.37 µs (limits) / 1.19 µs (money) on laptop (0.98 / 3.55 µs on Colab Xeon); +3.0–3.5 µs per request end to end (target 50 µs).

Verification of this state (2026-11-26):
- **Colab 4 (`978253c`, pre-rename)**: `RELEASE-EXIT 0`, **48/48 steps passed** (5,000 streams at +74.2 KB RSS/stream, 113,893 race chaos reqs / 0 races, 23/23 mutations, 9/9 60 s fuzz, 6/6 experiments, 0 vulnerabilities). Results in `docs/scorecard.md` §1.6; logs in `bin/colab4/`.
- **Colab 5 (`37a9235`, Tracer + `fix-review4` + `-coverpkg`)**: **46/48 steps passed** (92.9% cross-package coverage, 5,000 streams at +74.5 KB RSS/stream, 114,216 race chaos reqs / 0 races, 23/23 mutations, 9/9 60 s fuzz, 6/6 experiments, 0 vulnerabilities). The 2 failures (`stores`, `races-cpu8-3`) shared one test bug (`paid()` closed `resp.Body` early via `call()`). Fixed in `02a4580` and re-verified on the same Linux VM (**10/10** `TestMoneySharedByTwoGatewaysWithTheDatabase -race -cpu 8` + full `stores` step 100% pass). Results in `docs/scorecard.md` §1.7; logs in `bin/colab5/`. Colab session `lgw-rel4` stopped and check job deleted.
- **Local Docker (`02a4580`)**: `TestPostgresStoppedUnderLoadWithTheDatabase` (5,980 charged, exact balance) and `TestRedisStoppedUnderLoadWithTheDatabase` (BUG-66 fallback counter flat after restart) both passed; `make check` 18/18 ok; `make deploy-test` passed on `978253c`. (Earlier local `make release` on `978253c` had 4 client-side status-0 failures from socket exhaustion under concurrent tests; all 4 passed on Colab 4 & 5, and `docker-stress` passed locally.)

**Next session (owner, 2026-11-26 night):** run the full release on Colab (not locally: the laptop runs out of ports): `make release` with both stores, which now includes the money interleavings to depth 8, budget and store in the 15 race rounds, and `stress-money` (plain and race). Record it in scorecard §1.8. Then build v3 (docs/phases/v3-journal-queue.md), add its tests, and fix what the runs find. The lost-flush understatement (bugs.md, safe side, at most about a second) is accepted.

Merged from `gaps-admin`: the admin API's missing pieces from the plan and D-59: price list, debit (at most the free money, audited), one account's ledger, usage per model, the running channels (read), the `tracer_places_resting` gauge, and `tracerctl` commands for them (migration 5 adds the `debit` entry kind and an index); phases/step-4-accounts.md §12.

Next, in this order:
1. Open-loop E1 with keys needs loadgen to send real keys (follow-up); today's number: +3.0–3.5 µs per request (in-process comparison).
2. Clean up temporary scratchpad worktrees/branches (`fix-open-errors`, `fix-review4`, `rename-tracer`) and decide whether to commit or restore the local `bench/release.txt` laptop baseline.
3. Owner's go-ahead for a real deployment, and v3 (D-60): the request journal (not built; see below) and a simple fair queue.

Not built yet: **the request journal** (D-60, v3: full request record, local append-only, retention). What exists is the operational request log (`internal/telemetry/requestlog.go`: one JSON line per request without prompt text, daily files, gzip after two days, deleted after `keep_days`).

Key owner decisions: D-1..D-64 in `docs/decisions.md`. Read first: `docs/phases/step-4-accounts.md` §14, `docs/walkthroughs/step-4.md`, `docs/bugs.md`, the architecture page `docs/architecture-v2.html`.

Test process: `make quick` (commit hook), `make check` (push hook), `make release`. Work proceeds step by step: discuss → build → test → commit. Reply in Chinese, project files in English. Commits carry no `Co-Authored-By` line (D-61).
