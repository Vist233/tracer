# v3 plan: the request journal and a simple fair queue (D-60)

Plan only; nothing here is built. The owner decides §5. Background: D-8 (record every request in full), D-55
(the journal and a queue are kept in scope), D-60 (v3 = full journal + a simple fair queue; abuse detection
later), architecture.md §9 (the journal's first sketch), first-principles.md E9 and E11.

## 1. The journal

### 1.1 From the data flow (owner, 2026-11-26: the gateway must never be affected by the disk)

Follow one request: client → front door (key, body read) → parse → budget → dispatch → proxy (the answer streams
to the client) → finish (settle, the request log line). Everything the journal needs is already in memory at
"finish": the body (read at the front door), the answer (the proxy parses every event), the decision, the
attempts, the timings, the cost. **So the journal is a side branch at the end of the flow, a copy of data that
already exists.** The main flow must not depend on the branch in any way:

| Question | Answer from the flow |
|---|---|
| can the request wait for the journal? | no: the answer is already sent; waiting would only add latency and couple the gateway to a disk |
| what if the disk is slower than the traffic? | the branch has a bounded queue (bytes); when it is full the record is **dropped and counted**. The gateway serves on (owner's decision; the earlier proposal to refuse new requests is withdrawn) |
| what if the disk fails or is full? | the writer counts the error and keeps trying; requests never see it |
| is the journal required? | no: without a key or a directory it is off, with a warning at start; the gateway runs the same |
| what does it cost the request? | appending the answer's text to a buffer while streaming (bounded by `max_response_bytes`; beyond it the record says "truncated") and one non-blocking enqueue |

**When can a record be lost, and why?** A record lives in memory from "finish" until the writer has put it on disk
and synced it. It is lost (1) when the queue is full (counted: `tracer_journal_dropped_total`); (2) when the disk
write fails (counted: `tracer_journal_write_errors_total`); (3) when the process is killed at once (kill -9, power
loss): what was still in the queue or written but not yet synced. Nothing can count (3), because the process is
gone; the writer syncs every 200 ms, so normally that is the last fraction of a second. A graceful shutdown
writes the queue out (with a deadline, so a dead disk cannot hold the shutdown).

This is the request log's pattern exactly (one writer, never blocks, drops and counts when full, several
processes per directory, BUG-34). The journal is that writer with a bigger record, compression, encryption and a
sync per batch.

### 1.2 The minimal design

| Part | What | Why this and not more |
|---|---|---|
| record | the request log line plus the body and the answer text, client IP and user agent; key ids only, never keys; no other headers | one record per request, built where the log line is built today (`observe`'s finalizer); no second pipeline |
| capturing the answer | the proxy appends each content delta to the request's buffer, bounded by `max_response_bytes` | the proxy already parses every event; the body is already in memory |
| queue | bounded by bytes (`queue_bytes`, default 64 MB); `Write(rec)` never blocks: full → dropped and counted | the gateway is never affected by the disk |
| writer | one goroutine batches, gzips, encrypts and appends one frame per batch, syncs every 200 ms or 1 MB | one writer (R-f); a frame per batch keeps compression and encryption cheap |
| file format | segment files `journal-<instance>-<boot>-<hour>.seg`; each frame = length, CRC32, nonce, AES-256-GCM(gzip(records)) | the CRC finds a torn last frame after kill -9 (skipped and counted when read); instance and boot in the name keep processes apart |
| key | `key_file` (a path) or `key_env` (an environment variable, default name `TRACER_JOURNAL_KEY`); either works, neither is required: without a key the journal is off | the owner's rule: an environment variable may be used and has a default name, but is never the only way |
| retention | segments older than `keep_days` (default 30) are deleted | the request log prunes the same way |
| reading | `tracerctl journal read FILE...` decrypts to JSON lines, for replay (loadgen trace) and analysis | the only window onto prompts; no server endpoint shows them |

**New code:** one package, `internal/journal` (writer, format, reader), and three small hooks: config
(`journal` section), proxy (append deltas), `observe` (hand the record over). No admission check: the gateway
never asks the journal anything.

### 1.3 How it is proven

| Test | Shows |
|---|---|
| kill -9 under load (real processes) | records on disk ≥ answered − dropped − those of the last sync interval; a torn frame is skipped and counted; the next start appends cleanly |
| graceful shutdown under load | records = requests, exactly |
| a slow, a failing and a full disk (a fault writer) | every request still answered at the same latency; records dropped are counted, the rest written; after the disk recovers, writing goes on |
| two processes, one directory (rolling restart) | no frame broken or interleaved (BUG-34) |
| plaintext never on disk | a test greps every segment for the request's prompt and key: absent |
| round trip | `tracerctl journal read` gives back exactly what was written, for streams, non-streams, refusals, cancels |
| fuzz the reader | any bytes: an error, never a panic or a wrong record |
| E11 | added latency (target: none measurable at p50, < 0.1 ms p99) and throughput with the journal on and off, at E1's rate; disk bytes per request; at what rate this machine's disk starts dropping |
| money stress with the journal on | the existing stress test, plus "records = answered" at the end |

## 2. The simple fair queue

### 2.1 When is waiting better than 503?

Only when a place is known to free up before the client gives up. Today "no place" means every place for the
model is resting (a 429 or failures), and each rest has a known end (`Until`). So the queue is exactly: **if the
earliest end is within the request's remaining time and `max_wait`, wait for it; otherwise 503 with the time,
as now.** Fair: while several keys wait for the same model, release them **round robin between keys**, so a key
with 1,000 waiting requests cannot starve a key with one.

Two facts from capacity shape it:
- at a rest's end only **one probe** goes (BUG-26); the others wait for its answer. So a release is "try the
  decision again", not "you may go": a released request that finds the place still probing waits again, up to
  its deadline.
- a waiting request already holds its key's limits and money reservation (they are taken before dispatch).
  That is right (it was admitted) and bounded: it ends at its deadline (R-b).

### 2.2 The minimal design

| Part | What |
|---|---|
| where | inside `dispatch`, at the one place it refuses today (`refuse`): no new stage, no new module. Dispatch already owns "where and when" |
| structure | per model: a ring of keys, each key a FIFO of waiters (a channel each); a waiter selects on its wake channel, its deadline and the client's cancel |
| wake | a timer at the earliest `Until`, and capacity's "a place answered" (a lease that ends with success, or a probe that succeeds) wakes the next waiter in round-robin order |
| bounds | `max_wait` (default 10 s, owner decision Q1), at most `per_key` waiters per key and `total` per model; beyond them, 503 at once (memory is bounded by the open-request cap anyway) |
| metrics | queue length, waited seconds, released, expired, refused because full |

**New code:** about 150 lines in `dispatch`, one notification from `capacity`, a `queue` section in config.
**Not now:** a per-channel concurrency limit (the place's own contract, one optional setting; owner decision Q2),
priorities, weights.

### 2.3 How it is proven

| Test | Shows |
|---|---|
| every interleaving (as `capacity` and money): waiters, cancels, deadlines, wakes, a place that answers or fails | no waiter past its deadline; no lost wake-up (a place is ready and someone waits → someone is released); round robin: between two releases of one key, every other waiting key is released once; a cancel removes the waiter |
| user races with real goroutines | the same with threads, under `-race` |
| E9: a noisy neighbour | key A at 100/s, key B at 1/s, the provider limited: B's success rate with the queue against without; A cannot take B's share |
| failover and limit experiments with the queue on | fewer 503s while a place rests briefly, no longer TTFT beyond the wait |

## 3. How v3 follows the project's rules

| Rule | Journal | Queue |
|---|---|---|
| R-a numbered and repeatable | a record's id is the request id; a reader skips a repeat | a waiter is its request |
| R-b every holding ends without its holder | the queue is bounded; shutdown writes it out within a deadline; a torn frame is skipped | every wait ends at its deadline |
| R-c the store is the truth | "written" counts only synced frames | the place's rest is the truth; the queue only remembers who waits |
| R-d unknown falls to the safe side | the safe side is the gateway: a disk problem drops records (counted), never requests | no known end in time → 503 now |
| R-e time from the owner of the state | sync interval from the writer's clock | rest ends from capacity |
| R-f one writer | one goroutine owns the files | one queue per model, released by capacity's events |
| cohesion, no new layer | one package; hooks where the data already is | inside dispatch, at its refusal |

## 4. Order and size

| Step | What | Done when | Size |
|---|---|---|---|
| J1 | `internal/journal`: format, writer, reader, fuzz | round trip, torn frame, two writers, plaintext absent | 2 days |
| J2 | hooks: config, proxy capture, observe record, admission check; `tracerctl journal read` | end to end and money stress with records = answered | 1 day |
| J3 | kill -9, slow and full disk, E11 | §1.3 table | 1 day |
| Q1 | queue in dispatch, capacity notification, config, metrics | every interleaving, user races | 1–2 days |
| Q2 | E9 and the experiments with the queue on | §2.3 table, scorecard | 1 day |

## 5. Decisions (owner, 2026-11-26)

| Id | Question | Decided |
|---|---|---|
| J1 | sync interval (what kill -9 can lose) | 200 ms, configurable |
| J2 | retention (O-7) | 30 days, configurable |
| J3 | what is recorded besides the body and the answer | client IP and user agent; no other headers |
| J4 | when the journal cannot keep up | drop and count; the gateway is never affected by the disk; the journal is optional |
| J5 | the encryption key | `key_file` or `key_env` (default name `TRACER_JOURNAL_KEY`); never only an environment variable |
| Q1 | longest wait in the queue | 10 s, configurable, never past the client's own deadline |
| Q2 | a per-channel concurrency limit | not now |
| Q3 | bounds | 8 waiters per key, 1,000 per model, both configurable |
| Q4 | the order of release | round robin between keys |
