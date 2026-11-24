# Walk-through: server (hop 1)

Code: `internal/server`. Decisions: D-41, P1-2, P1-4, P1-6.

## The problem

Bytes arrive from the network. Before anything else the gateway must decide whether to accept them
at all, and how much of its own memory they may use, without letting one client or one burst take the
process down.

## One request, in order (cheapest refusal first)

1. **Route**: only `POST /v1/chat/completions` and `GET /v1/models`; anything else is 404 or 405.
2. **Draining?** During shutdown new requests get 503.
3. **Open-request cap**: one shared counter; over the cap → 503. Provisional 10,000, set from E2.
4. **Id and client IP**: a time-ordered 128-bit id (48-bit millisecond time + 80 random bits). It is
   unique, so every write keyed by it is idempotent; it is time-ordered, so as a database key new
   rows land at the end of the index and sorting by id is sorting by time. The client's own id is
   echoed separately, never trusted. The client IP comes from `CF-Connecting-IP` only when the
   connection really comes from a Cloudflare address; otherwise anyone could forge it.
5. **Body**: read under three limits: size (derived from the context), time (30 s), and a **global
   memory budget** (256 MB for all bodies together).
6. Hand the request to the pipeline; when it ends, record it.

## Why a global memory budget, and why release at the first byte

Memory held = arrival rate × bytes per request × how long it is held (Little's law). The body is
needed only until the upstream accepted the request (a retry is possible until the first byte reaches
the client). Holding it for the whole stream instead would cost 100 × 200 KB × 60 s = 1.2 GB at 100
requests/s; releasing at the first byte costs about 10 MB. The per-request limit bounds one request;
only a shared budget bounds the sum, which is what decides whether the process survives.

## Shared counters without locks: compare-and-swap

Both caps are shared by all requests. The first version did "add, then undo if over", which briefly
pushed the counter over its limit, so requests that fit were refused (BUG-10). Now: read the value;
refuse if adding would exceed; otherwise swap in the new value only if nobody changed it meanwhile,
else retry. The counter never passes the limit, even for an instant.

## Shutdown without cutting what can finish

On SIGTERM: `/readyz` turns 503 (load balancers stop sending), the listener stops accepting, open
streams get 30 s to finish, then the rest are cancelled (which stops their upstream generation too).
A listener that dies by itself now stops the process, so systemd restarts it.

## Tested by

Real TCP connections: half-sent headers are cut, a slow body gets 408, oversized bodies 413 (by length
and while reading), caps under chaos (200 clients, chunked and abandoned uploads), a panic answers
500 for that request only, forged IP headers are ignored, shutdown with a finishing and a stuck
stream, HTTP corner cases (100-continue, both length headers, 431, HEAD/PUT).
