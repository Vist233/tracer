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

**Resume here (2026-11-26, night; written before a context compaction).** Main is the only branch that matters (`fix-open-errors` is merged; delete it when convenient). Nothing is running; both Colab sessions are stopped. Nothing is pushed.

Built and tested: phase 1, step 2, step 3.1, step 4 v1 (keys before the body, admin API, `gatewayctl`) and the store side of v2a (leases, ledger, heartbeat, wanted money), BUG-1..41 (`docs/bugs.md`). Explained for the owner in `docs/walkthroughs/step-4.md`; measured per step in `docs/phases/step-4-accounts.md` §12; plan in §13. Results of 2026-11-26 in scorecard §1.4 (Colab 2: 43/44, the 44th was the `failover` pass mark, fixed). Go is 1.26.11 in every module (govulncheck: no vulnerabilities; 1.26.4 had 18 on our code paths). staticcheck and govulncheck in `bin/tools` (`make tools`): staticcheck clean in `check`, govulncheck in `release`. Decisions D-56..D-60.

Read first: `docs/walkthroughs/step-4.md`, then `docs/bugs.md` (end: **open review findings R1–R13**), then `docs/phases/step-4-accounts.md` §13.

**Next, in this order (owner, 2026-11-26):**
1. **Fix R1–R13** (bugs.md, end), each with a test that fails first (D-56); R1, R2, R5 first (money and rests). Do not over-design (the owner's rule).
2. **Finish the free test gaps** started on 2026-11-26: done: database cut in the middle of each money statement (`store/outage_test.go`), staticcheck, govulncheck. Still to do: (a) stress with keys and the database (`scripts/stress.sh` with a store: keys in PostgreSQL, the client sends `Authorization`, reloads during the run); (b) interleavings with "broken answer" and "timeout" moves (`capacity_test.go` `TestEveryInterleaving`); (c) mutations for `provider`, `dispatch`, `auth`, `store` (extend `scripts/mutate.sh`, overlay per package).
3. **Live test of BUG-31** (thinking off by default) against Command Code: `LIVE=1 make live`, about 25 paid calls; **needs the owner's yes** (not given yet).
4. Docker image is now `golang:1.26.11-bookworm` (`scripts/docker.sh`): pulling it is a download (Docker tests are skipped until then); the Colab script still downloads Go 1.26.4 (`scripts/colab_run.py`, `c2_run.py` in the scratchpad): change to 1.26.11 before the next cloud run.
5. Then the plan (§13): A3 launch gate with keys on → E1 deploy for the owner (needs the owner's go-ahead) → B1–B6 `budget` (five files: bucket, wallet, budget, stage, sync; written against R1 and R8) → C1 optional Redis (`store.redis_env` names an environment variable; two files) → D1 scale-out with the budget → F1 cache salt → v3 (D-60: full journal and a simple fair queue).

Online: for the owner after A3 + deploy; for invited people after `budget` + cache salt; for strangers after v3.

Test process: `make quick` (commit hook), `make check` (push hook), `make release`. Work proceeds step by step: discuss → build → test → commit. Reply in Chinese, project files in English.
