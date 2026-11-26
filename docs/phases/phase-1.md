# Phase 1 brief: pass-through proxy (modules M1 server, M2 protocol, M3 proxy, M15 basic telemetry)

Status: **built** (2026-11-24): steps 1.1–1.6 done, reviewed and hardened (bugs.md); owner walk-through next (walkthroughs/). Was: decisions in progress (2026-11-23). Decided: P1-1 (OpenAI error format), P1-2 (timeouts,
checked against other products in §7), P1-3 (provisional), P1-4, P1-6 (client id kept, gateway id is
the internal and idempotency key), P1-7, P1-8. P1-5 decided 2026-11-24 (D-42: SSE error event, then close). Full module design first: module-design.md.

## 1. Problem

Before the gateway can route, limit or bill, it must do the one thing every request needs:
take an OpenAI chat request, send it to an upstream, and stream the answer back **without adding
noticeable latency, without leaking resources, and without making the GPU work for clients who
left**. Everything later is a stage inserted into this path, so its shape and its contracts
(errors, timeouts, timing) are fixed here and are expensive to change later (master-plan §4.4).

One upstream only in this phase (the mock, or one vLLM). Routing comes in phase 3.

## 2. Ideas to understand

### 2.1 What one stream costs the gateway

A streaming request holds, for its whole life (seconds to minutes): one client connection, one
upstream connection (reused from a pool afterwards), one goroutine for the handler (Go's `net/http`
gives each request its own), a read buffer, and a write buffer. At 10,000 streams that is 10,000
goroutines (~8 KB stack each, growing) and the buffers: memory per stream, not CPU, sets the limit
(scorecard §1: < 100 KB per stream).

### 2.2 Server-Sent Events (SSE)

The upstream sends `data: {...}\n\n` events; the last is `data: [DONE]`. The gateway must
**flush after every event**; otherwise Go (and Cloudflare) buffer tokens and the client sees them in
bursts. The gateway reads events only to learn what it needs (first-token time, usage, finish reason)
and forwards the bytes unchanged.

### 2.3 Cancellation

When the client disconnects, Go cancels the request's `context`. The upstream request is made with
that context, so the upstream connection closes and vLLM aborts the sequence: the GPU stops working
for someone who left. Every goroutine the request starts must end with that context (no leaks).

### 2.4 Timeouts are per phase, not one number

A single "total timeout" either kills long agent answers or lets dead connections hang forever.
Each phase of a request gets its own limit (§6 P1-2).

### 2.5 What "added latency" means

`gateway TTFT − direct TTFT` for the same request, measured on the same machine. The gateway's
own work in phase 1: parse headers and the body fields it needs, open (or reuse) an upstream
connection, copy bytes. Target: p50 < 0.5 ms, p99 < 2 ms (scorecard §1). Per-stage timers
(controls.md §8) show where the time goes.

## 3. Design

### 3.1 Code layout (gateway module `github.com/Vist233/tracer`, repository root)

```
cmd/tracer/main.go        composition root: config → listeners → stages (design.md P6)
internal/config            static config (JSON file + flags), validated at start
internal/server            three listeners, timeouts, size limits, graceful shutdown
internal/protocol          request fields the gateway reads, SSE reader/writer, error format
internal/pipeline          RequestContext (ids, timestamps, facts), Stage interface, stage timers
internal/proxy             upstream transport, relay loop, cancellation, mid-stream errors
internal/telemetry         counters and histograms in memory, Prometheus text exposition by hand
```

### 3.2 Request path in this phase

```
accept → read headers (limits) → request id → read body (limit) → parse needed fields
→ [stages added later: auth, limits, billing, route] → proxy:
     open upstream (pooled) → wait for response headers → relay events, flush each
     → watch: first byte, usage, finish reason, client gone, idle gap
→ record: status, timings, tokens → metrics → (journal in phase 8)
```

### 3.3 Body handling: forward the client's bytes

The gateway decodes only the fields it needs (`model`, `stream`, `stream_options`, `max_tokens`,
`max_completion_tokens`, `messages` for token estimation later) and forwards the **original bytes**.
It rewrites the body only when it must (P1-7: forcing usage in streams). Re-encoding every request
would cost allocations and risk changing fields the gateway does not understand (tools, new
parameters).

### 3.4 Listeners

