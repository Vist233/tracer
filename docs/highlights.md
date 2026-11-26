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
| Every core decision has a baseline it must beat | alternatives are compared on the same trace and seed; one that does not win is removed, not kept as a setting | design.md §4, §3 below |
| A setting needs a reason to exist | only a fact the system cannot observe, or a preference only the owner has | allocation.md §6 |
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
- No limit is set unless a contract has one; spending will be counted from step 4.3 (the field exists, nothing fills it yet); public use is limited by balance and per-user, per-model limits.

### 2.11 Cut the input everywhere (BUG-20)

- A recorded provider stream, cut after every possible byte, crashed the event classifier on the first run, after its scanner had survived
  fuzzing: the scanner was correct, its *caller* used a result next to an error. The fix makes the mistake impossible (an error
  carries an empty range) instead of correcting one call site.
- **Evidence**: every-prefix test, 7.9 million fuzz executions clean, no cost (293 ns per event before and after).

### 2.12 "Ignored" is worse than "refused" (provider parameters)

- Seven ways to say "do not think", three providers: each accepts different ones and answers 200 to some it ignores. Found by reading
  `reasoning_tokens`, not the status code. The first conclusion (the provider is broken) was wrong: the request was.
- Design consequence: one public spelling, a profile per provider, unknown spellings refused, live test on the effect.

## 3. The core: where should a request run? (allocation)

The part of the project to explain first. Design: [allocation.md](allocation.md); evidence: [research-allocation.md](research-allocation.md). **Status: the seams are
built (step 3.1: table, policy, attempts, decision record); the algorithm is designed and studied, not built** (3.2–3.3). Say so when telling it.

### 3.1 Two-minute version

1. Bytes are almost free. 1 GB/s of uncached prompts is 263M tokens/s, about $142K per hour at a cheap API, and about 8,250 times what three 4090s can prefill (scaled estimate). So the gateway is a
   **buyer of compute**, not a pipe.
2. A unit of any resource is worth **what it would save if kept for another request**. This one definition covers GPUs, metered APIs, token plans, request plans and credit plans.
3. So: one table of places; per place two predicted numbers that depend on the tokens it does *not* have cached (time to first token, money); filter by the promise; order by the owner's list, money, time.
4. I first designed shadow prices and pacing curves from the literature. Then I tested the idea before building it, and threw most of it away.

### 3.2 What the study showed

| Question | Expected | Found | Kept |
|---|---|---|---|
| Is a GPU second worth pricing? (its best and worst uses differ about 50×) | a shadow price saves money under load | greedy "GPU while the promise holds" already takes nearly all; hindsight-best price ≤ 7% better; my practical price up to **21% worse**, because it evicts sessions and destroys the cache | greedy |
| Do quotas need a price curve? | pace by time and capacity | the curve *is* the demand curve: sort by saving per unit, fill what is left. Billed in dollars or credits, every unit saves the same → first-come is already optimal (100%). Billed in tokens or requests, first-come reaches only 59–75% at half the demand | no curve; the re-solved price is the known answer if such a plan appears |
| Weighted score? | tune weights | Prequal: requests in flight alone beats every weighted mix; GORGO: two runs learned very different weights | criteria in order, no weights |
| Concurrency limit per GPU? | measure and configure | SkyWalker: a replica with somebody waiting is full | no setting |
| Force cache affinity? | yes | CacheRoute: 0.50–0.67× capacity on one aggregate where hits stayed low | affinity follows from the uncached tokens |
| Who pays for a cache miss? | publish a lifetime, subsidise | with one place we cannot cause a miss; the lifetime cannot be promised (gone after about 4 minutes in one sample) | client pays what the provider reports; a move we make is ours |
| Can customers share an upstream cache? | a switch | CacheProbe: gateways with one upstream key leak. Measured: `user_id` did not isolate at our provider, a different first token did | always isolated, per account |
| How much does parameter translation cost? | a copy per request | pieces of the original: 2.0 µs and 33 KB → 0.26 µs and 0.5 KB at 8K tokens, constant in size (built and measured; the bare idea 54 ns) | pieces; a retry costs the same |

### 3.3 Why this is the right shape

