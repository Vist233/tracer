# Step 4: accounts, limits, balances (plan, 2026-11-25)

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
| `cmd/gatewayctl` | accounts, keys, credit, prices, report | – | store |

Pipeline: `auth` (in the server, before the body) → parse → `limit` → `money` → dispatch. Each takes, registers its give-back, and only then can something fail. A refusal later gives everything back in reverse order.

Four small modules, no admin HTTP API yet: a command-line tool on the server is enough for one owner, and a listener that does not exist cannot be attacked (the REST API stays planned, D-33).

## 8. Steps and proofs

| Step | Build | Proof |
|---|---|---|
| 4.1 | `store`, migrations, `auth` before the body, `gatewayctl account/key`, grants; own container `llmgw-postgres` | migrations up and down; revoke ≤ 5 s; no key in any output (grep); 10,000 wrong keys cost no body memory; key snapshot swapped under load |
| 4.2 | `limit` | **every interleaving** as for `capacity`; 500 users on one key never above RPM; debt bounded as computed; E8 part 1 |
| 4.3 | `money`, prices, two ledgers, output cap, outbox | 500 users on one account with money for 100: exactly 100 answered, balance exactly 0; settle twice; kill −9 in the middle, then the three equations hold; PostgreSQL stopped and started under load; billed = the mock's own count |
| 4.4 | salt, launch gate test, `max_tokens` cap, `/v1/models` per key | the launch gate as one test: a public address starts only when all of it is there |
| 4.5 | deploy basics (service file, Cloudflare origin, backup and restore drill) | restore on an empty machine, equations hold |
| 4.6 | E7: row lock against Redis script against local lease; E8 part 2 | the table for the scorecard; decide whether anything beats the row lock by enough |

Tests join both processes: user races and equations in `check`, kill −9, database outages and E7/E8 in `release`.

## 9. Decisions for the owner

| # | Question | Recommendation | Why |
|---|---|---|---|
| P4-1 | `pgx` (v1) and `go-redis` (v2) must be downloaded | yes to both | dependencies decided in D-32, scope in D-55; the download itself needs a yes. Images `postgres:18`, `redis:7.4` are already here |
| P4-2 | ~~PostgreSQL only, Redis as an experiment~~ | decided (D-55): Redis for limits from v2, local fallback | |
| P4-3 | authenticate before reading the body | yes | §5; changes the order in controls.md §2 |
| P4-4 | TPM may go into debt | yes | §4 |
| P4-5 | crash: release old holds (we pay) or charge the estimate (client pays) | release | a client must not pay for our crash |
| P4-6 | prices: pass the provider's list price through, or a margin | list price (D-23) | no margin to defend; the second ledger shows the truth |
| P4-7 | output cap when the client sets none | 4,096, per model | without a cap the worst case is unbounded |
| P4-8 | thinking off by default also for APIs (D-24)? Today it passes through, so Command Code thinks by default | yes, `default: "off"` in the profile | D-24 says off by default; it is also money |
| P4-9 | the salt for Command Code changes the prompt by a few tokens | yes for public accounts, no for the owner's | without it customers can probe each other's cache |