| Listener | Default | Serves |
|---|---|---|
| public | `:8080` | `/v1/chat/completions`, `/v1/models` |
| admin | `127.0.0.1:8081` | nothing yet (phase 6) |
| ops | `127.0.0.1:9090` | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/` |

## 4. Pitfalls

- `httputil.ReverseProxy` hides the stream; we need event boundaries, usage and first-byte time (A-2).
- Forgetting to flush: tokens arrive in bursts. Compressing SSE: same effect.
- Writing to a client that reads slowly: the write blocks the handler; a per-write deadline cuts it.
- Upstream keeps generating after the client left if the upstream request does not carry the
  client's context.
- Hop-by-hop headers (`Connection`, `Transfer-Encoding`, …) and the client's `Authorization` must not
  be forwarded; upstream credentials are added by the gateway.
- Once the first byte is sent, the HTTP status is fixed (200); later errors travel as an SSE event.
- `http.Transport` defaults allow only 2 idle connections per host: under load every request
  would open a new TCP connection.

## 5. Tests and standards for this phase (D-22)

| Check | How | Pass |
|---|---|---|
| Unit | SSE reader (event splitting across reads, long lines, `[DONE]`), field parser, error mapping | table tests pass, `-race` clean |
| Fuzz | SSE reader and field parser (`testing.F`) | no panic |
| End to end | gateway + mock (in-process fake and the `mockllm` binary): stream, non-stream, upstream error, upstream cut, stall, client cancel | expected status, bytes and metrics |
| Cancellation | client disconnects at random points; mock counts cancelled requests | 100% cancelled upstream |
| Leaks | 2,000 concurrent streams, then all closed (half by client disconnect) | goroutines back to baseline |
| Added latency (E1, first look) | `instant` mock profile, same request direct and through the gateway | p50 / p99 reported (target < 0.5 / 2 ms) |
| Memory per stream (E2, first look) | N slow streams open, heap and RSS ÷ N | reported (target < 100 KB) |
| Standards | `gofmt`, `go vet`, `go test -race ./...`; import graph check (design.md §5) | clean |

The full measurement with the load generator is phase 2; phase 1 reports first numbers.

## 6. Decisions for the owner

| # | Question | Options | Recommendation |
|---|---|---|---|
| P1-1 | **Error contract** | OpenAI error JSON `{"error":{"message","type","code","param"}}` with our stable codes; `x-request-id` on every response | **as stated**, codes below |
| P1-2 | **Timeouts** | per phase (table below) | **as in the table** |
| P1-3 | **Latency budget for phase 1** | added TTFT p50 < 0.5 ms, p99 < 2 ms at 1,000 concurrent streams | **as stated** |
| P1-4 | **Size limits** | body 8 MB (room for a few images later), headers 64 KB | **as stated** |
| P1-5 | **Errors after streaming started** | A: send an SSE `data: {"error":{...}}` event, then close · B: just close | **A**: clients and the journal see why; OpenAI does the same |
| P1-6 | **Request id** | A: gateway always generates one (random 128-bit, hex); a client-sent `x-request-id` is echoed as `x-client-request-id` · B: trust the client's id | **A**: ids are ledger keys later; never trust clients for them |
| P1-7 | **Force usage in streams** | A: if the client did not set `stream_options.include_usage`, the gateway sets it upstream and drops the usage event before the client · B: count tokens from the stream | **A**: exact usage for billing; B stays as the fallback when an upstream omits usage |
| P1-8 | **Upstream connection pool** | per upstream: up to 1,024 idle connections, 90 s idle timeout, HTTP/1.1 (vLLM) | **as stated** |

### P1-1 error codes (HTTP status → `code`)

| Status | `code` | When |
|---|---|---|
| 400 | `invalid_request` | bad JSON, missing `messages`, bad field types |
| 404 | `model_not_found` | unknown model alias (phase 3) |
| 413 | `request_too_large` | body over the limit |
| 401 / 402 / 429 | `invalid_api_key` / `insufficient_balance` / `rate_limited` | phases 4–7 |
| 502 | `upstream_error` | upstream unreachable, reset, or invalid response |
| 503 | `overloaded` | no capacity (phase 3); drain |
| 504 | `upstream_timeout` | an upstream phase timeout (P1-2) |
| upstream 4xx | passed through with the upstream's message, sanitized (no upstream URLs or keys) | e.g. context too long |

### P1-2 timeouts

| Phase | Limit | Why |
|---|---|---|
| client sends headers | 10 s | slowloris protection |
| client sends body | 30 s | large bodies on slow links |
| upstream connect | 3 s | private link; longer means down |
| upstream response headers | 15 s | vLLM answers headers fast; queueing shows up as time to first token |
| time to first token | 120 s | a 200K-token prefill on a 4090 takes tens of seconds |
| idle gap between events | 60 s | a stalled stream; under Cloudflare's 100 s idle limit |
| write to client (per write) | 30 s | slow or stuck reader |
| total, streaming | 30 min | long agent answers |
| total, non-streaming | 10 min | long answers; behind Cloudflare a non-streaming request that sends no byte for 100 s is cut anyway (known limitation, product.md §5) |
| graceful shutdown | 30 s drain | open streams finish, then cancel |

## 7. Timeouts compared with other products (2026-11-23)

| Product | Setting | Default |
|---|---|---|
| OpenAI Python SDK (client side) | total / connect | 600 s / 5 s |
| new-api | `STREAMING_TIMEOUT` (no data on a stream) / `RELAY_TIMEOUT` (whole request) | 300 s (older docs: 60 s) / 0 = unlimited |
| LiteLLM proxy | `request_timeout` | 6000 s; `timeout` and `stream_timeout` per model |
| This gateway (P1-2) | connect / first token / idle gap / stream total | 3 s / 120 s / 60 s / 30 min |

Others use one or two coarse limits; ours are per phase, which detects a dead upstream in seconds
(connect, headers, idle gap) while still allowing a long prefill (first token) and long agent answers
(total). The idle gap is under Cloudflare's 100 s, which new-api's 300 s default would exceed behind
Cloudflare. Sources: openai-python `_constants.py`; docs.newapi.pro environment variables;
docs.litellm.ai/docs/proxy/timeout.
