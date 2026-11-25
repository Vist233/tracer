# Product design

Status: proposal (2026-11-22). Items marked **[owner]** wait for the owner's decision (also listed
in `decisions.md`).

## 1. What it is

A self-hosted, high-performance LLM relay for the owner's own use, deployed under the owner's domain.
One OpenAI-compatible entry point in front of self-hosted models and third-party APIs, with keys,
quotas, per-token billing, load-aware routing, abuse detection and a full request journal.
Measured head-to-head against new-api, the most popular open-source relay.

What it is not: a payment system (credits are added by the admin, no top-up or redemption codes),
a model host, or a UI-first product.

## 2. Surfaces

Four surfaces, split by who calls them and how exposed they are.

```
llm.<domain>      ──► data plane     (public)    clients and agents
llm.<domain>/me   ──► self-service   (public)    a key holder checks its own usage
admin.<domain>    ──► admin API      (private)   the owner: keys, prices, channels, ledger
internal only     ──► ops            (private)   health, metrics, pprof
```

### 2.1 Data plane (public)

| Endpoint | Purpose |
|---|---|
| `POST /v1/chat/completions` | main path; streaming and non-streaming; tools; reasoning |
| `GET /v1/models` | models this key may use |
| `POST /v1/messages` | Anthropic-compatible; later (D-12) |
| `POST /v1/embeddings` | later, if needed |

- Auth: `Authorization: Bearer sk-...` (gateway keys only; upstream keys never leave the server).
- Errors in the OpenAI format; every response carries `x-request-id`.
- Limits reported in headers: `x-ratelimit-remaining-requests`, `x-ratelimit-remaining-tokens`,
  `retry-after` on 429; balance problems return 402.
- Model names are public aliases (`qwen3.6`, ...); the alias maps to one or more channels (§3).
- **Parameter normalization**: clients ask for thinking in different ways (`reasoning_effort`,
  Anthropic-style `thinking: {type}`); self-hosted Qwen on vLLM only understands
  `chat_template_kwargs.enable_thinking`. The gateway translates per channel, so every client can turn
  thinking on and off on every model (found while testing sakuracode against vLLM, 2026-11-22).

### 2.2 Self-service (public, same key)

