# Walk-through: telemetry and observe (hop 12, basic form)

Code: `internal/telemetry`, `internal/observe`. Decisions: D-40, D-43.

## The problem

Every claim about the gateway needs a number, and every request needs a record, but recording must
never slow a request down or block it on a disk.

## Metrics: atomics, fixed buckets

Counters and histograms are plain atomic numbers: recording one value takes 3.5 ns and allocates
nothing. A histogram counts values into fixed ranges ("buckets"). Two bucket edges sit exactly on the
service promise, TTFT 2 s and TPOT 33 ms, so "how many requests kept the promise" is an exact count
(the raw material of goodput) instead of an estimate between two edges.

No metric is labelled per API key: with thousands of keys that would create millions of series and
overwhelm Prometheus. Per-key numbers come from the request log, computed when needed.

`/metrics` on the private ops listener shows: requests by status and error code, tokens (exact vs
estimated), TTFT, TTFB, TPOT, gateway overhead, time per stage, open requests and streams, body
memory, heap, goroutines, connection reuse, keep-alive use, request-log drops.

## The request log: one line per request, never in the way

One JSON line per request: id, client id, full client IP, model, status, tokens, timings, bytes; never
any message text. Writing only puts the line in a queue; one background writer appends to a daily file,
compresses finished days and deletes files older than 14 days. If the queue is full the line is dropped
and counted rather than making the request wait.

Two defects were found and fixed here: a restart on the same day could have overwritten a day's log
(BUG-8), and a request finishing after the log closed could crash shutdown (BUG-9).

## observe: one place decides what is recorded

When a request ends, `observe` turns its record into the metric updates and the log line. Because
both come from the same record in the same function, the metrics and the log cannot disagree, and the
journal (phase 8) will be derived the same way.
