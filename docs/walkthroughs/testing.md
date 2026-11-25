# Walk-through: how correctness and speed are proven

## The process

| Command | When | What | Takes |
|---|---|---|---|
| `make quick` | before every commit (hook) | formatting, vet, static rules | seconds |
| `make check` | before every push (hook) | everything once: unit tests under the race detector, user races, end to end with the real binaries, nine fuzz targets, Linux build; every interleaving (short), flaky provider, reset and probe with real binaries | about 1.5 minutes |
| `make release` | before a version | check, then races 5× on 1, 4 and 8 CPUs (one process each), long user races, large inputs under the race detector, fuzz 60 s each, corpus, every interleaving to depth 11, mutations (`scripts/mutate.sh`), fault and load experiments with pass marks (`flaky`, `limit`, `failover`, `overload`, `burst`), stress plain and race, repeatability, benchmarks, Linux container tests and stress; `LIVE=1` adds the provider | 1 to 2 hours |
| `make live` | by hand | about 25 small paid calls | 1 minute |

`make hooks` installs the hooks. Every step runs even after a failure; a table and the exit code say what failed; logs in `bin/test/`.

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

Numbers (2026-11-25): about 230 test functions and 11 fuzz targets in three modules, 17.9K lines of Go including tests.

## How bugs were found (bugs.md)

The race detector (BUG-1), new stress tests written to look for a specific kind of failure (BUG-9,
BUG-10), end-to-end runs (BUG-8), design review against the deployment (BUG-3, BUG-11), and an
independent bug-hunting agent (BUG-14, BUG-15). Each bug got a test that fails without the fix.

## Speed: how a bottleneck will be found

Every module has microbenchmarks; `make bench NAME=<step>` saves them so two steps can be compared.
Per-stage timers in every request say which stage grew; the load generator (step 2) measures the
gateway as a whole (E1: added latency, E2: streams per instance). Measured candidates that are not
applied yet wait in optimizations.md for the owner's decision.
