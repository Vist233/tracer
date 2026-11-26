# Step 4: accounts, limits, balances (plan, 2026-11-25; design adopted 2026-11-26, §11)

**§11 is the design (D-58). §2–§8 are the earlier per-request plan, kept for the reasoning; where they differ, §11 wins.**

**D-55: this is v1 and v2 of execution-plan.md §8. Redis stays (limits), PostgreSQL holds the money, the REST admin API is in v1, the salt stays. Where §1, §4 and §7 below say "limits in memory" or "no admin API", the memory version is the fallback when Redis is down, and the command line is a client of the API.**

Plan only; nothing here is built. The owner decides §9. Replaces the step 4.1–4.3 sketches of execution-plan.md where they differ. GPUs are deferred (D-53), so the scarce things are **provider money** and **provider rate**.

## 1. The root

Public use means strangers spend our money. Three questions, three mechanisms, and they must not be mixed:

| Question | Protects | Mechanism | Must be | When its store is down |
|---|---|---|---|---|
| Who is it? | everything else | key | exact | keep the last known keys (a revocation may be late) |
| How fast? | the provider's rate limits, other users | limits | roughly right | local state, nothing to lose |
| How much in total? | our money | balance | **never wrong** | refuse (fail closed) |

Only the third needs a database on the request path. Limits that are a little wrong cost nothing; a balance that is a little wrong is a bug. So: **limits in memory, money in PostgreSQL**. That answers O-21 for one
instance: no Redis is needed for correctness. Redis stays as a measured alternative (E7, E8) because it is a learning goal (D-18), after the simple thing works.

## 2. Is a database call per request affordable?

Arithmetic first. A request lasts 1–100 s and its first content takes about 1.7 s at our provider. Two short transactions (reserve, settle) cost about 1–2 ms each on a local PostgreSQL (assumption, measured in E7):
**0.1% of the wait**. Throughput: different accounts do not contend; one hot account is serialised by its row, about 1 ÷ commit time ≈ several hundred per second (assumption), more than one account will ever get from one provider plan.
So the row lock is not just the baseline; until E7 says otherwise it is the right production choice. The rule "no database I/O on the hot path" has this one exception, already written down (module-design M10).

## 3. Money: one equation

```
available = balance − held           always ≥ 0 at the moment of a reservation
balance   = sum of entries           always
held      = sum of open holds        always
```

```
reserve(request, worst) : available ≥ worst ?  held += worst, hold row      : 402
settle(request, actual) : hold row deleted, held −= worst, balance −= actual, entry row   (exactly once)
```

