# Decisions

Working rule of this project: **the owner makes the important calls; the AI handles the rest.**
This is the owner's first high-concurrency project, so the important calls are also the learning.

- **Owner decides**: anything that shapes the architecture, costs money, exposes the system, or
  defines what "good" means. The AI prepares options with trade-offs and a recommendation, then waits.
- **AI default**: implementation details with a conventional answer. The AI picks, writes the reason
  here, and the owner may overturn any of them at any time.

## Waiting for the owner

| # | Question | Options / AI recommendation |
|---|---|---|
| O-2 | Which third-party providers fill in, and the budget cap per hour and per open run | providers decided (D-46, D-48); budgets configurable, infinity for now; the cap is enforced by the gateway |
| O-3 | Saturation thresholds and spill-over policy (architecture §5) | to be set from the 4090 runs (inference-serving/docs/tuning-plan.md); A100 data (inference-serving/docs/results.md): short chat holds targets to ~64 concurrent, 8K inputs only to ~8; threshold should count in-flight prefill tokens, not requests; re-measure on the 4090s |
| O-4 | Abuse detector actions: observe-only or enforcing during the first open run | observe + act only on very high scores |
| O-5 | Date and window of the 8-hour open run; what counts as success | proposal: success = report with peak concurrency, latency percentiles, billing accuracy, detector results (see project goal) |
| O-6 | Final project names | working names `llm-gateway`, `inference-serving` |
| O-7 | Retention period of the request journal, and where copies are kept | to choose; journal is encrypted and stays outside the repositories |
| O-21 | State on the hot path: per-request Redis / PostgreSQL calls, or local-first leases with batched coordination (first-principles.md §7.2) | recommendation: build per-request Redis first as the baseline (simpler, learning), then local-first leases; make the winner of E7/E8 the default |

## Decided

