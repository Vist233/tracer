# Walk-through: the foundation

Code: `internal/config`, `internal/clock`, `internal/archtest`, `internal/reqctx`, `internal/pipeline`.

## The picture

```
cmd/gateway (wiring only)
   │ builds
   ▼
server ──► pipeline: [ parse ] → [ proxy ]        (later: auth, guard, estimate, limiter, billing, router)
              │ every stage reads and writes one RequestContext
              ▼
           finalizers run in reverse when the request ends → observe records it
```

## config: one file, checked at start

All limits and timers live in one JSON file over built-in defaults. At start every field is checked
and **all** problems are listed at once; a bad config never starts. Unknown fields are errors, so a
typo cannot silently fall back to a default. Some values are derived instead of typed: the body and
response limits come from the longest context (`max_context_tokens × 8 bytes`: 1.6 MB for our 200K
deployment). Secrets come from environment variables and can never appear in the JSON form or logs.

## clock: time you can control in tests

Code that depends on time takes a `Clock`. Production uses the real clock (measured: 28.6 ns, the
same as calling `time.Now` directly). Tests use a fake one and move time by hand, so a "60 s timeout"
test takes no time. Socket deadlines always use real time.

## archtest: the architecture is a test

A test reads the import graph and fails if a module imports something it must not: a stage importing
another stage, a leaf importing anything internal, or any third-party module outside D-32. It also
dry-runs every Makefile target (BUG-6). The design rules cannot drift silently.

## reqctx: one record per request

Every fact about a request lives in one `RequestContext`: ids, client IP, the body, what the parse
stage learned, timestamps (13 marks), time per stage, what was sent, and how it ended (status, error,
usage, finish reason). Two rules make it safe without locks:

- it belongs to one goroutine, the one serving the request;
- whatever a stage takes (a slot, credit, memory) it gives back through a **finalizer** registered right
  after taking it. Finalizers run once, in reverse order, however the request ends: success, error,
  panic, or the client leaving. A panicking finalizer does not stop the others.

## pipeline: the stages in order

The pipeline calls each stage, times it, and stops at the first error, answering in the OpenAI error
format (or not at all if the client left). Which stages run, and in which order, is decided only in
`cmd/gateway`: swapping a stage for another implementation (a knob, for ablation experiments) never
touches the others. Cost: 52 ns per stage.

## First principles shown here

- **One record, built once**: metrics, the log and later the journal and ledger are all derived from
  the same record by one recorder, so they cannot disagree.
- **Take and give back**: resources are released by construction, not by remembering.
- **Policy apart from mechanism**: the pipeline is mechanism; the stage order is policy.
