# Feature catalog

Every feature the gateway needs, checked against mature relays and AI gateways (new-api / one-api,
LiteLLM proxy, Portkey, Envoy AI Gateway, Cloudflare AI Gateway, OpenRouter) and against what this
project found in testing. Status 2026-11-22: design only.

Priority: **v1** = in the first complete version (end of phase 5–8), **v1.x** = before the open run
(phase 11–12), **later** = after the open run, **out** = deliberately not built.
Phase numbers refer to `roadmap.md`.

## A. API compatibility

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| `POST /v1/chat/completions`, streaming and non-streaming | v1 | 1 | the main path |
| `stream_options.include_usage`; usage on every response | v1 | 1 | billing depends on it; count from the stream when an upstream omits it |
| Tools / function calling, `tool_choice`, parallel tool calls | v1 | 1 | passed through; agents need it |
| Structured output (`response_format` json_object / json_schema) | v1 | 1 | passed through; rejected early for channels that do not support it |
| Reasoning: `reasoning` / `reasoning_content` in responses | v1 | 1 | normalized to one field in responses |
| Thinking parameter normalization (`reasoning_effort`, `thinking`, `enable_thinking`) | v1 | 3 | per-channel translation (product.md §2.1) |
| Parameter mapping per channel (`max_tokens` ↔ `max_completion_tokens`, unsupported params stripped) | v1 | 3 | each channel declares what it accepts |
| Model name mapping (public alias → upstream model id) | v1 | 3 | |
| `GET /v1/models` filtered by key, with context length and capabilities | v1 | 4 | |
| Error mapping: upstream errors → OpenAI-format errors with stable codes | v1 | 1 | never leak upstream keys or internal URLs |
| Image input (vision) | v1.x | 11 | Qwen3.6 is multimodal; needs vLLM without `--language-model-only` |
| `POST /v1/responses` (OpenAI Responses API) | v1.x | 11 | used by newer OpenAI clients; translate to chat for channels that lack it |
| `POST /v1/messages` (Anthropic) | later | — | D-12 |
| `POST /v1/embeddings` | later | — | only if a use appears |
| `n > 1`, `logprobs`, `seed`, `stop` | v1 | 1 | passed through where supported; `n` multiplies the reservation |
| Legacy `/v1/completions` | out | — | |
| Image / audio generation, fine-tuning, files, batches | out | — | |

## B. Routing and scheduling

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| Channels: kind, base URL, secret ref, models, weight, priority, enabled | v1 | 3 | |
| Capability registry per channel (context length, tools, vision, structured output, thinking format) | v1 | 3 | discovered from vLLM `/v1/models` where possible |
| Hard filters: model, context fit, capability, breaker, budget | v1 | 3 | architecture §5.1 |
| Placement by predicted first token and money, counting in-flight prefill and uncached tokens | v1 | 3 | measured reason: one 8K request ≈ 16 short ones |
| Overflow from self-hosted to third-party when the promise would break | v1 | 3 | allocation.md |
| Per-account isolation of upstream caches | v1 | 4 | launch gate |
| Parameter translation without copying the body | v1 | 3 | research-allocation.md §6 |
| Length routing: requests too long for self-hosted go to long-context channels | v1 | 3 | |
| Retry / failover before the first byte, with a retry budget | v1 | 3 | |
| Active health checks + passive (error rate) health; auto-disable and auto-recover channels | v1 | 3 | new-api auto-disables; we also recover |
| Circuit breaker per channel | v1 | 8 | |
| Per-channel concurrency and RPM/TPM caps (upstream quotas) | v1 | 3 | third-party plans have their own limits |
| Key pool per third-party channel: several upstream keys, rotation, cooldown on 429 | v1 | 3 | |
| Admission queue with deadline; 429 + `Retry-After` when it expires | v1 | 3 | SSE keep-alive comments while queued (Cloudflare 100 s) |
| **Fair queuing between keys and between IPs within a shared key** | v1 | 7 | the open-run key is shared; one heavy user must not starve the rest |
| Priority classes (owner keys > open-run key > flagged traffic) | v1.x | 7 | |
| Cancellation propagation on client disconnect | v1 | 1 | |
| Prefix-cache affinity (follows from uncached tokens; no margin to set) | v1 | 3b | D-36; measure hit rate and TTFT against plain P2C |
| Hedged requests (second channel after a delay, first answer wins) | later | 13 | costs money; third-party only under budget |

## C. Accounts, keys, quotas and billing

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| Accounts with balance; keys belong to accounts | v1 | 4 | |
| Keys stored as hashes; shown once; prefix visible for support | v1 | 4 | |
| Key settings: allowed models, expiry, RPM, TPM, concurrency, daily/monthly spend cap | v1 | 4 | |
| Model prices: input, cached input, output (incl. reasoning) per 1M tokens, versioned | v1 | 4 | official list prices (D-23) |
| Token estimation before the request (tokenizer per model family; byte fallback) | v1 | 4 | for reservations and TPM limits |
| Reserve → settle, idempotent by request id; disconnect billing | v1 | 4 | product.md §4 |
| Append-only ledger; balance as projection | v1 | 4 | |
| Three reservation strategies (row lock, Redis Lua, local lease) with benchmarks | v1 | 5 | the core learning |
| Usage rollups (per key / model / channel / hour) for fast queries | v1 | 6 | |
| Reconciliation: ledger vs balance; our counts vs upstream usage | v1 | 6 | |
| Budgets per third-party channel (hour / day / run) | v1 | 3 | hard stop |
| Low-balance and budget alerts | v1.x | 9 | |
| Payments, top-up, redemption codes, invoices | out | — | admin credits only (D-10) |

