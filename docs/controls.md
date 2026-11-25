# Controls catalog

Every limit, quota, counter, cache and clock in the gateway in one place: what it protects, its
unit and scope, the algorithm, where its state lives, when it is checked, what happens when it trips
or when its store fails, and which experiment measures it. Why these exist: first-principles.md §2.
Lessons from existing products: survey.md. Values are owner decisions; defaults below are proposals.

## 1. Vocabulary

| Term | Meaning |
|---|---|
| **Scope** | whose usage is counted: key, IP within key, account, model, backend (one vLLM "worker"), channel (one third-party upstream), global |
| **RPM** | requests per minute. Protects per-request overhead and fairness; blind to cost |
| **TPM** | tokens per minute. Our unit of GPU work and money. Split into **input** (prefill cost) and **output** (decode cost) where it matters |
| **Concurrency** | requests open at the same time. Holds KV memory, decode slots, connections |
| **Reserve before, correct after** | at admission, take the worst case (`input_estimate + max_tokens`); at the end, give back what was not used. Never lets a request exceed a limit (Envoy counts after and leaks one request; survey §2.6) |
| **Lease** | a reservation with an expiry, so a crashed gateway cannot hold capacity forever |

## 2. Order of checks on the request path

Cheapest first, reject early, reserve only for requests that will run. Steps 3–5 are **one** Redis
round trip (one Lua script) when Redis-backed knobs are on.

```
1 parse + size caps            memory          → 400 / 413
2 authenticate key             memory snapshot → 401 / 403
3 global gates                 memory          → 503 (kill switch, global concurrency, drain)
4 key / IP / model limits      Redis Lua       → 429 + Retry-After + x-ratelimit-* headers
5 billing reserve              per strategy    → 402
6 route: split + pick          memory          → (decision + reason)
7 backend / channel admission  memory          → wait in fair queue ≤ deadline, else spill, else 429
8 proxy                        upstream        → stream
9 settle: commit real tokens to TPM, settle billing, release concurrency and admission slots (always, via defer)
10 record: metrics, journal    memory → async
```

A rejected request releases everything reserved before it (step 5 failing releases step 4).

## 3. Client-side limits (who may take how much)

| Control | Scope | Unit | Algorithm (knob) | State | Check | On trip | Store down | Exp. |
|---|---|---|---|---|---|---|---|---|
| Request rate | key | RPM | sliding window (default) · fixed window · token bucket | Redis | step 4 | 429 | local bucket per instance (fail open, bounded) | E8 |
| Token rate | key | TPM (input + max_tokens reserved, corrected) | token bucket | Redis | step 4 + step 9 | 429 | local bucket | E8 |
| Concurrent streams | key | open requests | counter with leases (ZSET of request id → expiry) | Redis | step 4, release step 9 | 429 | local counter | E2, E8 |
| Request rate / streams | IP within key; subnet | RPM, open requests | sliding window | Redis | step 4 | 429 | local | E9 |
| Per-model limits | key × model | RPM, TPM | as above | Redis | step 4 | 429 | local | — |
| Max request size | key | input tokens, `max_tokens`, body bytes, messages | static caps | memory | step 1 | 400 / 413 | — | — |
| Spend cap | key (day / month) | credits | counter | Redis or PostgreSQL (per billing strategy) | step 5 | 402 | fail closed | E7 |
| Balance | account | credits | reserve → settle (row lock · Redis Lua · local lease) | PostgreSQL / Redis / memory | step 5, settle step 9 | 402 | fail closed (no free GPU time when money is unknown) | E7 |

Notes:
- **Fixed windows allow 2× bursts at the boundary** (end of one minute + start of the next);
  LiteLLM's per-minute counters work this way (survey §2.2). Sliding window or token bucket avoids it.
  E8 measures the overshoot of each.
