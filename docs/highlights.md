# Highlights: the system explained from first principles

A running record, kept for explaining the project in an interview. Each entry is one key or elegant
part of the system: the problem from first principles, the design, why it is right, and the number
that proves it (once measured). Updated at the end of every step. Source documents:
[first-principles.md](first-principles.md), [module-design.md](module-design.md),
[decisions.md](decisions.md).

## 0. The one-paragraph story

The gateway is a **resource allocator**: it shares GPU time on self-hosted GPUs and money for
third-party APIs among many clients, under a service promise (every stream ≥ 30 tok/s, TTFT p99
< 2 s). The measure of success is **goodput**, requests per second that keep the promise, not
throughput. Seen as data flow it moves three things at three scales: bytes (microseconds), shared
state (hundreds of microseconds per round trip) and GPU compute (seconds). So the design removes GPU
work first (cache affinity, cancellation, admission), then state round trips (memory on the hot path,
databases only where needed, batched), then byte work (each byte touched once).

## 1. The core principles, in one table

| Principle | Meaning in this system | Where |
|---|---|---|
| Resource allocator, goodput | every feature answers who / how much / where / when / what happened | first-principles §2 |
| Cheapest work is work not done | compute > state > bytes, in that order of savings | first-principles §7 |
| One record per request | a single `RequestContext` is built once as the request moves; metrics, logs, journal, ledger are all derived from it, nothing computed twice | module-design §3 |
| Take and give back | whatever a stage takes (limit slot, credit, backend slot) registers a finalizer; finalizers always run, in reverse order | module-design §3 |
| Databases off the hot path | the request path touches memory; PostgreSQL and Redis are used only when a shared fact is needed, and batched where possible (O-21) | first-principles §7.2 |
| Every decision is a knob | core policies have a baseline and alternatives, compared on the same trace and seed | design.md §4 |
| Protect yourself first | hard caps on open requests and on buffered body memory; overload returns 503, never an out-of-memory crash | hop 1 below |

## 2. Entries, in data-flow order

### 2.1 The mock upstream is a model, not a sleep (phase 0)

- **Problem**: experiments on routing and admission need a GPU server that behaves like one under
  load, on a laptop, in seconds.
- **Design**: an engine-step model of vLLM: continuous batching, chunked prefill under a token budget,
  KV reservation, a prefix cache. Step time = base + per-sequence + per-context-token +
  per-prefill-token. Pure core (`engine`), clock injected; the same engine runs in real time behind
  HTTP and in virtual time inside the simulator.
- **Evidence**: fitted to A100 measurements, 14 of 16 p50 values within ±20%; real-time run matches
  virtual time (TTFT 278 vs 275 ms, TPOT 9.41 vs 9.41 ms).

### 2.2 Hop 1, the front door: request id that is also the ledger key (step 1.5)

- **Problem**: one id must follow a request through logs, metrics, the journal and the money ledger;
  it must be unique (idempotency) and cheap to index.
- **Design**: the gateway generates the id at the door, never trusting the client's (the client's
  id is echoed back separately). 128 bits = 48-bit millisecond timestamp + 80 random bits, written as
  32 hex characters (the UUIDv7 idea).
- **Why**:
  - *Unique* → every write keyed by it is idempotent: replaying the journal or retrying a settlement
    after a database blip applies once (`INSERT … ON CONFLICT (request_id) DO NOTHING`).
  - *Time-ordered* → new ledger rows go to the right end of the B-tree index instead of random pages
    (no page splits scattered across the index); sorting by id is sorting by time; a time range is an
    id range.
  - *80 random bits* → collisions are negligible even at millions of ids per millisecond.

### 2.3 Hop 1: memory is bounded by design, not by hope (step 1.5)

- **Problem**: the body must be held in memory (it is parsed and forwarded as received). The size
  limit is 8 MB per request; 10,000 open requests × 8 MB = 80 GB in the worst case, which only an
  attacker would produce, but a single attacker is enough.
- **Deployment**: code default sized for a 1M context (8 MB); our deployment config uses the
  200K context of the self-hosted model (1.6 MB).