## D. Rate limiting

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| Per key: RPM, TPM (estimated, corrected after), concurrent streams | v1 | 4 | Redis (D-18) |
| Per client IP within a key; per subnet | v1 | 7 | shared open-run key |
| Global limits and per-model limits | v1 | 7 | protect self-hosted capacity |
| Limit headers (`x-ratelimit-*`, `retry-after`) | v1 | 4 | |
| Local fallback when Redis is unreachable (fail-closed for billing, fail-open with local limits for rate limits) | v1 | 8 | decided per limit type |

## E. Security

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| Separate listeners: public, admin, ops | v1 | 1 | |
| Admin auth: admin token + private network only; audit log of every admin action | v1 | 6 | |
| Upstream keys encrypted at rest (master key in the server environment) | v1 | 4 | D-27 |
| Strip client auth and hop-by-hop headers before forwarding | v1 | 1 | |
| Body size, header size, message count and `max_tokens` caps | v1 | 1 | |
| Cloudflare-only origin, `CF-Connecting-IP` trust, Authenticated Origin Pulls | v1.x | 11 | D-20 |
| Journal encryption at rest | v1 | 8 | |
| Key rotation without downtime (old and new valid during overlap) | v1.x | 6 | |

## F. Abuse detection

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| Signals, scoring, actions, reason codes (architecture §6) | v1 | 7 | observe mode first |
| Keyword / regex fast path | v1 | 7 | |
| Async content classifier on a small self-hosted model | later | 13 | |
| Block lists (IP, subnet, key), cooling periods | v1 | 7 | |
| Detector evaluation: every action is a metric and a journal field | v1 | 7 | |

## G. Caching

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| Prefix-cache awareness (cached-input pricing from upstream usage; affinity later) | v1 | 4 | vLLM prefix caching on |
| Exact-match response cache (identical request, temperature 0) | later | — | measure the hit rate on journal data before building |
| Semantic cache | out | — | |

## H. Observability

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| Prometheus metrics (architecture §8) | v1 | 9 | basic counters from phase 1 |
| Per-stage timings in every journal record (instead of OpenTelemetry, D-32) | v1 | 1 | controls.md §8 |
| Structured logs (`slog`), one line per request | v1 | 1 | |
| Request journal (architecture §9) | v1 | 8 | D-8, D-19 |
| Look up one request by id: timings, routing, guard, billing | v1 | 6 | admin API + CLI |
| Dashboards (Grafana) | v1 | 9 | |
| Alerting (error rate, latency SLO, budget, journal backlog, upstream down) to the owner | v1.x | 9 | |
| pprof on the ops listener | v1 | 1 | |

## I. Operations

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| Config: static file for infrastructure; database for keys, prices, channels; hot reload | v1 | 3–6 | |
| Database migrations | v1 | 4 | |
| Graceful shutdown and drain (finish streams, stop admitting) | v1 | 8 | |
| Zero-downtime restart on one server (socket handoff or two instances behind a local port switch) | v1.x | 11 | |
| Kill switches: third-party off, open-run key off, maintenance mode | v1 | 8 | |
| Single static binary + container image; systemd unit | v1.x | 11 | |
| Backups with restore checks | v1.x | 11 | D-27 |
| Horizontal scaling: stateless instances sharing PostgreSQL and Redis | later | 12 | after the first open run shows the need |

## J. Admin and self-service

| Feature | Priority | Phase | Notes |
|---|---|---|---|
| Admin API for everything in product.md §2.3 | v1 | 6 | |
| Admin CLI (`gatewayctl`) over the admin API | v1 | 6 | D-13 |
| Channel test: send a probe request to one channel and show timings | v1 | 6 | |
| Usage reports and CSV export | v1 | 6 | |
| Replay a journaled request against a chosen channel (debugging) | v1.x | 8 | |
| Self-service `/me` endpoints | v1 | 6 | |
| Web console | out (for now) | — | D-13 |

## K. Test and benchmark tooling (separate binaries in this repository)

| Tool | Priority | Phase | Notes |
|---|---|---|---|
| Mock upstream: configurable TTFT, tokens/s, errors, disconnects, queueing, usage fields | v1 | 0 | |
| Load generator: open-loop arrivals, length distributions, many keys/IPs, abusive clients | v1 | 2 | |
| Fault injection (latency, 5xx, dropped streams, slow clients) | v1 | 8 | chaos tests |
| Traffic replay from the journal (lengths and timing, not content) | v1.x | 12 | |
| new-api comparison harness | v1 | 10 | product.md §6 |
| Billing accuracy checker (expected vs charged under concurrency) | v1 | 5 | |
