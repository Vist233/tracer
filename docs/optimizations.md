# Optimization backlog

Measured opportunities that are **not applied yet**. Rule (master-plan, D-37): every optimization is
the owner's decision, made with numbers before and after; nothing here changes the code until the
owner says so. Each entry says where it was found, what it costs today, what the change would be,
and how to prove it. Baselines live in `bench/` (`make bench NAME=...`).

| # | Where | Found | Cost today | Candidate change | Proof needed | Status |
|---|---|---|---|---|---|---|
| OPT-1 | `protocol.ClassifyChunk` (runs once per stream event) | step 1.3 benchmark, bench/step-1.3.txt | 288 ns and **5 small heap allocations per event** (the per-object callbacks capture the scanner and escape to the heap); a 2,000-token answer makes about 10,000 allocations | replace the callback walkers with plain loops over the scanner, scanner kept on the stack | `BenchmarkClassifyChunk` allocs → 0, ns/op not worse; in the E2 load test (many long streams) GC CPU share and p99 inter-token gap before/after | waiting: decide after E2 shows whether GC matters at our stream counts |
