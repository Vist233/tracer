# Roadmap

Each phase starts with a brief and the owner's decisions, and ends with code, tests and a number
(modules.md §1). The AI writes all code (D-37). A mock upstream lets every phase up to 10 run without
GPUs. Experiments E1–E12: first-principles.md §5. Milestones A–D: master-plan.md §5 (B and C overlap in time: C closes at phase 7, B at phase 8).

| Phase | Build | Owner understands / decides | Done when | Exp. | Milestone |
|---|---|---|---|---|---|
| 0 | Mock upstream: OpenAI-compatible SSE; backend model calibrated on the A100 data (prefill ∝ input tokens, decode slows with batch, KV limit, queueing); the same model later drives the simulator | how an LLM server spends time; predicts the latency curve before running | the mock reproduces the measured curves within a stated error | — | A |
| 1 | Pass-through proxy: three listeners, streaming, flush, cancellation, timeouts, size caps, error contract, per-stage timers, basic metrics — **built 2026-11-24** | streaming and cancellation; decides error codes, headers, timeouts, latency budget | 2,000 streams, no goroutine leak, disconnect cancels upstream 100% — **met** (step-1.6-proxy.md §11) | E1, E2 (first look) | A |
| 2 | Load generator (open loop, trace replay, length distributions, many keys and IPs); experiment runner (variants, same trace and seed); trace format | honest measurement; decides the standard workloads | repeatable report; two runs agree within stated spread | E1 | A |
| 3 | Channels and router: capability registry, parameter / model mapping, key pools, health; one placement table with a policy seam (allocation.md), admission; discrete-event simulator | scheduling with stale data; picks default policies from data | four-policy chart (sim + mock) | E3, E5, E6 | A |
| 3b | Cache belief per session and place (D-36, allocation.md §4) | locality vs balance | hit rate up, TTFT p99 not worse | E4 | C |
| 4 | Keys, accounts, prices, ledger in PostgreSQL; limits in Redis (one Lua call); billing v1 (row lock); `/v1/models` | transactions, idempotency, limit algorithms; decides schema, key format, limit defaults (controls.md §10) | hot key with 500 concurrent requests billed exactly | E7 (v1), E8 | A |
| — | **Deploy basics**: own server, Cloudflare origin, systemd, backups; own agents start using it | — | daily use by the owner's agents | — | **A done** |
| 5 | Billing v2 (Redis Lua) and v3 (local lease); accuracy checker | consistency trade-offs; picks the production strategy | table: reservations/s, p99, error | E7 | B |
| 6 | Admin REST API (also the agent interface, D-33), CLI, audit log, self-service `/me`, rollups, reconciliation | API design, auth separation | every admin operation scriptable | — | B |
| 7 | Guard: IP within key, fair queuing, priority classes, abuse scoring (observe first) | fairness and abuse detection; sets actions | noisy neighbour test passes; abusive clients caught | E9 | **C done** |
| 8 | Journal (no loss, no blocking); breakers, retry budget, graceful shutdown, kill switches; chaos tests | durability and failure behaviour; decides store-down policies | kill -9 loses nothing; failures stay confined | E10, E11 | **B done** |
| 9 | Profiling and tuning (perf-log, owner approves each change) | finding and proving optimizations | before/after numbers per change | E1, E2 | D |
| 10 | Head-to-head with new-api on the same mock and workloads | fair benchmarking | published comparison with configs | E12 | D |
| 11 | Real backends: 3 × 4090 vLLM and third-party channels; vision input, Responses API; zero-downtime restart | real-world gaps vs mock and simulator | E3–E6 repeated on real GPUs | E3–E6 | D |
| 12 | Open run (8 hours), report; then two instances sharing PostgreSQL and Redis | real traffic, shared state | report written | all | **D done** |
| 13 | Content classifier, priority admission refinements | — | measured gain | — | later |

Product surfaces and billing: [product.md](product.md). Feature checklist: [features.md](features.md).
Every limit and timer: [controls.md](controls.md).