- **Facts**: 200K tokens of text ≈ 0.8–1 MB of JSON (about 4 bytes per token, more when non-ASCII
  text is escaped); a typical agent request is 50–400 KB; a chat request is a few KB. The 8 MB
  limit leaves room for images later.
- **Design**: two caps. Open requests per instance (an atomic counter; provisional, set from
  experiment E2 just below the measured knee), and a global budget for buffered body bytes
  (256 MB). Over either cap → 503 `overloaded`. A body is released as soon as the upstream sends its
  first byte (until then it is kept so a failed attempt can be retried elsewhere), so the budget
  covers only requests not yet answered.
- **Why release at the first byte** (Little's law: memory held = arrival rate × bytes per request ×
  holding time): the body is needed only until the upstream has accepted the request, and until the
  first byte a failed attempt may be retried elsewhere. After the first byte no retry is possible, so
  holding the body for the rest of the stream (tens of seconds to minutes) buys nothing. At 100
  requests/s of 200 KB, holding for a 60 s stream costs 100 × 200 KB × 60 s = 1.2 GB; holding until a
  0.5 s first byte costs 10 MB: the same traffic with about 100× less memory.
- **Why a global budget, not just a per-request limit**: the per-request limit bounds one request;
  only a shared counter bounds the sum, which is what decides whether the process survives.
- **Why**: normal traffic never touches the caps; abnormal traffic gets a clean 503 instead of an
  out-of-memory crash that would drop every stream.
- **Known follow-up (phase 8)**: the journal records every request in full, so at the first byte the
  body is handed to the journal's bounded queue instead of being dropped; the journal's own budget
  and spill rules then own that memory.

### 2.4 Hop 1: graceful shutdown that never cuts a stream it could finish (step 1.5)

- **Problem**: deploying a new version must not cut the agent answers in flight.
- **Design**: on SIGTERM, `/readyz` turns 503 first (the load balancer stops sending new
  requests), then the listener stops accepting, open streams get up to 30 s to finish, then the
  rest are cancelled (which cancels their upstream requests, so GPUs stop working for them).
- **Evidence**: test with open streams during shutdown (step 1.5).

### 2.5 Hop 2: one pass reads, validates and locates (step 1.3, D-42)

- **Problem**: the gateway forwards the client's bytes and needs only a handful of facts from them
  (model, stream, output limit, message structure). Decoding the body costs time and a second copy;
  skipping it unchecked forwards garbage and opens parser-differential holes.
- **First principles**: start from the data. The bytes are already in memory and must leave
  unchanged, so the cheapest correct work is to touch each byte once: check the grammar as we walk,
  and at the members we care about, read the value or record its position. Validation is not
  decoding; it needs no allocation.
- **Design**: `internal/jsonscan`, an independent pull-style scanner (its own package, fuzzed against
  `encoding/json`). `protocol.ParseChat` drives it once over the body: full JSON check, the fields,
  the structure of every message (text never decoded), and byte positions of the values that may be
  edited. Edits (model alias, forcing usage in streams) splice bytes at those positions: replace if
  the key exists, insert before the closing brace if not, return the original slice when nothing
  changes. Fields the gateway does not know, number formats and key order pass through exactly.
- **Security (parser differential)**: JSON allows escaped key names, so `"mod\u0065l"` is `model` to
  every decoder. If the gateway compared raw bytes, `{"model":"cheap","mod\u0065l":"expensive"}`
  would be billed as cheap and served as expensive (Python keeps the last key). The scanner unescapes
  keys before comparison and any field the gateway reads may appear only once; a fuzz test checks
  that whatever ParseChat accepts, `encoding/json` reads the same values.
- **Stream events**: classified by a structural scan of each event's top-level members (`usage`,
  `choices`, `error`), not by searching for a substring, so neither model text nor a `usage` key nested
  in some provider object can be mistaken for the usage record.
- **Evidence** (Apple M3): an 8K-token request (32 KB) parses in **22 µs**, 4 small allocations, vs
  113 µs and a 33 KB copy with `encoding/json` (5.2×; budget 50 µs). SSE splitting **85 ns per event,
  0 allocations**; classifying a token event **290 ns** (budget 1 µs per event for both). The SSE
  reader returns the same events however the stream is split, down to one byte per read (tested at
  every split point and fuzzed).
