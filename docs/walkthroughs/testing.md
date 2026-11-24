# Walk-through: how correctness and speed are proven

## Two commands

- `make test`: every change. Formatting, vet, every unit/component test with the race detector, fast
  (`-short`).
- `make full`: end of a module and before a release, all modules together: tests, Linux build and
  vet, `make race` (the concurrency-heavy packages 5 times each on 1, 4 and 8 CPUs), every fuzz target,
  the ShareGPT corpus (93,595 real requests), `make e2e` (the real gateway and mock binaries over TCP),
  and saved benchmarks in `bench/`.

## Kinds of tests and what each catches

| Kind | Example | Catches |
|---|---|---|
| table tests | 25 ways a request body can be invalid | each rule has a counter-example |
| real-network tests | half-sent headers, slow bodies, a client that stops reading | behaviour only real sockets show |
| fake clock | timeouts tested without waiting | time logic, fast and deterministic |
| differential fuzzing | our scanner vs the standard library on millions of random inputs | parser differences (security) and edge bugs |
| property tests | an SSE stream split at every byte gives the same events | boundary bugs |
| stress and chaos | 200 clients with random uploads; timers firing as events arrive | races, counters leaving their bounds |
| end-to-end | real binaries; SIGTERM with a stream open | wiring, process behaviour |
| real data | every ShareGPT conversation | what synthetic data misses |
| architecture | import rules, Makefile dry run | design drift |
| regression | one test named after every bug (`TestBUG1…`–`TestBUG15…`) | the same bug coming back |

Numbers today: 132 tests, 5 fuzz targets, 11 benchmarks; statement coverage 85–98% per package.

## How bugs were found (bugs.md)

The race detector (BUG-1), new stress tests written to look for a specific kind of failure (BUG-9,
BUG-10), end-to-end runs (BUG-8), design review against the deployment (BUG-3, BUG-11), and an
independent bug-hunting agent (BUG-14, BUG-15). Each bug got a test that fails without the fix.

## Speed: how a bottleneck will be found

Every module has microbenchmarks; `make bench NAME=<step>` saves them so two steps can be compared.
Per-stage timers in every request say which stage grew; the load generator (step 2) measures the
gateway as a whole (E1: added latency, E2: streams per instance). Measured candidates that are not
applied yet wait in optimizations.md for the owner's decision.