- **One definition, few rules**: GPUs first, overflow, sticky sessions, skipping full or resting places are consequences, not settings.
- **Few settings by construction**: facts, preferences, nothing else. More than twenty candidate settings were removed, each with its reason written down (allocation.md §6).
- **Judged by regret**: every decision is recorded with the alternatives it had; any new rule must beat the built-in one on the recorded trace against the hindsight optimum.
- **Predictable cost**: about ten rows, no I/O; the target (< 2 µs, no allocation) is a benchmark to pass, not yet measured.

### 3.4 Questions an interviewer will ask

| Question | Answer |
|---|---|
| Why not a learned router? | Nothing to learn yet: the gap between greedy and hindsight is ≤ 7% in the study. The decision record will show when there is. |
| Why no power of two choices? | It protects many routers from the same stale load. One gateway sends every request, so its counts are exact. With two instances it comes back (E3). |
| What if your prediction is wrong? | The promise is checked on the outcome; the error is a metric; `ordered` is the fallback. |
| Isn't greedy naive? | It is optimal when units are equally valuable (dollar quotas) and nearly optimal where they are not but caches dominate (GPUs). Where it is bad (request plans: 59–61%), we know it and know the fix. |
| How do you know the study is right? | It is rough: a fluid queue, no KV limit, API cache never expires, scaled GPUs, one price. E6 repeats it with the simulator and the mock; the claim is "do not build it yet". |
| What did you get wrong? | The shadow price, the weighted score, "Command Code ignores the parameter" (my request was wrong), and a keep-alive that stopped too early. Each was caught by measuring. |

### 3.5 The method, reusable

Definition from first principles → literature → cheapest test that can kill the idea (a 150-line simulation on public traces, a dozen live calls) → keep only what wins → record why the rest is gone.

### 3.6 What is built of it, and how it is proven (step 3.1)

- Four modules that do not know each other: `provider` (pure: how it is spelled, what a failure means), `capacity` (state: leases, rests, one probe), `route` (pure: the order), `dispatch` (joins them). Adding a provider is a JSON profile.
- **Every** sequence of eight outcomes over three attempts (512) is tested: at most three sends, none after the client received anything, every lease back.
- **User races** next to data races: 1,000 requests at the reset instant give one probe; users, reloads and failing providers at once leave nothing behind. A mutation proved the point: check-then-act instead of CAS is
  clean for the race detector and fails the user-race test.
- The process found its own author's mistakes: an empty 200 after a rate limit (BUG-21, before commit) and one dead connection closing a channel (BUG-22, in the first release run).

### 3.7 What is correct? (BUG-23 to BUG-27)

- **Story**: before the owner's walk-through I read my own code with one question, "what does this observation prove, and when was it known?" Four defects in an afternoon, none of them a data race. A fifth showed up as a number: a provider that
  fails 20% of requests, behind the gateway, answered **0%**.
- **Definition**: shared state is a belief; it is correct when it is what one careful observer would believe. Five questions follow (how many observations, known when, about what, one value for two questions, does the rule depend on traffic).
- **Method**: one lock per place makes every concurrent run some order; so enumerate the orders (**10.7 million histories** at depth 11), damage the rules on purpose (**14 mutations**, all caught), and test the *rule* with an experiment, because enumeration
  only checks that the code does what the rule says. My first fix of the fifth passed every test and still answered 0%.
- **Payoff**: less code, faster (180 → 47 ns on M3; 274 ns on Xeon), and a definition that carries over to balances, where "check, then act" is the same bug in SQL.

### 3.8 Why Redis and PostgreSQL, and how each is proven (D-58, P4-10)

- **PostgreSQL is for not losing, not for speed.** Balances, keys, the ledger and the audit must survive a restart. Built and tested: `store`, `auth`, `admin`, `tracerctl`, the launch gate, and `budget` on top (2026-11-26): money for exactly 100 requests through two gateways gives exactly 100 answers and a balance of 0, in process and in Docker compose.
- **Redis is for several instances, not for many users.** With one gateway a bucket in memory is enough; with two, each would allow the whole limit. Built (optional, `store.redis_env`): limits taken from Redis by blocks, so never more than the limit in total; concurrency slots that end at their request's deadline; Redis down → each gateway counts its own, nothing refused (1,864 of 1,864 answered with Redis stopped).
- **Neither is on the request path.** Measured first: the gateway's own time is 0.12–0.18 ms, so one round trip per request would multiply the added latency. Escrow decides in memory and talks to the stores by blocks in the background; a block shrinks to one request when little is left, so it is exact at the edge. Proof: E1 with limits and money on and off (< 0.05 ms apart) and E7 (per-request writes, Redis balances, escrow side by side).
- **The point for an interviewer**: knowing when a store is needed and showing it with a number, not that one was used.