- **Time** comes from Redis (`TIME`) inside the script, so instance clocks cannot disagree.
- **Concurrency must be released** even if the gateway crashes mid-stream: each slot is a lease that
  expires (e.g. after the request timeout) and is removed at settle.

## 4. Capacity-side limits (protecting the GPUs and the budget)

| Control | Scope | Unit | How the limit is set | State | Check | On trip | Exp. |
|---|---|---|---|---|---|---|---|
| Backend admission | backend (one vLLM) | somebody waiting at the backend, plus local in-flight counts | not configured (allocation.md §2); whether it also keeps TPOT ≤ 33 ms is tested in E5 (O-3 kept as fallback) | memory (local counts) + scraped `/metrics` | step 7 | wait in queue | E3, E5 |
| Saturation signal | backend | `num_requests_waiting`, KV usage, recent TTFT | thresholds (O-3) | scraped, few hundred ms old | step 6 | backend skipped | E3 |
| Admission queue | model | queued requests, wait time | max length and deadline (owner) | memory | step 7 | 429 + `Retry-After` after the deadline; SSE keep-alive while waiting (Cloudflare 100 s) | E5 |
| Fair queuing | key, then IP within key | tokens | deficit round robin weighted by estimated tokens | memory | step 7 | — | E9 |
| Priority classes | key class | — | owner keys > shared key > flagged | memory | step 7 | lower class waits | E9 |
| Channel rate limits | third-party channel and its upstream keys | provider RPM / TPM / concurrency | provider plan | memory (single instance), Redis later | step 7 | try next channel; key cooldown on provider 429 | E6 |
| Budget | none by default (absent = infinity, D-51); user balance and per-user, per-model limits are the launch gate (allocation.md §8) | money | account | Redis or memory + ledger | step 6 | channel not eligible | E6 |
| Health / breaker | backend, channel | errors, timeouts | error rate window, half-open probe | memory | step 6 | not eligible; recent failures move a channel to the back, not out (OpenRouter, survey §2.5) | E10 |

## 5. Global limits (protecting the gateway itself)

| Control | Unit | Default proposal | On trip |
|---|---|---|---|
| Max open connections / streams per instance | count | from E2 (≥ 10,000 target), set below the measured knee | 503 |
| Max request body, header size, read timeouts | bytes, seconds | 1–4 MB body (to confirm with vision input), 64 KB headers | 413 / close |
| Third-party spend | money | counted always; no limit by default; kill switch | spill-over off |
| Kill switches | — | third-party off; shared key off; maintenance | 503 / 401 |
| Journal backlog | records | when spill fails, stop admitting | 503 |
| Drain | — | on shutdown: stop admitting, finish streams to a deadline | — |

## 6. Billing

| Item | Rule |
|---|---|
| Price | per model alias: input, cached input, output (reasoning = output, D-24); versioned with effective time; official list price (D-23) |
| Reserve | `estimated_input × in_price + max_tokens × out_price` (`n > 1` multiplies); requests without `max_tokens` get a default cap |
| Settle | real usage from upstream `usage` (or counted from the stream): charge actual, release the rest |
| Cached input | priced lower when the upstream reports it (`prompt_tokens_details.cached_tokens`; vLLM needs `--enable-prompt-tokens-details`) |
| Disconnect | charged for tokens produced up to cancellation |
| Idempotency | request id is the ledger key; retries and replays cannot charge twice |
| Ledger | append-only; balance is a projection; hourly rollups (D-34) |
| Reconciliation | ledger sum = balance; our token counts vs upstream usage per channel; billed = mock's exact count in tests |
| Strategies | row lock · Redis Lua · local lease (knob `billing`, E7) |

## 7. Caching

