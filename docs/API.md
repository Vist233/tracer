# Tracer API

Tracer speaks the OpenAI Chat Completions API on its public listener, so any OpenAI client works by changing
the base URL and the key. The owner manages users, money, keys and prices through an admin API on loopback.

- [Public API](#public-api): `POST /v1/chat/completions`, `GET /v1/models`
- [Errors](#errors)
- [Billing](#billing)
- [Admin API](#admin-api): users, accounts, money, keys, prices, usage, channels, audit
- [Ops endpoints](#ops-endpoints)

## Public API

Base URL: `https://your-host/v1` (the public listener, `:8080` by default, usually behind TLS).

### Authentication

```
Authorization: Bearer sk-...
```

The key is checked before the request body is read; a wrong or revoked key gets `401 invalid_api_key`. A gateway
started without a database has no keys and listens on loopback only.

### Use it from a client

```bash
curl -N https://your-host/v1/chat/completions \
  -H "Authorization: Bearer $TRACER_KEY" \
  -d '{"model":"deepseek-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

```python
from openai import OpenAI
client = OpenAI(base_url="https://your-host/v1", api_key="sk-...")
for chunk in client.chat.completions.create(model="deepseek-flash", stream=True,
        messages=[{"role": "user", "content": "hi"}]):
    print(chunk.choices[0].delta.content or "", end="")
```

```js
import OpenAI from "openai";
const client = new OpenAI({ baseURL: "https://your-host/v1", apiKey: process.env.TRACER_KEY });
const r = await client.chat.completions.create({ model: "deepseek-flash", messages: [{ role: "user", content: "hi" }] });
console.log(r.choices[0].message.content);
```

Agent tools (OpenCode, Claude-style CLIs, LangChain, LiteLLM clients) work the same way: an "OpenAI-compatible"
provider with this base URL, the Tracer key and a model name from `GET /v1/models`.

### `POST /v1/chat/completions`

An OpenAI chat completion request, streaming (`"stream": true`, server-sent events) or not. The gateway reads
only what it needs and checks it:

| Field | Rule |
|---|---|
| `model` | required; a public model name the key may use (`GET /v1/models`), else `404 model_not_found` |
| `messages` | required, non-empty; each has a known `role` (system, developer, user, assistant, tool, function) and string, array or null `content` |
| `stream` | boolean |
| `stream_options.include_usage` | when true, the last event carries `usage` (the gateway always gets usage from the provider for billing) |
| `max_tokens` / `max_completion_tokens` | positive; equal if both are given; may be lowered to what the account can pay for |
| `n` | absent or 1 |
| `logprobs` | refused on non-streaming requests |
| `prompt_cache_key` | optional; names the conversation (see [Conversations and caching](#conversations-and-caching)) |

Every other field (`tools`, `temperature`, `reasoning_effort`, `response_format`, ...) is passed to the provider
as written, translated by the channel's profile where providers spell it differently; a field a provider cannot
honour is refused with `400` instead of being dropped silently. A field the gateway reads but spelled with other
letter case (`Model`, `max_Tokens`) is refused, so the gateway and the provider never disagree about the request.

Request headers the gateway uses: `Authorization`; `x-request-id` (yours, echoed back); `X-Session-Id` or
`X-Opencode-Session` (conversation name). Other headers stay at the gateway, except those a channel profile names
(`forward_headers`). Some providers need a conversation id (OpenCode Go's `x-opencode-session`): the gateway sets
it from the conversation ([below](#conversations-and-caching)), so no client has to send it.

Answers are relayed from the provider as they are: the provider is a trust boundary
([DEPLOY.md, security model](../DEPLOY.md#15-security-model)).

Response headers: `x-request-id` (the gateway's id for the request: quote it when reporting a problem),
`x-client-request-id` (yours), `Retry-After` on `429` and `503`.

Streaming: events arrive as the provider sends them. While a provider is still reading a long prompt, the gateway
sends SSE comment lines (`: keep-alive`) so proxies do not cut the connection; clients ignore them. A non-streaming
answer gets leading spaces for the same reason (valid JSON). If the provider
fails after the stream started, the last event is an error object and the stream ends.

Failover: when a provider refuses (rate limit, plan limit, outage, timeout) **before the first byte**, the gateway
tries the next provider of the model; the client sees one answer. When every provider of the model is resting and
the earliest is free again within a few seconds, the request waits its turn in a fair queue instead of failing.

### Conversations and caching

Providers cache the start of a conversation; the next turn costs less (cached input) and starts sooner, but only
on the provider that saw the earlier turns. With `-route affinity` the gateway keeps each conversation on one
provider. It names the conversation by, in order:

1. `prompt_cache_key` in the body;
2. the `X-Session-Id` or `X-Opencode-Session` header;
3. the conversation's opening (the messages up to the first user message), which every later turn repeats.

The same name, hashed with your account, is the conversation id the gateway sends to providers that ask for one
(OpenCode Go's `x-opencode-session`), whatever routing policy is set. Sending a stable `prompt_cache_key` per
conversation is the most reliable. If a conversation must move (its
provider is resting), the cache it loses is not billed to you ([Billing](#billing)).

### `GET /v1/models`

The models this key may use:

```json
{"object":"list","data":[{"id":"deepseek-flash","object":"model","created":1764288000,"owned_by":"tracer"}]}
```

## Errors

OpenAI format; `code` values are stable:

```json
{"error":{"message":"the balance does not cover this request's worst case (1200 micro-dollars); add money or lower max_tokens","type":"insufficient_quota","param":"max_tokens","code":"insufficient_balance"}}
```

| Status | `code` | Meaning | What to do |
|---|---|---|---|
| 400 | `invalid_request` | the body breaks a rule above, or a provider cannot take a field | fix the request |
| 401 | `invalid_api_key` | missing, wrong, revoked or expired key | check the key |
| 402 | `insufficient_balance` | the account cannot pay the request's worst case | add money, or lower `max_tokens` |
| 404 | `model_not_found`, `not_found` | unknown model (or not granted to this key), unknown path | see `GET /v1/models` |
| 405 | `method_not_allowed` | wrong HTTP method | |
| 408 | `request_timeout` | the body did not arrive in time | |
| 413 | `request_too_large` | body or context beyond the limit; the connection is closed, so a client still writing may see a reset instead | shorten the prompt |
| 429 | `rate_limited` | this key's requests, tokens per minute or concurrency limit | retry after `Retry-After` |
| 500 | `internal_error` | a gateway bug (quote `x-request-id`) | |
| 502 | `upstream_error` | every provider failed | retry later |
| 503 | `overloaded` | no provider can take it now, the gateway is out of CPU, or money is held by another gateway for a moment | retry after `Retry-After` |
| 504 | `upstream_timeout` | the provider sent nothing in time | retry |

## Billing

Each model has a price per million tokens for input, cached input and output (`tracerctl price add`). A request
reserves its worst case from the account before it is sent and is charged what it really used when it ends:

```
cost = (input − billed_cached) × input_price + billed_cached × cached_price + output × output_price   (rounded up, µ$)
```

`billed_cached` is what the provider reported as cached, plus the cache the gateway lost: when a conversation's
turn is served by another provider than its previous turn (within 30 minutes), the previous turn's prompt is
billed as cached. A miss on the same provider is the provider's and is billed as reported. A model without a
price is free. The balance can never be overspent, even with several gateways.

## Admin API

Listener: `127.0.0.1:8081` (loopback only). Every call: `Authorization: Bearer $TRACER_ADMIN_TOKEN`. Bodies are
JSON; unknown fields are refused. Money is in micro-dollars (`1000000` = $1). Every write is recorded in the audit
log. `tracerctl` wraps every call (`tracerctl -h`).

### Users

`POST /admin/users` registers a user in one transaction: account, opening balance and key.

```json
{"name":"alice","credit_micro_usd":5000000,"key_name":"laptop",
 "limits":{"rpm":60,"tpm":100000,"concurrency":5,"models":{"deepseek-flash":{"rpm":30}}},
 "models":["deepseek-flash"],"channels":[],"expires_at":"2027-01-01T00:00:00Z"}
```

Only `name` is required; without `limits` only the money limits the key. Answer (`201`), the key shown once:

```json
{"account_id":1,"key_id":1,"balance_micro_usd":5000000,"prefix":"sk-Ab3dE","key":"sk-Ab3dE...","note":"shown once; only its hash is stored"}
```

`tracerctl user add alice -credit 5000000 [-rpm N] [-tpm N] [-concurrency N] [-models a,b] [-channels c] [-key-name NAME] [-expires RFC3339] [-owner]`

### Accounts and money

| Call | Body / query | Does |
|---|---|---|
| `POST /admin/accounts` | `{"name":"bob","owner":false}` | an account with no money |
| `GET /admin/accounts` | | every account: balance, held, frozen |
| `POST /admin/accounts/{id}/credit` | `{"amount_micro_usd":5000000,"note":"top up","id":"c1"}` | adds money; the same `id` again changes nothing (safe retry) |
| `POST /admin/accounts/{id}/debit` | same | takes money back, at most what is free |
| `GET /admin/accounts/{id}/entries` | `?limit=100&before=ID` | the ledger, newest first |
| `GET /admin/usage` | `?account=ID&since=RFC3339` | charges per model |

### Keys

| Call | Body / query | Does |
|---|---|---|
| `POST /admin/keys` | `{"account_id":1,"name":"ci","models":[],"channels":[],"limits":{"rpm":60},"expires_at":null}` | another key for an account; shown once |
| `GET /admin/keys` | `?account_id=ID` | keys (prefix only, never the key) |
| `POST /admin/keys/{id}/revoke` | | stops the key within one key reload (`timeouts.key_reload`, 5 s) |

`limits`: `rpm`, `tpm`, `concurrency` (0 or absent: no limit) and `models` (the same per model, on top). A typo
(`"rmp"`) is refused, never read as "no limit". `models`: the public models the key may use (empty: all).
`channels`: plan channels (`"access":"granted"` in the config) the key may use.

### Prices, channels, audit

| Call | Body / query | Does |
|---|---|---|
| `POST /admin/prices` | `{"model":"deepseek-flash","input":280000,"cached":28000,"output":1100000,"max_output":8192}` | a price from now on, per million tokens |
| `GET /admin/prices` | | current prices |
| `GET /admin/channels` | | each channel: models, requests in flight, resting until when and why (`rest_reason`: auth, money, rate, plan, overload, cut, config) |
| `GET /admin/audit` | `?limit=100` | recorded changes, newest first |

## Ops endpoints

Listener: `127.0.0.1:9090` (loopback only).

| Path | |
|---|---|
| `GET /healthz` | the process is up |
| `GET /readyz` | ready to serve; `503` while draining (shutdown), so a load balancer stops sending |
| `GET /metrics` | Prometheus text: requests, tokens, cache hit rate per channel, overhead, queue, money loop, journal |
| `/debug/pprof/` | Go profiling |

See [DEPLOY.md](../DEPLOY.md) for running it and the metrics to alert on.