### 3.10 The budget in six rules (D-62), and what it costs

Each unit is processed once; how long an error lives decides where state lives. Six rules then answer every failure without special cases: **numbered and repeatable** (every write keyed by an id), **every holding ends without its holder** (leases after a minute of silence, Redis slots at their request's deadline), **the store is the truth and memory a cache** (available = lease − reserved − pending, computed, never accumulated; every money statement returns the lease), **unknown falls to the safe side** (money unknown → 503, limits unknown → count here), **time from the owner of the state** (PostgreSQL `now()`, Redis `TIME`), **decide once, settle once, one writer** (a ticket per request; one loop per gateway talks to PostgreSQL).

| Proof | Result |
|---|---|
| cost on the request path | `Take`+`Settle` 0.37 µs (limits), 1.19 µs (money); **+3.0–3.5 µs** per request end to end (target 50 µs) |
| money for 100 requests, two gateways, 300 sent | exactly 100 answered, 200 refused with 402, balance 0 (in process and in containers) |
| PostgreSQL stopped under load | served from leases at first, 503 after 30 s without a beat, served after the restart; 6,149 answered, 6,149 charged once |
| reply lost after commit (a TCP proxy cuts it) | grant, flush and give-back repeated: the effect once, equations hold |
| kill -9 of a gateway | the other serves at once (a block is a quarter of the free money, D-64); the dead one's lease returns in about 60 s |
| tests that test | 31 of 31 deliberate damages caught; 10 defects found while building (BUG-47..56), each first a failing test |

### 3.11 Every order of the money protocol, then load (2026-11-26)

**First principle**: order can matter only where a lock is let go, and in this design only the loop lets go, around its statements to PostgreSQL. So the exhaustive test does not race threads; it stops every statement and makes it two moves, *takes effect* and *reply arrives or is lost*, then enumerates every order of those moves with requests, other gateways, the clock and being declared dead, against rules written from the database's side. 1.5 million histories in 30 s at every push, 59 million in the release. Its first version caught **none** of the old bugs put back into the code; after starting from four realistic states and adding liveness rules it catches 11 of 12. Lesson: a test that never failed has not been shown to test anything; put old bugs back and see.

| Tool | Sees | Found |
|---|---|---|
| exhaustive orders (statement level) | lost replies, orders around the six rules | BUG-68: shutdown gave back what memory held, not what PostgreSQL held, after a grant whose reply was lost |
| race tests with real goroutines | inside a request's code; data races | a lost flush reply makes available money look smaller until the next flush (safe side) |
| money stress (two gateways, PostgreSQL, Redis, rolling restart) | load amplification, bottlenecks by name | BUG-69: a grant statement per refused request on an account without money; the budget stage fell from **430 µs to 7–13 µs** |

### 3.9 Linux release benchmark & stress highlights (Colab 3, 2026-11-26)

Measured on 8 vCPU Intel Xeon 2.20 GHz, Linux amd64, Go 1.26.11 (`scorecard.md` §1.5):
- **Byte path**: `ParseChat8K` (32 KB) in **37.8 µs (841 MB/s, 688 B)** — **7.2× faster and 48× less memory** than `encoding/json.Unmarshal`; byte-splice `Translate` stays **O(1) (~0.95 µs, 536 B)** from 2 KB to 800 KB; `SSENext` **227 ns/event, 0 allocs**.
- **Scale & stability**: **5,000 concurrent open streams** at **+74.2 KB RSS / +67.8 KB heap per stream** (< 100 KB target), probe TTFT +0.51 ms, 0 bad, 0 leaks; 5 min chaos under `-race` (**113,516 requests**) with **0 race reports, 0 panics**.
- **Resilience**: `flaky` 20% fail → 80.0% single / 100.0% failover; `limit` cuts upstream calls by 18.7%; `failover` 100.0% (35,975/35,975) at 1.101 sends/req; `govulncheck` 0 vulnerabilities; `LIVE=1 make live` 100% green on Command Code.

