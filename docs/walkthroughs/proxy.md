# Walk-through: proxy (hops 9–10)

Plain-language explanation for the owner's two-minute version. Code: `internal/proxy`,
`internal/observe`, `cmd/gateway`. Plan: phases/step-1.6-proxy.md. Decisions: D-43, D-44.

## The path of one streaming request

```
client ──► server (hop 1) ──► parse (hop 2) ──► proxy ──► upstream (vLLM / mock)
                                                  │
client ◄── event, flush ◄── classify ◄── read ◄───┘   (repeated for every token)
```

1. **Send** (hop 9): the body is sent as received, or with one splice if usage must be forced. Headers
   come from a fixed list (whitelist): the client's key, IP and cookies are never sent; our own request
   id is, so upstream logs join ours. The connection comes from a per-upstream pool (reused 4 times out
   of 5 in the test, which is the point of the pool).
2. **Relay** (hop 10): for every event: split it off the stream (85 ns), classify it (290 ns), forward
   its exact bytes, flush. The usage event the gateway forced is dropped instead of forwarded.
3. **Finish**: record usage (exact, or estimated in the client's favour if the upstream sent none),
   release everything, write metrics and one log line.

## One switch stops everything

Five different things can end a stream: the client leaves, the server shuts down, the total time runs
out, the upstream goes silent, or the client stops reading. All five do the same thing: cancel one
context. The upstream request is tied to that context, so cancelling it closes the upstream connection
and vLLM stops generating. One mechanism, tested once: 100% of disconnects reached the upstream (40 of
40 against a fake, 30 of 30 against the real mock binary).

## Timers without goroutines

Each stream has one timer that moves through three phases: "response headers within 15 s" (streams
only), then "first content within 120 s", then "no silence longer than 60 s". The timer is an entry in
the Go runtime's timer table; nothing waits on it. Every event moves its deadline forward (`Reset`).
Only if it is ever reached does it run, once, and cancel the context with the phase's reason.

## Non-stream answers that take long

A non-stream answer sends nothing until it is complete; Cloudflare cuts a connection that is silent
for 100 s. After 30 s without an answer, the gateway sends status 200 and then a space every 20 s.
JSON allows leading spaces, so clients parse the answer normally. Short answers never see this and
keep exact error codes; for long ones a late error arrives as an error JSON with status 200 (counted).

## What it costs

- Added time to first byte vs going direct: 41 µs (p50), 50 µs (p99). Budget: 500 µs / 2 ms.
- Memory per open stream: 63 KB of heap (target < 100 KB); 4 goroutines, all from Go's HTTP library
  (two per connection on each side), none added by the gateway.
- 2,000 streams open at once, half abandoned mid-stream: afterwards nothing is left (goroutines,
  memory budget, open-stream count all back to baseline).

## Defects found while building (docs/bugs.md)

BUG-1 (a race: the keep-alive timer could fire before it was stored), BUG-2 (a client that stopped
reading was recorded as "gone"), BUG-3 (the header timeout would have killed long non-stream answers),
BUG-8 (a restart could overwrite a day of the request log). Each has a test that now guards it.
