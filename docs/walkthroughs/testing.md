# Walk-through: how correctness and speed are proven

Updated 2026-11-26 (BUG-33). A picture of this page exists as the owner's "test map" artifact.

## 1. Four gates

Each gate contains the one before. Every step runs even after a failure; a table and the exit code say what failed; logs in `bin/test/`.

| Gate | When | Takes | Adds |
|---|---|---|---|
| `make quick` | every commit (pre-commit hook, `make hooks`) | seconds | gofmt, go vet in three modules, architecture tests (import rules, static rules) |
| `make check` | every push (pre-push hook) | about 3 minutes | vet with the `e2e`, `stress`, `live` tags; Linux amd64/arm64 build; unit tests under the race detector; user races; end to end with the real binaries; every interleaving to depth 7; nine fuzz targets 3 s each |
| `make release` | before a version | 1 to 2 hours | coverage per package (report only, 93.2% on 2026-11-26); races 5× on 1, 4 and 8 CPUs (one process each); every interleaving to depth 11 (about 10 million histories); mutations; long user races; large inputs under race; fuzz 60 s each; the ShareGPT corpus; stress plain and race; repeatability; five fault experiments with pass marks; benchmarks; Linux container tests when Docker runs; `LIVE=1` adds the provider |
| `make deploy-test` | before going online | 2 minutes | the deployment in Docker compose: two gateway containers, PostgreSQL, Redis, mockllm; money shared exactly, `docker kill -s KILL`, stores stopped under load |
| Colab and the provider | by hand | hours / 1 minute | **Colab load** (`scripts/colab_run.py`): E1, E2, capacity, fault experiments on a machine without a desktop; **Colab release**: the whole release on Linux (race and stress included) when local Docker is off; `make live`: about 25 paid calls |

Numbers (2026-11-26): 245 test functions, 11 fuzz targets, 18 benchmarks, 27 test functions named after bugs, 14 mutations, 5 fault experiments; 8.3K lines of tests in 18.8K lines of Go.

## 2. Kinds of tests and what each catches

| Kind | Example | Catches | Found |
|---|---|---|---|
| lint | gofmt, go vet, static rules (who may start a goroutine, who may call `time.Now`, one place decides `client_timeout`; since BUG-38: a statement writing accounts or leases runs under the account lock, database drivers only in `store`, the key format only in `auth`) | drift from conventions that are easy to break | 14, 16, 38 family |
| import rules | each internal package's allowed imports, following D-58 (`store`→`budget`, `admin`→`store`,`auth`); third parties only `pgx`, `go-redis` (D-32) | broken module boundaries, a dependency added in passing | design drift |
| lost replies | a TCP proxy cuts the connection after the server committed and before the reply (`store/lostreply_test.go`): each money statement repeated has its effect once | money wrong after a retry | – |
| stores stopped under load | `docker stop` of the own `tracer-postgres` / `tracer-redis` while requests run (release only, `TRACER_DOCKER=1`): every answered request charged once, 503 after 30 s without a beat, nothing refused when Redis is down | behaviour of the six rules (step-4 §14) with real outages | – |
| kill -9 | real gateway processes, one killed without a flush: the other serves, the lease returns in ~60 s, the equations hold every second (release only, `TRACER_SLOW=1`) | money after a crash | – |
| database tests | `store`, `admin` and end to end with the gateway, each test in a schema of its own, on the own container `tracer-postgres` (`make stores`); in `check` and `release` when it runs | SQL, locks, migrations, equations of money, keys before the body | 35, 36, 37, 38 |
| table tests, fake clock | 25 ways a body can be invalid; timeouts without waiting | logic | most |
| regression | one test per bug, failing before its fix | the same bug again | BUG-1..33 |
| interleavings | every order of three requests, a reload and the clock against rules written without the code | order-dependent meaning (not memory) | 23 |
| mutations | damage one rule, the tests must fail (capacity, a dispatch rule, eight budget rules) | whether the tests test anything | 23 of 23 caught; four survived once and the tests were strengthened |
| differential fuzzing | our scanner against the standard library on millions of inputs | parser differences (security), edges | 20, 32 |
| real data | every ShareGPT conversation | what synthetic data misses | — |
| race detector | `-race`, 1/4/8 CPUs, 5 repetitions | data races | 1 |
| user races | many users against invariants ("never above, not for an instant") | correct memory, wrong result | 9, 10, 21 |
| stress | real processes, up to 5,000 streams, chaos (race build 1,500) | leaks, counters out of bounds | 16 |
| end to end | real binaries; SIGTERM with a stream open | wiring, process behaviour | 8, 26, 27 |
| fault experiments | flaky, limit, failover, overload, burst with a fault timetable and pass marks | **whether a rule is right**; enumeration only shows the code follows it | 27 (0% → 80%) |
| load experiments | open loop; E1 added latency, E2 streams per instance | speed, capacity | OPT-5 |
| benchmarks | per module, saved per step | slowdowns | — |
| live | Command Code | provider habits a mock does not have | 17, 18, 19 |

## 3. When a bug is found: seven steps (D-56)

1. **Find**: write down what was seen and its numbers.
2. **Red**: a test that reproduces it and **fails on the old code**. Without this the test is not known to test the bug.
3. **Root cause**: the five questions of concurrency.md §1; decide whether the implementation is wrong or the rule itself.
4. **Fix**: the smallest change, on a branch or a worktree (a long run on the main checkout must not see a half change).
5. **Green**: the test of step 2 passes, and every other test.
6. **Widen**: tests for the same family; a mutation for the rule in `scripts/mutate.sh`; an experiment if the rule was wrong.
7. **Record**: bugs.md (seen, found by, cause, fix, guard); the commit names the bug and its evidence.

Then `make check`, commit, `make release`; a change to a rule also runs its fault experiment (locally or on Colab). BUG-28..33 went this way: five tests failed on the old code first.

## 4. What could be added

| Addition | Catches | Gate | Cost |
|---|---|---|---|
| `go test -shuffle=on` | tests that depend on their order | check | free |
| coverage per package, reported, no threshold | branches nobody tests | release | free |
| experiments with a race-built gateway | data races under realistic traffic | Colab | free, 5–10× slower |
| mutations for `provider` and `dispatch` | whether classification and retry tests are effective (only `capacity` today) | release | free |
| interleavings with "broken answer" and "timeout" moves | orders around BUG-28/29 rules | check, release | free |
| benchmark comparison with the last release, alarm above 10% | slowdowns | release | free (own script) |
| staticcheck, govulncheck | more misuse; known holes in dependencies | check | download, waiting for the owner |
| container tests on `tracer-postgres`, `tracer-redis` | reserve, settle, limits on the real stores | check (short), release (long) | v1/v2 |
| Lua against Go, the same random sequence | the Redis script and the local bucket disagree | check | v2 |
| kill −9, then the three equations | money wrong after a crash | release | v2 |
| E7, E8, E1 with limits and money on | escrow pays (P4-10); Redis is needed with two instances | release, Colab | v2 |

## 5. Speed: how a bottleneck will be found

Every module has microbenchmarks; `make bench NAME=<step>` saves them so two steps can be compared.
Per-stage timers in every request say which stage grew; the load generator measures the gateway as a whole (E1: added latency, E2: streams per instance). `tools/storebench` measures one Redis Lua round trip and one PostgreSQL reserve and settle,
the two numbers P4-10 rests on. Measured candidates that are not applied yet wait in optimizations.md for the owner's decision.