| Cache | What | Where | Measured by |
|---|---|---|---|
| **Prefix (KV) cache on the GPU** | vLLM keeps KV of earlier prompts; a request with the same prefix skips that prefill | inside vLLM | hit rate from vLLM metrics and `cached_tokens`; TTFT (E4) |
| Prefix affinity (router) | send same-prefix requests to the backend that probably holds the prefix: hash of the first N token blocks or the session id → preferred backend, followed only within a load margin (llm-d, SGLang, AIBrix; survey §2.7–2.8) | gateway memory: recent (prefix hash → backend) map with LRU | hit rate gain vs load imbalance (E4) |
| Config snapshot | keys, prices, channels, routes cached from PostgreSQL | memory, atomic swap, refresh interval | revoke takes effect within the interval |
| Response cache | identical request → stored answer | not built (features G) | hit rate measured on journal data first |

## 8. Time: what is recorded for every request

Monotonic clock, nanoseconds, stored in the request context and the journal; histograms in metrics.

| Timestamp | Meaning |
|---|---|
| `t_recv` | request headers read |
| `t_parsed` | body parsed and validated |
| `t_authed` | key checked |
| `t_limited` | limits and reservation done |
| `t_routed` | decision made |
| `t_admitted` | left the admission queue |
| `t_up_conn` | upstream connection ready (reused or new) |
| `t_up_first` | first byte from upstream |
| `t_cl_first` | first byte flushed to client |
| `t_up_last` / `t_cl_last` | last token from upstream / to client |
| `t_done` | settled and recorded |

| Derived | Formula | Use |
|---|---|---|
| Queue wait | `t_admitted − t_routed` | admission (E5) |
| Gateway overhead | `(t_up_get_conn − t_body_read) + (t_cl_first − t_up_event)` minus queue wait; connecting is separate (BUG-19) | E1; per stage from the stage timers |
| TTFT (client view) | `t_cl_first − t_recv` | SLO |
| TTFT (backend) | `t_up_first − t_admitted` | router quality, cache effect |
| TPOT | `(t_cl_last − t_cl_first) ÷ (output_tokens − 1)` | 30 tok/s floor |
| Inter-token gap p99 | per stream, from chunk times | detects decode stalls (chunked-prefill stalls, results.md) |
| End to end | `t_cl_last − t_recv` | |

## 9. Counters and metrics (live, in memory, Prometheus exposition)

| Family | Labels | Examples |
|---|---|---|
| Requests | variant, model, outcome, status | `requests_total`, `requests_in_flight` |
| Latency histograms | variant, model, backend | TTFT, TPOT, queue wait, gateway overhead, per-stage durations |
| Tokens | variant, model, backend/channel, kind (input, cached, output) | `tokens_total` |
| Limits | scope, limit, result | `limit_checks_total{result=allow|deny}` |
| Routing | decision, reason, backend | `route_decisions_total`, `spill_total{reason}` |
| Backends | backend | scraped running / waiting / KV usage; local in-flight prefill tokens; breaker state |
| Billing | strategy, result | reservations, settle errors, reconciliation drift |
| Money | channel | spend, budget remaining |
| Cache | backend | prefix hit rate, affinity followed / broken |
| Runtime | — | goroutines, heap, GC pauses, open connections |
| Journal | — | written, backlog, errors |

Every metric carries `variant` (design.md P7), so experiments never mix.

## 10. Defaults the owner sets (collected here, decided in module briefs)

| Value | Proposal | Decided in |
|---|---|---|
| Rate-limit algorithm per scope | sliding window for RPM, token bucket for TPM | phase 4 brief, after E8 |
| Default RPM / TPM / concurrency for a new key | per key class | phase 4 |
| Default `max_tokens` cap when missing | e.g. 4,096 | phase 4 |
| Backend admission limits | none to set (allocation.md §2) | checked in E5 |
| Queue deadline and length | e.g. 10 s, 2× backend capacity | phase 3 |
| Affinity margin and prefix length | none to set (allocation.md §2) | checked in E4 |
| Store-down behaviour | limits fail open locally; billing fails closed | phase 4 / 8 |
| Balance per user, limits per user and model | no launch without them (D-51) | step 4 |