| Rule | Why | Enforced by |
|---|---|---|
| worst = input estimate (bytes ÷ 3.8) × input price + output cap × output price | the final cost cannot exceed it | `max_tokens` set or lowered by us when absent (a cap per model) |
| reserve is one conditional `UPDATE` | check-then-act loses under concurrency (BUG-23's family) | `WHERE balance - held >= $1` |
| settle is idempotent | the request id is the hold's primary key; a deleted hold cannot be settled again | `DELETE … RETURNING` in the same statement |
| integers, micro-dollars | no rounding drift; round up per request | `bigint` |
| the database refuses nonsense | a bug in Go must not become money | `CHECK (held >= 0)`, unique keys, foreign keys |
| the price is fixed at reservation | a price change in mid-request must not matter | price id in the hold |
| settle does not depend on the client | a disconnect cancels its context, not the settlement | own context with its own deadline |

```sql
-- reserve: one round trip
WITH a AS (
  UPDATE accounts SET held = held + $2 WHERE id = $1 AND NOT frozen AND balance - held >= $2 RETURNING id)
INSERT INTO holds (request_id, account_id, key_id, amount, price_id) SELECT $3, id, $4, $2, $5 FROM a;

-- settle: one round trip, twice is the same as once
WITH h AS (DELETE FROM holds WHERE request_id = $1 RETURNING account_id, amount),
     a AS (UPDATE accounts SET held = held - h.amount, balance = balance - $2 FROM h WHERE accounts.id = h.account_id)
INSERT INTO entries (request_id, account_id, kind, amount, detail) SELECT $1, account_id, 'charge', -$2, $3 FROM h;
```

**What the client pays**: what the provider reported (D-51). Nothing reported and the client left: the estimate in the client's favour (D-43). A failed attempt: nothing.
**What we pay**: a second ledger, one row per *attempt* (channel, tokens, cost), because a retry may cost us twice and the client once. The difference is the margin, and it is visible.

### When things die

| Event | What happens | Who pays |
|---|---|---|
| gateway killed while streaming | the hold row stays; at start, holds older than the longest request are released and reported | we do, bounded by requests open at the crash |
| PostgreSQL down at reserve | 503, nothing is sent | nobody |
| PostgreSQL down at settle | retried in memory with backoff; on shutdown written to a local outbox file, replayed at start; the hold keeps the money safe meanwhile | nobody |
| the provider produced more than the cap | charged as reported, balance may go below zero by that much; the next reservation is refused | the client, and an alarm |

No outbox on the normal path: the hold in the database already is the durable intent.

## 4. Limits

Per key, and per key and model (D-51): requests per minute, tokens per minute, open requests. Token bucket; the state is three numbers and a time under **one lock per key**, because "all or none" over several limits is
several fields that change together (the lesson of BUG-23).

- **Tokens per minute may go into debt.** Before sending we know the input roughly and the output not at all. Reserving `max_tokens` would let one 32K request block a key for minutes; reserving nothing lets a burst through.
  Take the input estimate now, the real output at the end; a bucket below zero refuses until it has refilled. Overshoot is bounded by *open requests × output cap*, and money is protected elsewhere.
- Open requests are given back by the same finalizer as everything else, exactly once.
- Headers: `x-ratelimit-limit/remaining/reset-*`, `Retry-After`. 429 `rate_limited`.
- Limits absent = infinity, **except** for public accounts, where the command that creates the key requires them.

## 5. Who

- Key: `sk-` + 43 characters (256 random bits). Stored: SHA-256 and an 8-character prefix. A slow password hash is not needed: there is nothing to guess in 256 bits.
- Lookup: a map in an immutable snapshot (`atomic.Pointer`, the same pattern as the channel table), reloaded every 5 s. Revocation takes effect within 5 s.
- **Before the body is read.** Today the server reads up to 8 MB before anything else; a stranger without a key could fill the 256 MB body budget. The header is enough to refuse.
- A key carries: account, allowed models, granted channels (plan channels, D-48), limits, expiry.
- `dispatch` gets one new reason for an infeasible row: `not granted`. Nothing else changes there.

## 6. Cache isolation (launch gate)

A salt per account, from a keyed hash of the account id: `user_id` at DeepSeek, `cache_salt` on vLLM; at Command Code `user_id` had no effect, so a short salt at the very front of the prompt. That is the one place where we
change message bytes, so it is a rule of the profile (`salt: prefix`) and off for accounts marked as the owner's. Proven by a live test: two accounts, same prompt, the second reports 0 cached tokens.

## 7. Modules and files

| Module | One job | Hides | Imports |
|---|---|---|---|
| `store` | SQL and migrations | pgx, retries, statements | – |
| `auth` | header → principal | key format, snapshot, reload | store (through a small port) |
| `limit` | may this key go now | buckets, locks | – (leaf, pure with a clock) |
| `money` | reserve and settle | prices, worst case, idempotency, outbox | store (through a small port) |
| `cmd/tracerctl` | accounts, keys, credit, prices, report | – | store |

Pipeline: `auth` (in the server, before the body) → parse → `limit` → `money` → dispatch. Each takes, registers its give-back, and only then can something fail. A refusal later gives everything back in reverse order.

Four small modules, no admin HTTP API yet: a command-line tool on the server is enough for one owner, and a listener that does not exist cannot be attacked (the REST API stays planned, D-33).

## 8. Steps and proofs

| Step | Build | Proof |
|---|---|---|
| 4.1 | `store`, migrations, `auth` before the body, `tracerctl account/key`, grants; own container `tracer-postgres` | migrations up and down; revoke ≤ 5 s; no key in any output (grep); 10,000 wrong keys cost no body memory; key snapshot swapped under load |
| 4.2 | `limit` | **every interleaving** as for `capacity`; 500 users on one key never above RPM; debt bounded as computed; E8 part 1 |
| 4.3 | `money`, prices, two ledgers, output cap, outbox | 500 users on one account with money for 100: exactly 100 answered, balance exactly 0; settle twice; kill −9 in the middle, then the three equations hold; PostgreSQL stopped and started under load; billed = the mock's own count |
| 4.4 | salt, launch gate test, `max_tokens` cap, `/v1/models` per key | the launch gate as one test: a public address starts only when all of it is there |
| 4.5 | deploy basics (service file, Cloudflare origin, backup and restore drill) | restore on an empty machine, equations hold |
| 4.6 | E7: row lock against Redis script against local lease; E8 part 2 | the table for the scorecard; decide whether anything beats the row lock by enough |

Tests join both processes: user races and equations in `check`, kill −9, database outages and E7/E8 in `release`.

## 9. Decisions for the owner

| # | Question | Recommendation | Why |
|---|---|---|---|
| P4-1 | ~~`pgx` (v1) and `go-redis` (v2) must be downloaded~~ decided: yes (D-57) | yes to both | dependencies decided in D-32, scope in D-55; the download itself needs a yes. Images `postgres:18`, `redis:7.4` are already here |
| P4-2 | ~~PostgreSQL only, Redis as an experiment~~ | decided (D-55): Redis for limits from v2, local fallback | |
| P4-3 | authenticate before reading the body | yes | §5; changes the order in controls.md §2 |
| P4-4 | TPM may go into debt | yes | §4 |
| P4-5 | crash: release old holds (we pay) or charge the estimate (client pays) | release | a client must not pay for our crash |
| P4-6 | prices: pass the provider's list price through, or a margin | list price (D-23) | no margin to defend; the second ledger shows the truth |
| P4-7 | output cap when the client sets none | 4,096, per model | without a cap the worst case is unbounded |
| P4-8 | ~~thinking off by default also for APIs (D-24)?~~ decided and built: yes (D-57, BUG-31) | yes, `default: "off"` in the profile | D-24 says off by default; it is also money |
| P4-9 | the salt for Command Code changes the prompt by a few tokens | yes for public accounts, no for the owner's | without it customers can probe each other's cache |
| P4-10 | limits and money by **escrow** (§10): decisions in memory, Redis and PostgreSQL only in the background, by blocks | yes, measured before it is final (E7/E8 step 0) | the gateway's own time is 0.12–0.18 ms and the added-latency target is already missed (OPT-5); one round trip per request costs 2–40 times the 0.05 ms left |

## 10. Proposal P4-10: escrow, from the measured numbers (2026-11-26)

Supersedes the per-request statements of §2–§4 if accepted. Picture and every statement: the data-flow artifact (owner's).

**Measured** (scorecard §1.2, benchmarks): own time 0.12–0.18 ms per request; added time to first content 0.42–0.73 ms p50 against a target of 0.5; 2,000 requests/s on two cores; reserve and give back in memory 47 ns (290 ns with 8 cores on one place).
**Measured 2026-11-26** (`tools/storebench`, laptop, Docker containers `tracer-redis` and `tracer-postgres` with fsync on; `bin/storebench-1.md`; it overlapped the end of a release run, so treat the tails as rough):

| Store, operation | 1 caller p50 / p99 | 16 callers p50 / p99 | 64 callers p50 / p99 | per second at 64 |
|---|---|---|---|---|
| Redis Lua, six budgets of one key | 0.18 / 0.45 ms | 0.77 / 2.2 ms | 1.5 / 10.2 ms | 36,100 |
| PostgreSQL reserve, **one hot account** | 0.48 / 0.85 ms | 2.1 / 16.7 ms | 12.8 / 87.5 ms | 3,410 |
| PostgreSQL reserve, a different account each | 0.23 / 0.36 ms | 0.88 / 1.6 ms | 2.1 / 20.8 ms | 22,000 |
| PostgreSQL flush of 1,000 entries in one statement | 4.8 / 6.4 ms | | | 200,000 entries |

Against the 0.05 ms budget: one Redis round trip is 3.6× over it alone, one PostgreSQL reserve 10× over it with one caller and 250× (p50) to 1,750× (p99) with 64 callers on the owner's account; the row lock serialises one account at about 3,400 a second. A batched flush costs 5 µs per entry. **P4-10 holds with the measured numbers: blocks for limits, leases for money.**

**Budget**: at most 0.05 ms on the request path for limits and money together, and 2,000 requests/s on **one** account (the owner's agents).

| Way | On the request path | One account | Errors | Verdict |
|---|---|---|---|---|
| A: Redis per request, PostgreSQL per request | 1.1–2.3 ms | 500–1,000/s (row lock held through the commit) | none | fails both |
| B: balance in Redis, written back later | 0.1–0.3 ms | tens of thousands/s | lost writes are wrong forever; two truths | fails |
| C: escrow: blocks from Redis and PostgreSQL, each request charged in memory, blocks topped up and entries written in the background | 0.05–0.3 µs | millions/s; PostgreSQL writes do not grow with requests | ledger in PostgreSQL; a crash loses at most about 1 s of charges (we pay) | passes |

C becomes A when a block shrinks to one request's worst case, so it is exact when little is left (O'Neil, *The Escrow Transactional Method*, 1986).

**One mechanism, five budgets.** Limits and money are the same operation: reserve the worst case, settle the actual. They differ in how the budget comes back (time for limits, only credits for money) and in **how long an error lives** (one window for limits, forever for money). That decides the store: Redis may lose a write, the ledger may not.

| Budget | Global store | Block |
|---|---|---|
| requests/min, tokens/min (key; key and model) | Redis hash, refilled by time; tokens may go into debt | remaining ÷ (4 × instances), at least 1 |
| open requests (key; key and model) | Redis hash of slots per instance, void when the instance's heartbeat (15 s) expires | same |
| balance (account) | PostgreSQL `leases` row per (account, instance, boot); `held` covers it | available ÷ 4, at least one worst case, at most a cap |

Background only: top up a block at half (Redis `grant`, PostgreSQL lease), write entries once a second in one statement (`INSERT … ON CONFLICT DO NOTHING`, only inserted rows are charged, so a replay charges nothing), snapshot every 5 s, give blocks back after 30 s idle and at shutdown, release this instance's leases of an earlier boot at start.
A request waits on the network only when its block is empty and the top-up is still out; then it behaves as A.

**Faults**: Redis down: nothing until the local block is spent, then local limits (total ÷ instances). PostgreSQL down: service goes on while the lease lasts (the money is already held), entries queue, then 503. Crash: the lease is released at the next start; at most about 1 s of charges is lost.

**Proofs**: E7/E8 step 0 measure the two round trips; E7 runs A, B and C (500 users, money for 100: C exactly 100 and balance 0; added latency < 0.05 ms; kill −9, then the equations hold; how much B lost); E8 runs two instances (local only about 1,200 of 600, Redis by blocks ≤ 600 + 2 blocks); E1 again with limits and money on (< 0.05 ms more).
If step 0 shows a Redis round trip far below 0.05 ms, limits may use blocks of 1 (per request) without a code change. Money uses leases in any case: a commit waits for an fsync.

## 11. The adopted design (D-58, 2026-11-26)

Derived from the flow of one request, each unit processed once, and from P4-10 (escrow). Redis is optional.

```
header → auth (memory, once) → body, parse (once) → admit: one call takes every budget (memory)
       → dispatch, relay → end: one call settles every budget (memory) → entry queued (once) → flushed each second (once)
```

### Modules: one reason to change each

| Module | Interface | Hides | Imports |
|---|---|---|---|
| `store` | named operations: snapshot, lease top-up, flush, give back, start-up release, admin writes; a limits source when Redis is configured | pgx, go-redis, SQL, Lua, migrations, retries. **Redis appears only here** | `budget` (implements its `Source`) |
| `auth` | `Who(header) → principal or refusal` | key format, SHA-256, snapshot, reload every 5 s | – (a snapshot is handed to it) |
| `budget` | `Take(principal, model, estimate) → ticket or refusal`; `ticket.Settle(usage)`; the admit stage | escrow blocks, block size, debt, worst case, prices, entries | `reqctx`, `clock`; defines `Source` |
| `admin` | REST API; `cmd/tracerctl` is its client | authentication, audit | `store` |

`limit` and `money` of §7 are **one** module: both reserve the worst case and settle the actual, so the mechanism is written and enumerated once, the request path has one admit stage and one give-back, and "limits taken, money not" cannot happen.

### One mechanism, three sources

| Budget | Global source | Without Redis |
|---|---|---|
| balance | PostgreSQL lease (always) | the same |
| requests/min, tokens/min, open requests | Redis (optional) | a memory source: limits per instance |

So: **without Redis limits count per gateway instance; with Redis they are global. Money is global either way.**

### Scaling out

An identity per process (instance name from the configuration, a random boot id per start; leases belong to it); shared files that processes do not break (BUG-34); money in PostgreSQL, limits optionally in Redis; channel rests stay per instance (N instances send at most N probes); a balancer in front (deployment, not code).

### Removed from the earlier plan

| Removed | Why |
|---|---|
| three billing strategies and a `Strategy` interface | escrow is the design; per-request writes are block size 1 of the same code; money in Redis exists only in `tools/storebench` as a comparison |
| a local outbox file for failed settles | the lease already holds the money in PostgreSQL; PostgreSQL down at shutdown loses at most the unflushed charges (we pay, reported) |
| separate `limit` and `money` stages | one admit stage |
| the exception "database I/O on the hot path for billing" (module-design M10) | there is none now |

New settings: three (PostgreSQL URL, Redis URL optional, instance name).

### Changes to what exists

`server` calls `auth` before reading the body (P4-3); `reqctx` gets a principal; `dispatch` gets one more infeasible reason, `not granted`; a missing `max_tokens` is set to the model's output cap by the profile's existing default rule, because the worst case needs it.

### Steps, each built then tested, each measured (§12)

| Step | Build | Proof |
|---|---|---|
| v1.1 | `store` with PostgreSQL only: migrations, accounts, keys, prices, audit; instance identity | migrations up and down on `tracer-postgres`; snapshot query; statements idempotent |
| v1.2 | `auth` before the body | revoke within 5 s; 10,000 wrong keys read no body; lookup cost |
| v1.3 | `admin` and `tracerctl` | every write audited in its transaction; no key in any output |
| v2a | `budget` with the PostgreSQL lease and the memory source | every interleaving; 500 users, money for 100: exactly 100, balance 0; kill −9, then the three equations; E1 with it on and off |
| v2b | optional Redis source | Lua and Go on the same random sequence; E8 with and without Redis |
| scale | two gateways on one PostgreSQL | money for 100 shared by two: exactly 100 in total; N instances send at most N probes |

## 12. Step ledger: what each step costs and what it buys (rule: measured, then judged)

Every step records four numbers and one judgement before it is committed: **speed** (ns per operation, allocations, from benchmarks), **time on the request path** (added per request, p50/p99), **memory** (per request and fixed), **the guarantee bought**, and **worth it?** (the guarantee against the cost; a step that costs more than the 0.05 ms budget of §10 on the request path must say why).

| Step | Speed | On the request path | Memory | Guarantee | Worth it? |
|---|---|---|---|---|---|
| v1.1 | snapshot of 10,000 keys and 20 prices: 11 ms, 70K allocations, 12.9 MB garbage per reload (every 5 s: 0.2% of one core, 2.6 MB/s); migrations up and down in 60 ms | **0**: not on the request path | 248 bytes held per key (2.5 MB for 10,000) | the schema refuses negative holds, bad hashes, unknown accounts, negative prices; one migration step at a time under an advisory lock, so processes starting together never collide (two bugs found by the tests and fixed before commit); keys and prices read in one repeatable-read transaction | yes: no cost on the request path; an incremental snapshot (only changed rows) would cut the 11 ms but is not needed below about 100,000 keys (recorded, not built) |
| v1.2 | `Who`: 92 ns, 1 allocation (48 B), the same for a right and a wrong key (nothing to learn from timing); a refused request 139–143 µs end to end, its connection closed | **+92 ns** per request (0.2% of the 0.05 ms budget) | 214 bytes per key in the table; a refused request holds **no body bytes** (8 MB announced, never read) | a stranger without a key costs a header parse and a hash, never body memory (P4-3); a new key works and a revoked one stops within one reload (measured 91–114 ms at a 100 ms reload; 5 s in production); keys expire per request, not per reload; the last good keys stay when a reload fails | yes: under 0.1 µs for the end of an 8 MB-per-stranger hole. Proven to matter: with the key check after the body read, `TestAWrongKeyReadsNoBody` fails (408 after the body timeout) |
| v1.3 | one audited write (create a key over HTTP): 0.73 ms, 188 allocations | **0**: the admin API listens on the loopback admin address only (404 on the public one, tested) | nothing held | every change and its audit row are one transaction, so a failed change leaves no row (tested); a key is generated with 256 random bits and shown once: it is in no list, no audit row, no table and no log file (tested by searching all of them); duplicate names, unknown accounts, negative prices refused with a clear status (409, 400); `tracerctl` maps each command to one API call (tested) | yes: no cost to requests; one setting (`store.admin_token_env`, at least 32 characters) |
| v2a-1 (store) | lease top-up 0.25 ms (10 allocations); one charge and one attempt 13 µs each in a batch of 1,000 (a busy second costs one statement of 13 ms) | **0**: in the background | nothing held | three equations hold after every statement (tested after each: balance = entries, held = leases); 50 grants from 5 instances at once never hold more than the balance; a repeated flush charges nothing (request id unique); an overshoot is booked exactly (balance pays all, held only what the lease covered); a killed process's lease comes back at its next start, another instance's stays; no `GREATEST(…, 0)` anywhere, so a broken equation fails instead of hiding | yes: the request path does not see it; PostgreSQL writes grow with money, not with requests |
| v2a-1 + BUG-36 (heartbeat) | a grant that also beats 0.32 ms (was 0.25); a beat every 10 s; releasing the dead is one statement | **0** | one row per process | a machine gone for good gives its money back within a minute, done by any other process; a live process is never released; a cut-off process that flushes late keeps the equations | yes |
| BUG-37, BUG-38 (review) | a failed grant also marks the account and reports what others hold, in the same statement; every money statement takes one more lock statement first (two round trips, in the background) | **0** | nothing | money in an idle lease reaches a process that needs it within a second; only silence releases a lease; a dead process cannot revive; no deadlock (4 processes, mixed statements, 10 runs); a charge cannot add money; a retried credit counts once | yes: all in the background; one rule fewer than before |
| v2a-2 (budget) | `Take`+`Settle` 0.37 µs, 7 allocations (limits); 1.19 µs, 26 allocations (money, flush included); one grant 0.32 ms, one flush of 1,000 charges ~45 µs per entry, both in the background | **+3.0–3.5 µs** at the median end to end (keys, limits and money on vs a gateway without a store; `TestBudgetLatencyWithTheDatabase`); 7% of the 0.05 ms budget | a wallet per active account (a few hundred bytes), a limiter per key and limit; forgotten after 30 s idle (wallets) and 10 min (limiters) | money for exactly 100 → exactly 100 answered (in process and in containers); every answered request charged once through a PostgreSQL outage; 402 only when a grant found nothing free; 503 when PostgreSQL was unreachable for 30 s; the output cap reaches the upstream (BUG-54); 23/23 mutations caught | yes |
| v2b (Redis) | one Lua round trip 0.18 ms (1 caller); taken once per block (a tenth of the limit) and per request only for keys with a concurrency limit | **0** without a concurrency limit, except when a block runs out (amortised: 0.018 ms per request at a block of 10) | one hash per limit, one sorted set per concurrency limit in Redis | limits global across gateways and never above the limit (blocks taken before spent); Redis down: counted per gateway, nothing refused (1,864 of 1,864 answered in the test) | yes, only with two or more gateways |
| scale | nothing new on the request path; blocks are a quarter of the free money, at least $0.1 (D-64) | 0 | one row per process | two gateways share money exactly; kill -9: the other serves at once, the dead one's lease returns in ~60 s; the same in Docker compose (`make deploy-test`) | yes |
| admin gaps (`gaps-admin`) | reads are one indexed query each (`entries (account_id, id)`, migration 5); a debit is one audited transaction like a credit | **0**: admin listener and scrape time only | nothing held | D-59 admin mode completed: `GET /admin/prices`; `POST /admin/accounts/{id}/debit` (same id rules as a credit, R4; at most balance − held, so held money of open leases is never taken; audited in the same transaction; eight debits at once never take more than is free); `GET /admin/accounts/{id}/entries` (newest first, pages of at most 1,000 by `before`); `GET /admin/usage` (charges per model from the entries, per account or all, `since`; free models write no entry, so they do not appear; per key is not recorded); `GET /admin/channels` (places, in flight, requests, rest until; never the address or key); `tracer_places_resting`; `tracerctl` commands for each | yes: the plan's v1/v2 admin reads and D-59's debit, no new table |

## 13. Plan from here (2026-11-26)

Order: small defects first, then v1 complete, then `budget`, then the optional Redis source, then scaling out and deployment. Each step: a test that fails first where it is a defect (D-56), built, tested, measured in §12, committed. No step adds a module beyond D-58.

| Step | What | Done when | Size |
|---|---|---|---|
| A1 | `failover` pass mark from the rule: a channel rests after failures over 5 s, so at 200/s for 60 s about 5–6 s of double sends is the design: 1 + 6 × 200 ÷ 12,000 = 1.10 → mark 1.12, the derivation beside it | the experiment passes on the fixed code (Colab 2 and local) | minutes |
| A2 | record every run: Colab 1 (2505b56, done), Colab 2 (bdbea2c), local release, `check` and stress on the branch; stop Colab 2 | scorecard §1.3/§1.4 and bugs.md updated | an hour |
| A3 | **Done (2026-11-26)**: v1 complete: (a) launch gate: a public address is allowed when the store is configured (`TestLaunchGateAllowsPublicWithStore`); (b) `/v1/models` needs a key and lists the key's models (BUG-40); (c) a key's models and granted channels are enforced (BUG-39) | three tests that failed first | half a day |
| B0 | **D-62 details in §14** (six rules, failures, tests); write order: store returns leases → bucket → block → budget → stage → sync → wiring → Redis → scale-out → salt | | |
| B1 | `budget/bucket.go`: token bucket, pure, clock passed in, debt allowed | every interleaving; mutations (**done 2026-11-26**: the money protocol's exhaustive test covers wallet, loop and store together, `interleave_test.go`; limits are covered by race tests with real goroutines, `race_test.go`) | |
| B2 | `budget/wallet.go`: one account's lease in memory: reserve worst, settle actual, queue the charge; refuse when the last successful beat is older than 30 s | interleavings; mutations; stop-on-stale test | |
| B3 | `budget/budget.go`: `Take` (key, key+model, money; all or nothing) and `Settle` (once); limits parsed at snapshot load (D-59 defaults) | user races; nothing left over | |
| B4 | `budget/stage.go`: admit stage: input estimate, price (none = free), `max_tokens` cap from the model's price row; 429 with `Retry-After`, 402, "wait" when money is in other leases (BUG-37) | end to end | |
| B5 | `budget/sync.go`: one loop: top up at half, flush each second, beat each 10 s, give back what is wanted, return after 30 s idle, release the dead; give back all at shutdown | with the database: 500 users, money for 100 → exactly 100 and balance 0; kill −9 → three equations; database stopped and started under load | about step 3.1's size for B1–B5 |
| B6 | measure: E1 with `budget` on and off (< 0.05 ms apart); E7 (per-request writes, Redis balances in storebench, escrow) | §12 rows | |
| C1 | optional Redis: `store/redis.go` + `store/limits.lua` implement `Source`; on with `store.redis_env`, off without (memory source); Lua and Go on the same random sequence | equal results; E8 (two gateways: local about 2× the limit, Redis at most limit + 2 blocks) | a day |
| D1 | scaling out with the budget: two gateways share money for 100 → exactly 100 in total; N gateways send at most N probes; rolling restart with open requests and leases | tests with real processes | half a day |
| E1 | deploy for the owner (needs the owner's go-ahead to touch the server): service file, Cloudflare origin, environment, `make stores` equivalent, backup and restore drill | restore on an empty machine, equations hold | a day |
| F1 | **dropped (D-63: no cache salt)**; the launch gate as one test stays | | live test: two accounts, same prompt, the second sees 0 cached tokens | half a day |
| later | v3 (D-60): full journal and a simple fair queue; abuse detection and leak prevention after it; v4 (comparison with new-api, soak, 8-hour open run); the suspected defect of bugs.md (a 400 ends a probe's rest) waits for a real limit answer from Command Code | | |

Online: after A3 + E1 for the owner alone; after B + F1 for invited people; after v3 for strangers.


## 14. Budget, Redis and scale-out in detail (D-62, 2026-11-26; the salt was dropped by D-63)

Agreed with the owner before any code. Derived from two principles: **each unit is processed once**, and **how long an error lives decides where the state lives and what happens when it is unknown**.

### 14.1 Six rules that answer every case below

| Rule | Content | From |
|---|---|---|
| **R-a numbered, repeatable** | every unit has an id (request id, credit id); every write to a store is keyed by it, so doing it twice changes nothing | once: networks and crashes cause retries, so "once" is implemented as "repeat is harmless" |
| **R-b every holding ends without its holder** | leases end after 1 min of silence; a concurrency slot ends at its request's own deadline (`stream_total` / `non_stream_total`, which the gateway enforces); local blocks stop being spent when the last successful beat is older than 30 s; tokens end by being spent | a process can vanish at any moment |
| **R-c the store is the truth, memory a cache** | a wallet keeps three facts: the lease PostgreSQL says it holds, `reserved` (worst cases of open requests), `pending` (settled, not yet flushed). **available = lease − reserved − pending, computed, never accumulated**; every answer from PostgreSQL resets `lease` | one source per fact; accumulated counters drift, computed ones do not |
| **R-d unknown falls to the safe side** | money unknown → refuse; limits unknown → count per instance; a lost reply counts as "taken" (only fewer admitted) and is given back later by id | a money error is forever, a limit error lasts one window |
| **R-e time from the owner of the state** | leases and beats: PostgreSQL `now()`; buckets and slots: Redis `TIME`; durations inside a process: the monotonic clock. A gateway's wall clock never decides anything shared | clocks of several machines disagree |
| **R-f decide once, settle once, one writer** | admission makes a ticket (price, buckets, worst case) that is never re-decided; only the one sync loop talks to PostgreSQL about money; requests touch only memory (a mutex per account) | once; one writer has no write conflicts |

Consequences, simpler than the first plan: no generation numbers on wallets (dropping blocks after `fresh` or a failed beat is "lease := what PostgreSQL said"; old tickets only lower `reserved`); every money statement returns the lease it leaves (R-c covers lost replies); one fault proxy cuts a connection after the server committed and before the reply arrives, for PostgreSQL and Redis alike; slots need no renewal.

### 14.2 Owner's decisions (D-62)

| Question | Decision |
|---|---|
| per-key concurrency with several gateways | **global** when Redis is on: a sorted set per key, member = request id, score = the request's own deadline from Redis `TIME`; acquire is idempotent by id; per instance without Redis or while it is down. Only keys with a concurrency limit pay the Redis round trip (D-59: none by default) |
| rpm / tpm with several gateways | **global** when Redis is on, by blocks from a Redis token bucket (one Lua script); never more than the limit in total, fewer by at most instances × block; the request path does not touch Redis unless a block runs out |
| Redis down | count per instance; a call that fails or takes over 50 ms uses the local count and marks Redis down for 1 s; a metric and a log line |
| cache salt | **none** (D-63) |
| deployment | none now; the deployment test is local Docker compose (D-61) |

### 14.3 Along the flow: what can go wrong, the simplest answer, the test

| Stage | Case | Answer | Test |
|---|---|---|---|
| admit | first request of an account in this process | the request asks the sync loop and waits up to 2 s; concurrent first requests of one account share **one** grant; timeout → 503 with Retry-After | 100 at once → one Grant |
| admit | balance below the worst case (input + `max_tokens`) | 402, saying a lower `max_tokens` would pass (R-d) | unit |
| admit | `max_tokens` missing or above the model's cap | set to / capped at the price row's `max_output` | unit |
| admit | one request needs more tokens than the tpm limit | 400 with the reason, not a 429 to retry forever | unit |
| admit | no price for the model | free, no wallet (D-59) | unit |
| admit | limits taken, money refused | one `Take`: all or nothing | interleavings |
| relay | retries over channels | one `Take` and one settle per request; attempts recorded apart | end to end |
| settle | client gone or stream cut: no usage | estimated (D-43), settled once | end to end |
| settle | panic, double call | settle runs from `OnFinish`, once | mutation |
| settle | actual above reserved | debt, taken from the next block | unit |
| settle | overflow | prices ≤ 1e10 micro-dollars per million (admin check), tokens ≤ 1e7; rounding up, once per request | boundary |
| reload | price, key, account frozen, limits change mid-request | the ticket keeps what it was admitted with; the next request sees the new snapshot | unit |

### 14.4 Middleware failures

| Store | Case | Answer | Test |
|---|---|---|---|
| PostgreSQL | down at start | refuse to start (as now) | exists |
| PostgreSQL | down while serving | last keys stay; local leases are spent while the beat is fresh; **after 30 s without a successful beat, paid requests are refused** (this alone bounds the unflushed queue to 30 s of traffic) | stop and start `tracer-postgres` under load: refusals after 30 s, recovery, every charge written once, three equations |
| PostgreSQL | slow | every statement has a timeout; a timed-out statement that committed changes nothing when repeated (R-a) | fault proxy with delay |
| PostgreSQL | committed, reply lost | Flush: the repeat inserts nothing; Grant: a bigger lease in PostgreSQL (money held, never lost); give-backs return at most the lease; the returned lease resets memory (R-c) | fault proxy cuts after commit, for each statement |
| Redis | down | local count, 1 s mark, metric | stop and start `tracer-redis` under load |
| Redis | back up | requests admitted locally are not in Redis: more admitted for at most their deadlines | measured in the same test, bound checked |
| Redis | reply lost: block / slot acquire / release | taken (fewer admitted) / retried with the same id / retried, at worst ends at the deadline | fault proxy |
| Redis | failover loses writes; eviction | self-healing limit errors; a warning at start unless `maxmemory-policy` is `noeviction` | documented; unit |
| Redis | clocks | all expiry in Lua from `TIME` | two gateways with different fake clocks agree |
| Redis | Lua and Go differ | the same random sequence through both | equivalence test |

### 14.5 Our own errors

| Bug | Guard |
|---|---|
| available kept by accumulation | mutation: accumulate instead of compute |
| `fresh` / a failed beat ignored | mutation |
| a lost reply treated as "not taken" | mutation |
| the wall clock | static rule (exists) |
| PostgreSQL touched outside the sync loop | static rules: money SQL only in `store` under `locked`; in `budget` only `sync.go` starts a goroutine |
| settle twice or never | user races: nothing left after every request |
| reservations leak | every test ends with `reserved == 0` |

### 14.6 Shared state, the five questions

| State | Writers | Protection |
|---|---|---|
| account wallet (lease, reserved, pending) | requests and the sync loop | one mutex per account, a few instructions; `lease` written only by the sync loop |
| a key's bucket | requests and the sync loop (top-up) | one mutex per bucket |
| concurrency slots | requests, in Redis | atomic Lua; no local copy |
| unflushed queue | requests append, the loop takes | one mutex, the slice is swapped |

### 14.7 Tests by gate

| Gate | New |
|---|---|
| `check` | bucket and wallet with a fake clock; interleavings to depth 7; six mutations; user races; store tests with the fault proxy; Lua against Go (when `tracer-redis` runs) |
| `release` | interleavings to depth 11; PostgreSQL and Redis stopped and started under load; two gateways, money for 100 → exactly 100; kill −9 → equations, leases back within a minute; rolling restart |
| experiments | E1 budget on vs off (< 0.05 ms); E7 three ways to charge; E8 two gateways: about 2× the limit without Redis, never above it with Redis |
| deployment test | Docker compose: two gateways, PostgreSQL, Redis; the stop/start and shared-money runs again |

### 14.8 Code

`budget`: `bucket.go` (token bucket), `block.go` (one held amount spent locally, computed availability; the money wallet and the limit blocks), `budget.go` (`Take`, `Settle`), `stage.go` (admit stage), `sync.go` (the one loop: merged grants, flush, beat, give back, release the dead). `store`: money statements return the lease; `redis.go` and `limits.lua` (take a block; acquire or release a slot). A fault proxy for tests. No new module.