`GET /me/balance`, `GET /me/usage?from=&to=&group_by=model|day`, `GET /me/requests?limit=`
(the key's own recent requests, metadata only).

### 2.3 Admin API (private)

Reachable only from the owner's network (separate listener, IP allowlist or VPN) plus an admin token.

| Resource | Operations |
|---|---|
| accounts | create, credit/debit (with reason), freeze, list |
| keys | create (shown once), revoke, rotate, limits (RPM, TPM, concurrency, models, expiry, spend cap) |
| models & prices | aliases; input / output / cached-input price per 1M tokens, versioned with an effective time |
| channels | upstreams: kind (self-hosted / third-party), base URL, secret reference, model mapping, weight, order, prices, who may use it, enable/disable |
| routing | per alias: the order of places; no thresholds (allocation.md §6) |
| usage & ledger | queries by account, key, model, channel, time; reconciliation reports |
| journal | search requests by id, key, IP, guard action, time |
| guard | thresholds, block lists, observe / enforce mode |
| system | kill switches (third-party off, shared key off), config reload, drain |

UI: none at first; an admin CLI over the admin API (D-13).

### 2.4 Ops (private)

`/healthz`, `/readyz` (upstreams and database reachable), `/metrics`, `/debug/pprof`.

## 3. Domain model

```
Account ─1:n─► Key ─1:n─► Request ─1:n─► LedgerEntry
                              │
Model alias ─1:n─► Price (versioned)
     └──1:n─► Route ─► Channel (self-hosted vLLM ×3, third-party A/B)
```

- **Account** holds the balance; **Key** carries limits and allowed models.
- **Ledger** is append-only; the balance is a projection of it, never edited directly.
- **Price** versions mean a request is always billed at the price valid when it started.
- **Channel** secrets are references to the server's secret store, not values in the database.

## 4. Billing

### 4.1 Flow

1. **Reserve** on admission: `estimated_input × in_price + max_tokens × out_price`. Rejected with
   402 if the balance (minus open reservations) is too low.
2. **Stream**: output is bounded by `max_tokens`, so the reservation always covers the final cost.
   Requests without `max_tokens` get a default cap.
3. **Settle** at the end with real usage (from the upstream `usage`, or counted from the stream):
   charge the actual cost, release the rest. Client disconnects are billed for tokens produced.
4. **Idempotent**: the request id is the ledger key; a retry or a crash-replay cannot charge twice.
5. **Reconcile** periodically: ledger sum = balance; our token counts vs upstream bills per channel.

### 4.2 The hot-account problem (core learning)

One key with hundreds of concurrent requests means hundreds of writers on one balance. Three
implementations, built and benchmarked against each other:

| Approach | How | Expected trade-off |
|---|---|---|
| Database row lock | `UPDATE ... SET balance = balance - x WHERE id = ? AND balance >= x` in PostgreSQL | simplest, strongly consistent; contention caps throughput |
| Redis Lua | atomic check-and-reserve script; ledger written asynchronously to PostgreSQL | fast; consistency between Redis and the ledger must be designed |
| Local lease | each gateway instance takes a block of credit (a lease) and spends it in memory; refills in batches | fastest, scales across instances; unused leases return; small bounded overspend window |

Measured: reservations per second, p99 reservation latency, and billing error (charged vs exact) under
load, with one hot key and with many cold keys.

## 5. Deployment under the owner's domain

```
Internet ── llm.<domain> ──► Cloudflare (proxied DNS) ──► gateway server (Go, single binary)
                                                       ├── PostgreSQL (accounts, keys, prices, ledger)
                                                       ├── Redis (limits, reservations)
                                                       ├── journal disk (encrypted, outside repos)
                                                       └── private link ──► GPU server: vLLM ×3
                                                                      └──► third-party APIs
```

Decided: Cloudflare in front (D-14); the gateway on its own server, separate from the GPU server,
over a private link such as WireGuard/Tailscale (D-15).

What Cloudflare means for the gateway:

- **Mode (D-20)**: Cloudflare proxies DNS to the gateway's origin port. No long-running `cloudflared`
  on the server (temporary use only). The origin firewall accepts the gateway port only from
  Cloudflare's IP ranges, and Authenticated Origin Pulls (Cloudflare's client certificate) proves a
  request really came through Cloudflare.
- **Client IP**: every request arrives from Cloudflare. The guard and the journal must use
  `CF-Connecting-IP`, and trust it only from Cloudflare's IP ranges; otherwise
  every client looks the same and per-IP detection fails.
- **Timeouts**: Cloudflare closes a proxied request when the origin sends nothing for about 100 s.
  Streaming responses keep bytes flowing, so they are fine; non-streaming requests with long outputs
  can hit it. The gateway sends SSE keep-alive comments while a request waits in the queue.
- **Buffering**: `text/event-stream` responses must not be buffered or compressed on the way; the
  gateway sets `Cache-Control: no-cache` and avoids content encoding on streams.
- **Free extras**: DDoS protection and WAF/rate-limit rules at the edge, useful for the open run,
  as a first line before the gateway's own guard.
- **Measurement**: gateway benchmarks (and the new-api comparison) run against the origin directly,
  so Cloudflare's latency does not hide the gateway's.
- Subdomains: `llm.<domain>` (D-16); `api.<domain>` stays for the owner's other APIs.

## 6. Comparison with new-api

| Area | new-api | Ours |
|---|---|---|
| Channels, keys, quotas, model pricing | yes | yes |
| Payments, top-up, redemption codes | yes | no (admin credits) |
| Web UI | full | admin CLI first (D-13) |
| Load-aware routing from upstream metrics | no (weights/priorities) | yes (§5 of architecture) |
| Abuse detection | basic | scoring guard (architecture §6) |
| Full request journal with detection data | partial logs | yes (architecture §9) |
| Published performance numbers | no | yes: the comparison below |

Comparison method: same machine, same mock upstream (fixed TTFT and token rate), same load profile.
Metrics: added p99 latency (gateway vs direct), maximum concurrent streams, memory per stream, CPU per
1,000 req/s, billing accuracy under concurrency. Both run with default production settings; configs and
raw results are kept for reproduction.

## 7. Division of labour (owner decision D-37, 2026-11-23)

- **AI**: writes all code (core path included), tests, tools, briefs and explanations.
- **Owner**: makes the core decisions (design.md §6) and approves each module once it can explain it.
