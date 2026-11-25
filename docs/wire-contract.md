# Wire contract

Everything the gateway receives and sends on the wire, in one place: what clients may send, what the
gateway publishes to clients, what it sends to upstreams and what it reads back. A header not listed
here is not forwarded (whitelist, D-43). Kept current with the code; useful for visualizing the
system and for reviewing what could leak where.

## 1. Client → gateway (public listener)

| Item | Read by the gateway | Forwarded upstream |
|---|---|---|
| `POST /v1/chat/completions`, `GET /v1/models` | server routing | the path, on the upstream base URL |
| body (JSON) | `protocol.ParseChat`: model, stream, stream_options, max_tokens / max_completion_tokens, n, message structure | yes, unchanged or with spliced edits (model alias, include_usage) |
| `Authorization: Bearer <client key>` | auth (phase 4) | **never** |
| `x-request-id` | kept as the client id if short printable ASCII | no (the gateway's own id is sent) |
| `CF-Connecting-IP` | client IP, only from trusted proxy ranges | **never** |
| `Content-Type`, `Content-Length`, `Transfer-Encoding` | body reading | no (set by the gateway) |
| cookies, `User-Agent`, any other header | no | **never** |

## 2. Gateway → client (published)

| Header / item | When | Value |
|---|---|---|
| `x-request-id` | every response | the gateway's time-ordered 128-bit id |
| `x-client-request-id` | when the client sent a usable id | echo |
| `Content-Type` | success | `text/event-stream` (stream), `application/json` (non-stream, errors) |
| `Cache-Control: no-cache` | stream | prevents intermediaries from buffering |
| `Retry-After` | 503 overloaded / draining (429 later) | seconds |
| `Allow` | 405 | the allowed method |
| `Connection: close` | 413, 408, draining | stop reading a body that will not be used |
| error body | before the first byte | `{"error":{"message","type","param","code"}}` (P1-1) |
| SSE error event | after the first byte | `data: {"error":{...}}`, then close, no `[DONE]` (P1-5); upstream text sanitized (BUG-14) |
| keep-alive | no answer after 30 s | status 200, then every 20 s: one space (non-stream JSON) or `: keep-alive` SSE comment (stream) (D-44, BUG-11) |
| usage event | only if the client asked (`stream_options.include_usage`) | forwarded as received; a usage-only event the gateway forced is dropped, usage riding on a content event is forwarded (BUG-12) |

## 3. Gateway → upstream

| Header | Value |
|---|---|
| `Content-Type` | `application/json` |
| `Content-Length` | exact body length |
| `Accept` | `text/event-stream` (stream) or `application/json` |
| `Accept-Encoding` | `identity` (no compression: events must pass one by one) |
| `Authorization` | `Bearer <upstream key>` when the upstream has one (from the environment, never logged) |
| `X-Request-Id` | the gateway's id, so upstream logs join ours |
| `User-Agent` | `llm-gateway` |

Not sent: the client's key, IP, cookies, client id, or any header not in this table.

## 4. Upstream → gateway (read)

| Item | Used for |
|---|---|
| status, `Content-Type` | error mapping before the first byte |
| SSE events | forwarded as received; classified for usage, finish reason, content, errors |
| non-stream body | classified the same way; forwarded as received |
| error bodies, error events, 200 error objects, non-stream replies to stream requests | message passed to the client sanitized (no upstream URL, host or key), in our format |
| other response headers | not forwarded |

## 5. Placement errors (step 3.1)

| Situation | Client gets |
|---|---|
| unknown model | 404 `model_not_found` (before 3.1 any name was passed on) |
| every place is resting, or the last one said "later" | 503 `overloaded` with `Retry-After`; the provider's limit is not the client's, so no 429 |
| our key, balance or model mapping at a provider is wrong | 502 `upstream_error`, no details |
| a parameter the only channel is known to ignore | 400, naming the one to use |
| the request itself is wrong at the provider | the provider's 400 / 422, sanitized |