- **Real data**: all 93,595 ShareGPT conversations, turned into requests, parse, agree with
  `encoding/json` and survive the usage rewrite; 621 MB in 0.53 s (1.2 GB/s). (Only 0.8% contain Chinese,
  so this corpus does not test the 3.8 divisor; real traffic will.)
- **Measured candidate, not applied** (optimizations are the owner's call): `ClassifyChunk` makes 5
  small allocations per event (closures); removing them would cut GC work on long streams.

### 2.6 Hops 9–10: one cancellation tree, events forwarded as received (step 1.6, D-43, D-44)

- **Problem**: the GPU must stop the moment nobody wants its tokens, every token must reach the client
  as soon as it exists, and every request must leave exact facts behind (usage, timings), whatever way
  it ends.
- **Design**: five end causes (client gone, shutdown, total time, upstream silence, client not reading)
  all cancel one context that the upstream request carries; one runtime timer per stream moves through
  three phases (headers, first content, idle) with `Reset` per event, so no goroutine waits per
  stream; events are forwarded as received with a flush each; the forced usage event is dropped; usage
  missing from the upstream is estimated in the client's favour and marked; non-stream answers get
  JSON-legal keep-alive spaces after 30 s; one recorder turns the finished request into metrics and a
  log line, so they cannot disagree.
- **Evidence**: added time to first byte p50 41 µs, p99 50 µs (budget 0.5 / 2 ms); 63 KB heap per open
  stream (target 100 KB); 100% of client disconnects cancelled upstream (40/40 fake, 30/30 real mock
  process); 2,000 streams open at once with half abandoned, nothing left afterwards; shutdown lets an
  open stream finish, then exits 0. Defects found on the way, each now guarded by a test: a timer race,
  a misclassified slow client, a timeout that would have killed long non-stream answers, a restart that
  could overwrite a day of logs (docs/bugs.md).

### 2.7 How correctness was proven, not assumed (phase 1 review)

- **Problem**: concurrent code that passes its tests can still be wrong under timing nobody wrote a
  test for; a gateway in front of paid APIs must also never leak secrets or be fooled by its input.
- **Method**: every bug gets a test named after it (`TestBUG1…`–`TestBUG15…`); stress tests aimed at
  a specific kind of failure (writers racing a close, timers firing as events arrive, 200 chaotic
  clients against shared caps); `make race` repeats the concurrency-heavy packages on 1, 4 and 8 CPUs;
  differential fuzzing against the standard library; an independent bug-hunting agent reviewing the code
  in parallel; the real binaries end to end; Linux build and vet for the deployment target.
- **What it found**: two races that only show under timing (a timer firing before it was stored; a
  shared cap that briefly passed its limit, refusing requests that fit, fixed with compare-and-swap), a
  shutdown crash (a log write after close), a restart that could overwrite a day of logs, a security leak
  (unsanitized upstream error text on three paths), two parser differentials (escaped keys; Python's
  coercion of `"true"`), and a deployment gap (Cloudflare cutting streams before a long first token).
  15 defects in all, each fixed and guarded (bugs.md).
- **Evidence**: 132 tests, 5 fuzz targets, coverage 85–98% per package, `make full` green.

### 2.8 A ruler before an opinion (step 2)

- **Problem**: every later claim ("this policy is better") is worth what the measurement is worth. A closed-loop client slows
  down with the server and hides its queue (coordinated omission).
- **Method**: open loop, latency from the planned send time, traces that are byte-identical for a seed, variants on the same trace
  with rotated order, fresh processes, spread next to every median, and a run that declares itself **invalid** when the generator
  was late (send lag p99 above 10 ms). The load generator is a separate module with its own SSE parser, so one bug cannot hide on both sides.
- **Evidence**: a 1 s server freeze shows up in 80–100 of the 100 requests that arrive during it. The validity rule fired for real: a run on a
  busy laptop VM (lag p99 11 ms) was rejected, the same run on a quiet cloud VM (1.2 ms) was accepted.

### 2.9 Realistic inputs found what mocks could not (stress and live study)

- **Stress** (real binaries, 63,365 chaotic requests): two requests were labelled "client timeout" after 0.4 s of a 3 s limit → BUG-16. 5,000 streams held with
  every byte checked; 7,500 offered against a cap of 5,000 → exactly 5,000 complete, 2,500 refused in 0.1 ms (p50, laptop).
- **Live providers**: a few dozen small calls to DeepSeek, Command Code and DashScope changed the design: usage on every event, several tokens per event, ignored
  parameters, headers long before the answer. From those came two keep-alive gaps that would have cut long answers behind Cloudflare (BUG-17, BUG-18)
  and a metric that blamed the gateway for the provider's time (BUG-19).
- **Lesson to tell**: the mock was built from one server's habits. Every live difference becomes a fault the mock can reproduce (step 3.1e).

### 2.10 Limits as facts, not names (step 3.1 design)

- One question for every kind of capacity, "can you take it, and if not, when?", covers GPUs, rate limits, 5-hour plans and budgets.
- The provider's refusal beats our count; every refusal becomes a time; exactly one probe at that time.
- Limits default to infinity but are counted from day one, so switching one on is configuration, not a release.

### 2.11 Cut the input everywhere (BUG-20)

- A recorded provider stream, cut after every possible byte, crashed the event classifier on the first run, after its scanner had survived
  fuzzing: the scanner was correct, its *caller* used a result next to an error. The fix makes the mistake impossible (an error
  carries an empty range) instead of correcting one call site.
- **Evidence**: every-prefix test, 7.9 million fuzz executions clean, no cost (293 ns per event before and after).

### 2.12 "Ignored" is worse than "refused" (provider parameters)

- Seven ways to say "do not think", three providers: each accepts different ones and answers 200 to some it ignores. Found by reading
  `reasoning_tokens`, not the status code. The first conclusion (the provider is broken) was wrong: the request was.
- Design consequence: one public spelling, a profile per provider, unknown spellings refused, live test on the effect.

### 2.13 One decision instead of three layers (step 3.1 design)

- **Question**: GPU or API, which GPU, which API. Seen from the data these are one question: of at most ten places, which are feasible for this request, and which
  of those costs least? Two numbers per place (predicted first token, marginal money), both driven by the tokens the place does not yet hold.
- **What falls out without extra rules**: GPUs first, overflow, plan quota before paid tokens, prefix affinity, sticky API sessions.
- **Discipline**: facts are refreshed at the speed they change; the prediction is scored against the outcome; the simple order is the baseline it must beat (E6b).

### 2.14 What is one gigabyte per second worth? (why splitting exists)

- 1 GB/s of uncached prompts is 263M tokens/s: $142K per hour at a cheap API, and 8,250 times what three 4090s can prefill (scaled estimate). Bytes are almost free; compute and money are not.
- The same GPU second is worth about 50 times more on a cold prompt than on a session the API has cached. So the placement rule prices GPU time (λ) instead of "GPU first".
- The decision is per request, the state per session, the accounting per token: each at the size where splitting still changes something.

### 2.15 A design that got smaller by being tested (allocation)

- **First version**: shadow prices for GPU seconds and quotas, pace curves, weighted scores, about a dozen settings. Elegant and published in good venues.
- **Test before building**: 14 papers, a simulation on real traces, live measurements. The GPU price saved at most 7% with perfect hindsight, and the practical version *lost* up to 21% because it broke cache locality; for quotas billed in dollars first-come is
  already optimal; weighted scores lose to ordered criteria (Prequal), and tuned weights did not transfer between runs (GORGO).
- **Root**: a unit is worth what it saves elsewhere. The "price curve" is the demand curve, not a formula to invent; when all requests save the same per unit there is nothing to optimise.
- **Result**: one table, two predicted numbers, criteria in order, six kinds of settings; every removed setting has a measured or cited reason. Regret against hindsight is the judge.

### 2.16 Cache isolation is a gateway's duty

- One upstream key for many customers lets them share the provider's prompt cache (CacheProbe, 2026). Measured on our provider: `user_id` did not isolate, a different first token did. So isolation is derived per account and tested, not assumed.

### 2.17 Translate without copying

- A changed parameter needs about 100 new bytes, not a new 33 KB body: send slices of the original plus inserts. 2.0 µs and 33 KB → 54 ns and 160 B at 8K tokens, constant in size, and retries cost the same.
