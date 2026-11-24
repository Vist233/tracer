# Step 1.6 plan: hops 9–10 (proxy), basic telemetry, the first gateway binary

Status: **built 2026-11-24**; decisions D-43 and D-44; results in §11. Builds on hops 1–2
(server, jsonscan, protocol). Wire contract (every header in and out): [../wire-contract.md](../wire-contract.md).

## 1. What this step must achieve

Turn the pieces into a working gateway: client → gateway → upstream → client, with every request
measured. After this step phase 1 is done and the owner's agents can use the gateway against the mock
(and later one vLLM).

## 2. First principles: the data in hops 9–10

| Flow | What happens here | Floor cost | Our rule |
|---|---|---|---|
| Bytes | request body out once; answer back event by event | one copy out, one copy back per event | body: at most one splice copy (`Apply`), none when unchanged; events: forwarded as received (`Raw`), never re-encoded |
| Compute (GPU) | the upstream generates tokens | the tokens the client still wants | the instant the client leaves or a limit fires, one cancel reaches the upstream and vLLM frees the sequence |
| Facts | first byte, first content, last byte, usage, finish reason, errors | one small record per request | read from each event by one structural scan (`ClassifyChunk`); written once into `RequestContext`; metrics and the log line are derived from it |

Per event the hot path is: split (85 ns) → classify (290 ns) → write → flush → reset one timer. No
allocation in the split, no extra goroutine per stream, no lock.

Touch count for one request: kernel copy in, scan, splice (0 or 1), send, then per event: read,
classify, write. Hops 3–8 (later phases) only read and write facts, never bytes.

## 3. One cancellation tree

Everything that can end a stream ends it the same way: by cancelling one context. The upstream request
carries that context, so cancelling it closes the upstream connection and vLLM aborts the sequence.

```
server baseCtx                         cancelled at the drain deadline (shutdown)
└── request ctx (net/http)             cancelled when the client disconnects
    └── upstream ctx (proxy)           WithTimeout(stream total 30 min / non-stream 10 min)
        │                              + cancel() called by:
        │                                  first-token timer (120 s, until the first content event)
        │                                  idle timer (60 s, reset on every event)
        │                                  a failed or timed-out write to the client (30 s per write)
        └── upstream HTTP request      context cancelled → connection closed → vLLM aborts
```

Why this shape: five different causes, one mechanism, one place to test. A test cancels at random
points and asserts the mock saw 100% of the upstream requests cancelled.

Timers: `time.AfterFunc(d, cancel)` registers an alarm with the Go runtime (a heap of timers shared by
the process, no goroutine waiting per stream). `Reset(d)` moves the alarm to d from now; it is called
on every event, so the idle alarm only rings after d of silence. When it rings, the runtime runs
`cancel` once; that is the only time any extra work happens.

## 4. Modules, what each hides, which principle it serves

| Package / file | Responsibility | Hides | Principle |
|---|---|---|---|
| `proxy/transport.go` | one `http.Transport` per upstream (P1-8), dial and header timeouts, compression off | connection pooling details | deep module: callers see `Do(req)` |
| `proxy/headers.go` | build upstream headers from a whitelist; build client response headers | header hygiene, what leaks where | information hiding; secure by default (whitelist) |
| `proxy/stage.go` | the proxy stage: build request, send, branch stream / non-stream, fill `Outcome` and marks | the request–response choreography | single responsibility per file; the stage is a knob (`retry` later) |
| `proxy/relay.go` | the event loop: read, classify, forward or drop, flush, timers, mid-stream errors | the loop, timers, write deadlines | functional core (classify) inside an imperative shell (I/O) |
| `proxy/nonstream.go` | buffer the response (bounded), classify, write once | buffering and size bound | same contract as the stream path |
| `proxy/usage.go` | usage from upstream, or the fallback estimate when absent | how usage is obtained | one place decides "exact or estimated" |
| `telemetry/metric.go`, `histogram.go` | counters, gauges, fixed-bucket histograms on atomics | metric storage | lock-free, 0 allocations per observation |
| `telemetry/expose.go` | Prometheus text format, written by hand | the exposition format | stdlib only (D-32) |
| `telemetry/requestlog.go` | one JSON line per request, bounded queue, one writer, daily files | file I/O off the request path | never block the hot path; drops are counted |
| `cmd/gateway/main.go` | read config, build modules, order stages, start, shut down | wiring | one composition root (P6) |

Dependency rules hold: `proxy` imports `reqctx`, `protocol`, `telemetry`, `clock` only; `telemetry`
is a leaf. `reqctx` gains `Req *protocol.Chat` and `Usage` facts.

## 5. One request, start to end (marks in brackets)

1. Hop 1 server: caps, id, IP, body [`Recv`, `BodyRead`].
2. Parse stage: `ParseChat` → `rc.Req` [`Parsed`].
3. Proxy stage: `Apply` (force usage on streams); upstream headers from the whitelist; send.
4. Connection obtained, reused or new [`UpConn`]; response headers arrive.
5. Upstream status ≠ 200: map the error (pass 4xx through, sanitized, in our format; 5xx → 502;
   timeout → 504), done.
6. Stream: write our response headers; loop over events:
   - first event [`UpFirst` = first byte]; first event with content [`UpContent`];
   - forward (`Raw`) unless it is the usage event the client did not ask for; flush;
   - first byte written to the client: release the body (no retry possible after it) [`ClFirst`];
     first content flushed [`ClContent`: client-view TTFT];
   - error event, cut, idle or first-token timeout: SSE error event, close (P1-5);
   - `[DONE]` [`UpLast`, `ClLast`].