| # | Decision | By | Reason |
|---|---|---|---|
| D-1 | Two repositories: gateway and inference serving | owner | gateway is the learning target; serving only has to work |
| D-2 | 4-bit weights and quantized KV cache; "usable" is the bar | owner | memory, not speed, limits concurrency |
| D-3 | Open the gateway to the public for ~8 hours for real traffic | owner | real traffic is the point; preconditions in architecture §10 |
| D-4 | Abuse detection in the guard layer | owner | needed for public traffic |
| D-5 | Target hardware: 3 × RTX 4090 48 GB, one vLLM instance per GPU | owner, 2026-11-22 | 1 RMB/hour more than 24 GB; fits Qwen3.6-35B-A3B with ~20 GB left for KV |
| D-6 | Model: Qwen3.6-35B-A3B, AWQ 4-bit weights, FP8 KV cache (llama.cpp Q4_0 KV as an experiment) | owner, 2026-11-22 | newest model that fits; hybrid attention keeps KV small |
| D-7 | Debug serving on Colab A100 40 GB (via the `colab` CLI) until usable, then deploy to the GPU server | owner, 2026-11-22 | closest Colab card to 48 GB |
| D-8 | Record every request in full: input, output, all detection signals and decisions | owner, 2026-11-22 | detector tuning, traffic replay, run report; design in architecture §9 |
| D-9 | Latency targets (goodput): TTFT p99 < 2 s, TPOT p99 < 100 ms; serving measured with `vllm bench serve`, gateway load generator written in Go | owner, 2026-11-22 | standard, comparable numbers; the Go generator is learning work |
| D-10 | Product scope: keys, quotas, per-token billing (admin credits, no payments), admin API, comparison with new-api; for the owner's own use under the owner's domain | owner, 2026-11-22 | design in product.md |
| D-11 | ~~Division of labour: owner hand-writes proxy, scheduler, billing, rate limiting; AI does design options, review, tests, tooling, mock, comparison harness~~ superseded by D-37 | owner, 2026-11-22 | |
| D-12 | Anthropic `/v1/messages` later; chat completions first | owner, 2026-11-22 | focus |
| D-13 | Admin through an admin API + CLI first; no web console yet | owner, 2026-11-22 | backend is the learning target |
| D-14 | Cloudflare in front of the gateway | owner, 2026-11-22 | the domain is on Cloudflare; edge TLS and DDoS protection; gateway must trust client-IP headers only from Cloudflare (product.md §5) |
| D-15 | Gateway on its own server, separate from the GPU server, joined by a private link | owner, 2026-11-22 | production-like; gateway benchmarks free of GPU noise |
| D-16 | Subdomain `llm.<domain>` for the data plane and self-service; `api.<domain>` stays for the owner's other APIs; admin on a private address | owner, 2026-11-22 | |
| D-17 | Project goal: a portfolio piece for entering the workforce; strong measured data and a clear, defensible design | owner, 2026-11-22 | drives every report and document |
| D-18 | Redis is part of the first version (rate limits and reservations from phase 4) | owner, 2026-11-22 | standard backend component; billing still compares row lock, Redis Lua and local leases |
| D-19 | Request journal stays in the gateway (not the inference side) | owner, 2026-11-22 | records are small; the gateway sees guard, routing and billing data that inference never sees |
| D-20 | No long-running `cloudflared` on the owner's server (temporary use only); Cloudflare proxies DNS to the origin, origin accepts only Cloudflare | owner, 2026-11-22 | replaces O-13 |
| D-21 | Code in a private Git remote | owner, 2026-11-22 | |
| D-22 | Engineering standards (tests, race detector, benchmarks, CI, lint) set phase by phase in each phase brief | owner, 2026-11-22 | owner learns them as they are needed |
| D-23 | Prices: each model billed at its official list price (self-hosted Qwen at the official Qwen API price) | owner, 2026-11-22 | prices looked up when phase 4 starts |
| D-24 | Thinking off by default, on per request; reasoning tokens billed as output tokens | owner, 2026-11-22 | thinking used ~900 tokens for a one-sentence answer |
| D-25 | Served context: 200K tokens (`--max-model-len 200000`) for tests and deployment (was 262,144) | owner, 2026-11-22 | hybrid attention keeps long-context KV small |
| D-26 | The open run hands out a key with a quota (no anonymous access) | owner, 2026-11-22 | identity = key, plus client IP from Cloudflare for detection |
| D-27 | Secrets in a server environment file readable only by the gateway user; daily PostgreSQL backups with restore checks | owner, 2026-11-22 | |
| D-28 | Serve more users rather than faster single streams: MTP off (KV capacity ~2× larger) | owner, 2026-11-22 | measured: MTP +10–40% per stream, KV 1.21M → 0.64M tokens |
| D-29 | Service-level floor: every stream ≥ 30 output tok/s (TPOT ≤ ~33 ms); long conversations are fine as long as service stays up | owner, 2026-11-22 | capacity is counted against this floor |
| D-30 | Pick the model, then run load tests on the owner's own GPU server; Colab work ends after the 9B comparison | owner, 2026-11-22 | serving side is close to done |
| D-31 | Model confirmed: Qwen3.6-35B-A3B (AWQ 4-bit, FP8 KV); Qwen3.5-9B is the fallback if mixed-load p99 cannot be fixed by prefill chunk tuning | owner, 2026-11-22 | same throughput, much stronger model; 2× short-chat capacity; weakness (chunked-prefill stalls) has a known fix (inference-serving/docs/results.md) |
| D-32 | Dependencies: Go standard library + `pgx` + `go-redis` only; SSE, metrics exposition, limiter and pools written by hand; no web framework, ORM, code generator or OpenTelemetry SDK in v1 | owner, 2026-11-23 | learn the layers that matter; no needless complexity (Redis client stays a library) |
| D-33 | Agent access through the REST admin API only (private listener, admin token); no MCP server in v1, since a thin MCP wrapper over the REST API is easy to add later | owner, 2026-11-23 | simplest; survey §2.2 |
| D-34 | Metrics and records: live counters and histograms in memory, Prometheus scrape + Grafana; every request in the async journal; hourly rollups in PostgreSQL; no per-request row on the hot path | owner, 2026-11-23 | avoids LiteLLM's spend-log bottleneck (survey §2.2) |
| D-35 | No public status page for now; priority is a server that stays up; data and reports come later | owner, 2026-11-23 | |
| D-36 | Smart routing = a routing algorithm: (1) split each request between self-hosted GPUs and third-party APIs, (2) choose among the GPUs by load, (3) prefer the GPU that likely holds the request's prefix in cache, bounded by load. No `model: auto` | owner, 2026-11-23 | prefix-cache affinity moves into v1 (phase 3b), measured against the plain policies |
| D-37 | Division of labour: the AI writes all code (core path included), tests and tools; the owner makes the core decisions (design.md §6) and approves each module after it can explain it. Code is organised for ablation: every core decision is a knob with a baseline (design.md) | owner, 2026-11-23 | the owner's value is in judgment and understanding; ablation makes every decision measurable |
| D-38 | The mock upstream is a standalone tool outside the gateway's scope (own Go module `tools/mockllm`, talks to the gateway only over HTTP); not reviewed module by module. Phase 0 recommendations accepted: engine-step model as realistic as practical, calibration tolerance ±20% on p50 (P0-2), tokens = ⌈bytes ÷ 4⌉, one process with N backends, 4090 profile scaled from the A100 until measured. Prediction exercise skipped | owner, 2026-11-23 | the owner's focus is the gateway |
| D-39 | Phase 1: OpenAI error format with stable codes (P1-1); per-phase timeouts as in phase-1.md §6 (P1-2); latency budget p50 < 0.5 ms / p99 < 2 ms, provisional until measured (P1-3); body 8 MB, headers 64 KB (P1-4); the gateway always generates its own request id (internal id and idempotency key) and keeps the client's id as `x-client-request-id` (P1-6); streams always request usage upstream, and the usage event is dropped when the client did not ask for it (P1-7); per upstream up to 1,024 idle connections, 90 s idle timeout (P1-8) | owner, 2026-11-23 | |
| D-40 | Backups local first: daily PostgreSQL dump (plus WAL archive) to the gateway server's own disk with a weekly restore test; off-server copies decided later. Request log kept 14 days on the server | owner, 2026-11-23 | |
| D-41 | Hop 1 (front door): a cap on open requests per instance, provisional 10,000, set from E2 just below the measured knee, 503 beyond it; a global budget for request-body bytes held in memory (256 MB), 503 beyond it, a body released at the upstream's first byte; the body limit derived from the longest supported context (code default 1M tokens × 8 bytes = 8 MB, P1-4 unchanged; our deployment config 200K → 1.6 MB), per-model context checks belong to the router (phase 3); request ids time-ordered (48-bit ms timestamp + 80 random bits); public listener HTTP/1.1 only; Cloudflare is the edge in front of the gateway; a panic answers 500 for that request only | owner, 2026-11-24 | highlights.md §2.2–2.3 |
| D-42 | Hop 2 (protocol): one hand-written scanner (`internal/jsonscan`, its own module) validates the whole body and yields the positions of every field the gateway needs in the same single pass, with no decoding and no allocation; `messages` is checked for structure (non-empty array of objects, valid `role`, `content` type), its text is never decoded. Escaped key names are unescaped before comparison and a duplicated field the gateway reads is a 400 (parser-differential defence; confirmed by the owner in the walk-through 2026-11-24 over 'keep the last and strip the others': duplicates come only from attacks or broken clients, and RFC 7493 requires unique names). `n` other than 1 is a 400 (callers loop). Body edits splice bytes at recorded positions: replace a value if the key exists, insert before the closing brace if not; never decode and re-encode. Token estimate = ⌈body bytes ÷ 3.8⌉ (about 20% Chinese traffic at 3 bytes/token, 80% other at 4), a configurable knob tuned in step 9. `max_tokens` is never added to the client's request; the reservation assumes the largest possible output (client `max_tokens`, else the model's maximum output = context − input), bounded by a configurable reservation cap, and is settled from real usage. SSE events are classified by a structural scan of each event's top-level keys with the same scanner (not substring search). After the first byte an error is sent as an SSE error event, then the stream is closed (P1-5) | owner, 2026-11-24 | highlights.md §2.5 |
| D-43 | Hops 9–10 (proxy): headers to upstreams from a whitelist only (client key, IP, cookies never forwarded), every header in and out documented in wire-contract.md; one connection pool per upstream; upstream errors passed through sanitized in our format; one cancellation tree (client gone, drain, total, first-content and idle timers, failed writes all cancel one context, which aborts the upstream); TTFT = first content event flushed to the client, first-byte times kept for analysis; body released at the first byte to the client; usage event dropped when the gateway forced it; without upstream usage the settlement estimates in the client's favour (prompt = ⌈bytes ÷ 4⌉, completion = content events, marked estimated; reservations keep ÷ 3.8); metrics without per-key labels, histogram edges at the service promise (TTFT 2 s, TPOT 33 ms); request log with the full client IP, 14 days, no message text (optional content recording is the journal's, phase 8); phase 1 forwards the model name unchanged to its single upstream | owner, 2026-11-24 | phases/step-1.6-proxy.md |
| D-44 | Non-stream answers: if no answer after 30 s, the gateway sends status 200 and then one space every 20 s until the JSON arrives (JSON allows leading whitespace; keeps Cloudflare's 100 s idle cut away); after that point a late upstream error is reported as an error JSON body with status 200; keep-alive starts, spaces sent and late errors are counted in metrics. Non-stream response size limit derived like the request limit: max context × 8 bytes (8 MB code default, 1.6 MB for the 200K deployment), over it → 502. Non-stream requests with `logprobs` are rejected (400) until someone needs them (stream requests with logprobs are fine: each event is bounded); any value other than false/null counts as requested (BUG-15). Extended in review to streams: the same keep-alive before the first event, as SSE comments (BUG-11) | owner, 2026-11-24 | phases/step-1.6-proxy.md §9, bugs.md |
| D-45 | Step 2: open-loop load generator as an independent module `tools/loadgen` (own SSE parser, so one parser bug cannot hide on both sides); four workloads (short: ShareGPT lengths; long: Mooncake conversation; mixed: 85% ShareGPT + 15% 8192/256; agent: Mooncake tool & agent); Poisson by default, bursty as a variant; latency counts from the planned send time; a run whose own send lag p99 is above 10 ms is invalid; capacity = highest rate where 95% of requests meet the targets. Mooncake chosen over the 2.37 GB LMCache set. Its timestamps are rounded to 3 s, so only order, lengths and prefix blocks are used; it has no session ids, so agent turns arrive open loop | owner, 2026-11-25 | experiments/, tools/loadgen |
| D-46 | O-2 (providers): own vLLM, DeepSeek, OpenAI, Anthropic, DashScope China and Singapore (switchable), OpenCode and Command Code; every provider is configuration, changed without code unless it has a new wire protocol. Budgets (money) still open | owner, 2026-11-25 | phases/step-3.1-channels.md |
| D-47 | Channel capacity has kinds: metered APIs by RPM/TPM, coding plans by 5-hour and weekly windows with an expiry/reset time; own GPUs by measured load (O-3). Plans serve agents only (confirmed in D-48) | owner, 2026-11-25 | phases/step-3.1-channels.md |
| D-48 | First channels: DeepSeek and Command Code, OpenAI-compatible only; no Anthropic adapter for now. Alibaba China coding plan not supported (maybe a later PR). Limits per model and per channel plus budgets are configuration, all default to infinity. A plan's refusal carries a reset time; the channel is used again from that time (OpenCode behaves the same). Plan channels are for agents only: the owner grants them to the agents' own gateway API keys | owner, 2026-11-25 | phases/step-3.1-channels.md |

## AI defaults (overturn any time)

| # | Default | Reason |
|---|---|---|
| A-1 | OpenAI chat protocol in and out | every engine and most providers speak it |
| A-2 | Custom streaming proxy, not `httputil.ReverseProxy` | need retries before first byte, token counting, cancellation |
| A-3 | Power of two choices over self-hosted backends | robust to stale load snapshots |
| A-4 | One vLLM instance per GPU, no tensor parallel | gives the scheduler three real backends |
| A-5 | Mock upstream first; develop gateway without GPUs | fast iteration, reproducible overload |
| A-6 | Prometheus exposition (hand-written, D-32) + pprof; no OpenTelemetry in v1 | standard, free |
| A-7 | Operational logs carry no prompt text; full content lives only in the encrypted request journal, outside the repositories | keeps secrets and strangers' data in one guarded place |
| A-8 | Go as the language | fits long-lived concurrent streams; standard for gateways; core backend skills |
| A-9 | Serving: plain vLLM in Docker, one container per GPU, no Kubernetes control plane; their routers are read as references | one model on three GPUs; the scheduler is ours to build (inference-serving/docs/deployment.md) |
| A-10 | vLLM pinned to 0.33.0 on Colab; flags from the official Qwen3.6 recipe, batch sized for concurrency | reproducible runs |
| A-11 | Stack: Go standard library `net/http` (no web framework), `pgx` for PostgreSQL (hand-written SQL), `go-redis`, `log/slog`; metrics exposition written by hand (superseded in part by D-32) | transparent performance, learn HTTP itself |
