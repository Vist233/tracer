# Learning path

The owner knows backend development but has not built a large project. Approach: **build directly,
learn just in time.** No separate study phase. The AI writes the code (D-37); the owner learns by
deciding. Each phase brief starts with the two or three ideas the phase needs, a short reading list and
one small exercise (a prediction or a paper design); the owner decides, the AI builds, and the owner
walks through the result until it can explain it.

## Per phase

| Phase | Learn before / while building | Exercise before deciding |
|---|---|---|
| 0 mock upstream (AI writes, owner reads) | how an LLM server behaves: prefill vs decode, TTFT / TPOT, queueing as load rises | read the mock and predict its latency curve before running it |
| 1 pass-through proxy | goroutines, `context` cancellation, `net/http` server and `Transport` (timeouts, connection pool), `http.Flusher`, SSE format, `io.Copy` and buffers | a 50-line SSE relay that stops the upstream when the client disconnects |
| 2 load generator | closed vs open loop, percentiles (p50/p99), coordinated omission, Poisson arrivals | measure the relay from phase 1 two ways and explain the difference |
| 3 channels and scheduler (read highlights.md §3 first) | opportunity cost and online allocation, regret, why tuned weights do not transfer; load balancing (round robin, least loaded, power of two choices), stale load signals, health checks, retry budgets, bounded queues | simulate the four policies on paper with three backends and one 8K prompt |
| 4 keys and billing v1 | PostgreSQL transactions, isolation levels, `SELECT ... FOR UPDATE` / conditional `UPDATE`, idempotency keys, append-only ledgers, migrations, `pgx` with hand-written SQL (D-32) | two goroutines spending the same balance: break it, then fix it |
| 5 billing v2 / v3 | Redis data types and Lua atomicity, write-behind consistency, leases | write the reserve script and test it under `-race` with 500 goroutines |
| 6 admin API and CLI | REST resource design, auth separation, audit logs, pagination | design the endpoint list before coding |
| 7 guard | token bucket vs sliding window, fair queuing (deficit round robin), EWMA, SimHash | rate-limit one key while a second key stays fast |
| 8 journal and resilience | bounded async writers, backpressure, graceful shutdown, circuit breakers | kill the journal disk mid-load: nothing lost, nothing blocked |
| 9 observability and tuning | Prometheus metric types, histograms, per-stage timing, `pprof` (CPU, heap, goroutine), escape analysis | find one real hotspot with pprof and measure the fix |
| 10–12 comparison, deploy, open run | fair benchmarking, Cloudflare origin setup, systemd, backups, incident notes | write the comparison method before running it |

## Large-project habits (learned along the way, enforced by review)

- **Write the design first, then code.** Each phase brief has a short design; changes go to
  `decisions.md` with the reason. This is how large teams work and what interviewers ask about.
- **Small packages with clear ownership.** `internal/` layout in architecture §2a; each package owns
  its state; interfaces only at boundaries (upstream, store, clock), so tests can replace them.
- **Tests from day one.** Table-driven unit tests, `-race` always, one end-to-end test per phase
  against the mock. Standards grow per phase (D-22).
- **Measure before optimizing.** Every performance claim has a benchmark or a load-test result.
- **Small commits, one change each,** with messages that say why.
- **Errors are values with context** (`fmt.Errorf("...: %w", err)`), never ignored; logs are
  structured (`slog`).

## References (read the part a phase needs, not cover to cover)

- *The Go Programming Language* (Donovan, Kernighan): chapters 8–9 (goroutines, channels, concurrency).
- Go blog: "Go Concurrency Patterns: Context", "Go Concurrency Patterns: Pipelines and cancellation".
- `net/http` source: `server.go` (`conn.serve`), `transport.go` (connection reuse); "The complete guide
  to Go net/http timeouts" (Cloudflare blog).
- *Designing Data-Intensive Applications* (Kleppmann): chapter 7 (transactions) for phases 4–5.
- Gil Tene, "How NOT to Measure Latency" (coordinated omission) for phase 2.
- Mitzenmacher, "The Power of Two Choices in Randomized Load Balancing" (summary is enough) for phase 3.
- vLLM docs on chunked prefill and scheduling; vLLM production-stack router and llm-d scheduler
  (architecture §5.4) for phase 3.
