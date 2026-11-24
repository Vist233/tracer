# Bug and race log

Every defect found while building, how it was found, the root cause, the fix, and the test that now
guards it. Concurrency defects first. Kept for learning and for the interview story ("how do you
know it is correct?").

## Concurrency

### BUG-1 · Keep-alive timer read before it was assigned (data race) · step 1.6

- **Found by**: `go test -race` on `TestNonStreamKeepAlive`.
- **Where**: `internal/proxy/nonstream.go`.
- **What happened**: the handler did `ka.timer = time.AfterFunc(after, ka.fire)`. `AfterFunc` starts
  the timer immediately; its callback `fire` runs on another goroutine and calls `ka.timer.Reset`.
  The write of `ka.timer` (handler goroutine) and the read inside `fire` (timer goroutine) had no
  ordering between them. With a short delay, `fire` could run before the assignment finished and
  see a nil or half-written field.
- **Fix**: take the keep-alive mutex around the assignment. `fire` takes the same mutex first, so it
  cannot run until `ka.timer` is set; the mutex gives the happens-before edge the race detector
  asked for.
- **Guard**: `TestNonStreamKeepAlive`, `TestNonStreamKeepAliveThenError` under `-race`, run 3×.

### BUG-2 · A client that stopped reading was recorded as "client gone" · step 1.6

- **Found by**: `TestSlowClientIsCutAndUpstreamCancelled` (outcome `client_gone`, expected
  `client_timeout`).
- **Where**: `internal/proxy/relay.go`, the error handling after the relay loop.
- **What happened**: two goroutines react to the same event. The relay's write hits its 30 s
  deadline and returns `client_timeout`; at the same time `net/http` notices the broken connection
  and cancels the request context. The code checked "is the client context cancelled?" first, so
  the more precise cause was lost. The upstream was cancelled correctly either way; only the record
  was wrong, but records feed billing and abuse signals.
- **Fix**: check the specific cause (`client_timeout` from our own write) before the generic one
  (context cancelled).
- **Guard**: `TestSlowClientIsCutAndUpstreamCancelled`.

### Avoided in review · Unlocked map read during metric exposition · step 1.6

- **Where**: first draft of `internal/telemetry/expose.go`.
- **What**: to print histogram labels, the draft iterated the family's map without its lock while
  request goroutines could add new label sets: a map read concurrent with a write, which crashes Go
  programs.
- **Fix before any test**: each series stores its label values when created; exposition reads only
  the series list, copied under the read lock.
- **Guard**: `TestConcurrentObserve` (exposition while 8 goroutines observe) under `-race`.

### Known, accepted · Phase change racing the phase timer · step 1.6

- **Where**: `internal/proxy/stage.go`, `phaseTimer`.
- **What**: if the timer fires at the same instant the relay moves from "first content" to "idle",
  the cancel may be labelled with the previous phase's cause. The phase is an atomic, so there is no
  data race; the request is still cancelled; only the timeout message could name the neighbouring
  phase. Accepted: it requires the two to coincide within nanoseconds.

### BUG-8 · Request log could overwrite a day's compressed file after a restart · step 1.6

- **Found by**: `TestEndToEnd` (after shutdown, today's log was already `.gz`).
- **Where**: `internal/telemetry/requestlog.go`.
- **What happened**: closing the log (shutdown) compressed the current day's file. After a restart
  on the same day, a new plain file for that day was started; at the next rotation it would be
  compressed to the same `.gz` name with truncate, overwriting the morning's lines. Not a data race,
  but a lifecycle bug across restarts: exactly the kind of loss the journal rules forbid.
- **Fix**: shutdown only closes. Finished days (older than today, including files left by a restart
  or crash) are compressed when a new day starts; compression appends a new gzip member when the
  `.gz` exists, never truncates.
- **Guard**: `TestRequestLogRotatesGzipsAndPrunes` (restart on the same day appends),
  `TestGzipAppendsInsteadOfOverwriting`, `TestEndToEnd`.

## Logic and tooling

| # | Step | Found by | Cause | Fix | Guard |
|---|---|---|---|---|---|
| BUG-3 | 1.6 plan | design review | the 15 s response-header timeout would kill every non-stream answer longer than 15 s (vLLM sends non-stream headers only when generation ends) | header timer applies to streams only | `TestHeaderTimeoutOnlyForStreams` |
| BUG-4 | 1.3 | `TestParseChatRejects` | a truncated body (`{"model":`) was reported as "model must be a string" (a type error) instead of invalid JSON | scanner distinguishes "no value" from "wrong type" (`mismatch`) | same test |
| BUG-5 | 1.3 | fuzzing (`FuzzKeys`) | not a scanner bug: `encoding/json` rewrites invalid UTF-8 in keys to U+FFFD, the scanner keeps bytes; such a key can never equal an ASCII field name | documented; UTF-8 validity left to the upstream | corpus entry in `testdata/fuzz` |
| BUG-6 | 1.3 docs | corpus run | a Makefile edit replaced the `it:` inside `unit:`; `make` failed and an output filter hid it (commit fc48411 was not green) | Makefile restored; checks now use the exit code | `make test` exit code |
| BUG-7 | 1.5 | server tests | test helper read the body after `Finish` released it; a blocking stage made a synchronous test request hang | test fixes only | the server tests |
