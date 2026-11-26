# v3 plan: the request journal and a simple fair queue (D-60)

Plan only; nothing here is built. The owner decides §5. Background: D-8 (record every request in full), D-55
(the journal and a queue are kept in scope), D-60 (v3 = full journal + a simple fair queue; abuse detection
later), architecture.md §9 (the journal's first sketch), first-principles.md E9 and E11.

## 1. The journal

### 1.1 What must hold, and where the rules collide

| Requirement (D-8, D-60) | Meaning |
|---|---|
| everything | request body as received, the answer as sent (text assembled from the stream), usage and cost, every routing decision and attempt, timings, outcome; refused requests too |
| never blocks a request | no request waits for a disk on its path |
| never loses a line | no silent loss: every record written, or counted as lost, or the gateway stops taking requests |
| one writer | one goroutine owns the files (as the request log) |
| encrypted at rest | strangers' prompts and answers; readable only by the owner; never in a repository |

**The collision, from first principles.** "Never block" and "never lose" cannot both hold when the disk is
slower than the traffic: a bounded queue fills, and then something has to give. There are only three choices:
wait (blocks), drop (loses), or **stop taking new requests** (neither). The journal takes the third, the same
choice as money (R-d: unknown falls to the safe side): when the backlog passes a bound, the front door answers
503 until it drains. The requests already admitted are never slowed.

**The second collision: kill -9.** A record exists in memory until it is written and synced. To lose nothing at
all on kill -9, the answer's last byte would have to wait for an fsync: a block. So "never lose" is made
precise the way money's "a second of unflushed charges" is: **graceful shutdown loses nothing; kill -9 loses at
most the records of the last sync interval** (default 200 ms, owner decision J1), and the test measures it.

### 1.2 The minimal design

| Part | What | Why this and not more |
|---|---|---|
| record | the request log line (it already holds identity, decision, attempts, timings, outcome) plus the body and the answer text; key ids only, never keys; headers minus secrets | one record per request, built where the log line is built today (`observe`'s finalizer); no second pipeline |
| capturing the answer | the proxy appends each content delta to the request's buffer, bounded by `max_response_bytes` (already a limit) | the proxy already parses every event; the body is already in memory |
| writer | `journal.Write(rec) bool`: enqueue only; one goroutine batches, compresses, encrypts and appends one frame per batch, fsync per batch (every 200 ms or 1 MB) | the request log's pattern (one writer, O_APPEND whole writes, several processes per directory, BUG-34) plus a sync |
| file format | segment files `journal-<instance>-<boot>-<hour>.seg`; each frame = length, CRC32, nonce, AES-256-GCM(gzip(records)) | the CRC finds a torn last frame after kill -9 (skipped, counted); per-batch compression and encryption are cheap; the instance and boot in the name keep two processes apart |
| back-pressure | when queued + unsynced bytes pass `max_backlog`, `Ready()` is false; an admission check before the body is read answers 503 `journal_backlog` | stop taking, never drop |
| key | from an environment variable named in the config (as every other secret); its id in each segment header | nothing secret in files; rotation is a later step |
| retention | delete segments older than `keep_days` (owner decision J2, O-7) | the request log already prunes the same way |
| reading | `tracerctl journal read FILE...` decrypts to JSON lines, for replay (loadgen trace) and analysis | the owner's only window; no server endpoint shows prompts |

**New code:** one package, `internal/journal` (the writer, the format, the reader), and four small hooks:
config (`journal` section), proxy (append deltas), `observe` (hand the record over), and one admission check.
Without a `journal` section nothing changes (as Redis is optional).

### 1.3 How it is proven

| Test | Shows |
|---|---|
| kill -9 under load (real processes) | records on disk ≥ answered requests − those of the last sync interval; a torn frame is skipped and counted; the next start appends cleanly |
| graceful shutdown under load | records = requests, exactly |
| a slow and a full disk (a fault writer) | admission turns 503 while the backlog is over the bound, back to 200 after; no record lost; nothing counted as dropped |
| two processes, one directory (rolling restart) | no frame broken or interleaved (BUG-34) |
| plaintext never on disk | a test greps every segment for the request's prompt and key: absent |
| round trip | `tracerctl journal read` gives back exactly what was written, for streams, non-streams, refusals, cancels |
| fuzz the reader | any bytes: an error, never a panic or a wrong record |
| E11 | added latency (target: none measurable at p50, < 0.1 ms p99) and throughput with the journal on and off, at E1's rate; disk bytes per request |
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
| R-b every holding ends without its holder | a backlog drains or the door stays shut; a torn frame is skipped | every wait ends at its deadline |
| R-c the store is the truth | "written" counts only synced frames | the place's rest is the truth; the queue only remembers who waits |
| R-d unknown falls to the safe side | disk unknown → stop taking requests, never drop | no known end in time → 503 now |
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

## 5. Decisions for the owner

| Id | Question | Proposal |
|---|---|---|
| J1 | the loss window on kill -9 (fsync interval) | 200 ms; 0 would add an fsync to every answer's end |
| J2 | retention (O-7) | 30 days, then deleted |
| J3 | what is recorded besides the body and the answer | client IP and user agent yes (abuse evidence); other headers no |
| J4 | when the journal cannot keep up | 503 for new requests (proposed), or drop with a counter |
| J5 | the encryption key | one key from an environment variable; rotation later |
| Q1 | longest wait in the queue | 10 s, never past the client's own deadline |
| Q2 | a per-channel concurrency limit now | later: no provider in use states one |
| Q3 | bounds | 8 waiters per key, 1,000 per model |