7. Non-stream: buffer (bounded), classify, write once with `Content-Length`.
8. Usage: exact from the upstream, else estimated (§7); finalizers run; telemetry records the
   request; the log line is queued [`Done`].

TTFT = `ClContent − Recv` (first content the user sees). First byte times are kept for analysis
(their difference is how long the upstream spent before the first real token).

## 6. Timeouts in this hop

| Timer | Value | Applies to | Note |
|---|---|---|---|
| connect | 3 s | both | dial |
| response headers | 15 s | **stream only** | correction: vLLM sends a non-stream response's headers only when generation is finished, so this limit would kill every non-stream answer longer than 15 s; non-stream waits under the non-stream total instead |
| first content | 120 s | stream | long prefills |
| idle gap | 60 s | stream | under Cloudflare's 100 s |
| write to client | 30 s per write | both | slow or stuck readers |
| total | 30 min stream / 10 min non-stream | both | context deadline |

## 7. Usage rules

- The client asked for usage → forward the usage event. The gateway forced it (P1-7) → drop it. Dropping
  costs nothing (the event is already classified; it is one write fewer). It is dropped rather than
  passed through because clients that did not ask for usage may index `choices[0]` on every chunk and
  fail on the usage chunk, whose `choices` is empty.
- No usage arrived (client left, cut stream, upstream that omits it): estimate **in the client's
  favour**: prompt = ⌈body bytes ÷ 4⌉ (the low end), completion = number of events with content.
  Logged as `usage_source: estimated`. Reservations still use ÷ 3.8 (the high end): reserve high,
  settle low when unsure, settle exact when known. An exact recount through vLLM's `/tokenize` can
  replace estimates later (reconciliation, not on the request path).

## 8. Telemetry

**Metrics** (no per-key labels; label values are a small fixed set):
counters: requests by status class and error code; upstream requests by outcome; tokens by kind
(prompt, completion, cached) and source (exact, estimated); upstream connections new vs reused;
client-gone. Gauges: open requests, body bytes, open streams, goroutines. Histograms: TTFT, TPOT,
inter-event gap, gateway overhead, per-stage time, total duration.

**Buckets contain the service-promise edges** (TTFT 2 s, TPOT 33 ms). A histogram only knows how
many values fell under each edge; with an edge exactly at the promise, "share of requests that kept
the promise" is an exact count, not an interpolation.

**Per-key numbers** come from the request log (each line has the key), computed when needed; putting
keys into metric labels would create one time series per key per bucket.

**Request log**: one JSON line per request: time, id, client id, full client IP, model, stream,
status, error code, ending stage, upstream, tokens (prompt, completion, cached), usage source, finish
reason, TTFT, first byte, TPOT, total, overhead, stage times, bytes in and out. No prompt or answer
text (optional full-content recording is the journal's job, phase 8, off by default). Daily file
`requests-YYYY-MM-DD.jsonl`, gzip, 14 days (D-40).

## 9. Resolved questions (D-44)

1. **Non-stream keep-alive.** A non-stream answer sends nothing until it is complete; behind
   Cloudflare a request silent for 100 s is cut. JSON allows leading whitespace, so the gateway can
   send headers (status 200) and then one space every 20 s until the answer arrives; clients parse the
   JSON normally. Cost: once 200 is sent, a later upstream error can only be reported as an error JSON
   body with status 200. Proposal: start the keep-alive only after 30 s without an answer, so short
   requests keep exact status codes.
2. **Non-stream response size limit**: derived like the request limit, max context × 8 bytes (8 MB
   code default, 1.6 MB for our 200K deployment), over it → 502. `logprobs` can make responses larger
   than this; acceptable to reject until someone needs it?

## 10. Tests and numbers

- Component (in-process fake upstream): stream, non-stream, upstream 4xx pass-through and 5xx, cut,
  stall, each timer, usage forced and hidden, usage missing → estimated, error event mid-stream,
  write deadline with a reader that stops reading.
- Cancellation: client disconnects at random points → 100% upstream cancelled.
- Leaks: 2,000 concurrent streams, then all closed (half by client disconnect) → goroutines and body
  budget back to baseline.
- `make e2e`: real `gateway` and `mockllm` binaries, the same scenarios over TCP.
- Numbers: added TTFT p50/p99 vs direct (`instant` profile), memory per open stream, per-event gateway
  CPU; saved to `bench/step-1.6.txt`; `make full` at the end (all modules together).
- Telemetry: exposition golden file; concurrent observations under `-race`; the request log contains
  no message text; a full queue drops and counts instead of blocking.

## 11. Results (2026-11-24)

| Check | Result |
|---|---|
| proxy component tests (fake upstream) | 16 pass under `-race`, 3 runs |
| whole gateway (`cmd/gateway` tests) | end to end, metrics, request log (no message text), models: pass |
| client disconnects cancel upstream | 40/40 (fake), 30/30 (real mockllm process) |
| 2,000 concurrent streams, half abandoned | peak 2,000 open; goroutines, body budget, open streams back to baseline |
| added time to first byte vs direct | p50 41 µs, p99 50 µs (budget 0.5 / 2 ms) |
| memory per open stream (`make e2e`, 500 streams) | 63 KB heap, 4 goroutines (all net/http) |
| graceful shutdown (SIGTERM with an open stream) | stream finishes, new connections refused, exit 0 |
| defects found | BUG-1, BUG-2, BUG-3, BUG-8 (docs/bugs.md) |

Deployment note: a burst of thousands of new connections in the same instant overflows the OS accept
queue (`kern.ipc.somaxconn` = 128 on macOS; `net.core.somaxconn` defaults to 4096 on current Linux).
Check it on the server before load tests (phase 2) and the deployment (step 4.4).
