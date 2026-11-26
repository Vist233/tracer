# Optimization backlog

Measured opportunities that are **not applied yet**. Rule (master-plan, D-37): every optimization is
the owner's decision, made with numbers before and after; nothing here changes the code until the
owner says so. Each entry says where it was found, what it costs today, what the change would be,
and how to prove it. Baselines live in `bench/` (`make bench NAME=...`).

| # | Where | Found | Cost today | Candidate change | Proof needed | Status |
|---|---|---|---|---|---|---|
| OPT-1 | `protocol.ClassifyChunk` (runs once per stream event) | step 1.3 benchmark, bench/step-1.3.txt | 288 ns and **5 small heap allocations per event** (the per-object callbacks capture the scanner and escape to the heap); a 2,000-token answer makes about 10,000 allocations | replace the callback walkers with plain loops over the scanner, scanner kept on the stack | `BenchmarkClassifyChunk` allocs → 0, ns/op not worse; in the E2 load test (many long streams) GC CPU share and p99 inter-token gap before/after | waiting: decide after E2 shows whether GC matters at our stream counts |
| OPT-2 | memory per open stream (proxy relay buffer) | step 1.6 `make e2e` | 63 KB heap per stream; the pooled relay buffer is 32 KB of it while a typical event is 200 bytes | start the SSE buffer at 8 KB (it already grows to 1 MB when an event needs it) | heap per stream at 500 and at 10,000 streams before/after; SSE benchmark ns/event not worse | waiting: E2 (phase 2) decides |
| OPT-3 | `observe.Done` (once per request) | concurrency review, 2026-11-24 | `CounterVec.With` joins label values into a key: one small allocation per request (not per event) | keep the `*Counter` handles for the fixed label sets (status class × error code) in an array | allocs per request in a pipeline benchmark; E1 throughput | waiting: E1 |
| OPT-4 | `dispatch.Run` (once per request) | step 3.1f benchmark | 0.9 µs, 21 allocations, 1.6 KB per request; half of it the editor and rows | fixed arrays for rows and edits | `BenchmarkRun8K` allocations, E1 | waiting |
| OPT-5 | time to first content at low rates | E1 on Colab | +0.4 to +0.7 ms p50 against 0.15 ms of own time: the rest is the extra network hop and thread wake-ups (assumed; the rerun repeats the shape with own time 0.12–0.18 ms) | first measure where it goes (trace, perf); then decide | E1 stage by stage | waiting: rerun numbers |
| OPT-7 | `budget.Take` + `Settle` (once per request) | step 4 v2a benchmark (2026-11-26) | 0.37 µs and 7 allocations with limits; 1.19 µs and 26 allocations with money (flush included); end to end +3.0–3.5 µs at the median against a budget of 50 µs | limiter names are built per request (`"k"+id+"/rpm/"+limit`): keep them on the principal at snapshot load; the charge's detail is `json.Marshal` of a map: a fixed struct or appended bytes | none needed now: 7% of the budget; worth it only if E1 on Colab shows the budget near the target |
| OPT-6 | rest after overload with one channel | experiment `failover` | after a provider heals, the only channel may rest up to 36 s more | a probe earlier (5 s, doubling to 30 s) when no other place is feasible | experiment `failover`: last refused second after healing; upstream requests during the outage | waiting |

### OPT-1 in detail (owner's note, 2026-11-24)

Streams carry several kinds of chunk: content deltas, reasoning deltas, tool calls, usage, and the
finish signal. The gateway must tell which kind each chunk is, to count, forward or (later) convert
protocols. Today one classification takes 0.291 µs, so one core could classify about 3.44 million
chunks per second; it still makes 5 heap allocations per chunk. Because this runs on every chunk of
every stream (the hot path), reaching zero allocations is worth studying.

Complexity estimate: small to medium. The allocations come from the closures passed to the
`members` helper (they capture the scanner and the result and escape to the heap). Rewriting
`readUsage`, `readChoices` and `readError` as explicit loops over `Key()` removes them without
changing behaviour; the existing table tests and the structural-decoy tests guard the change.
Decision deferred by the owner: revisit after step 1.6, or after E2 if it is not trivial.
