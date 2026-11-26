# Walk-through: step 4, keys, money and scaling out (as built, 2026-11-26; budget, Redis and scale-out added the same night)

Written as an explanation to the owner: what each part is for, why it looks the way it does, what was measured, what broke and what that taught. Code references are to the files as they are on main. The plan for what is not built yet is in phases/step-4-accounts.md §13.

## 1. The question this step answers

Before step 4 the gateway served anybody who could reach it, so the launch gate allowed only a loopback address. Opening it means strangers spend our provider money. Three questions follow, and they must not be mixed:

| Question | What it protects | Must be | If its store is down |
|---|---|---|---|
| Who is it? | everything else | exact | keep the last known keys |
| How fast? | the provider's limits, other users | roughly right | count locally |
| How much in total? | our money | never wrong | refuse |

Everything in this step is one of these three, and the design follows from how wrong each may be.

## 2. Start from the data flow, not from the stores

One request, each unit processed once:

```
header → who? (memory) → body, parse → may it go, and can it pay? (memory) → dispatch, relay → settle (memory) → charge queued → written each second
```

Two facts decide where things live:

1. **Decisions are per request; facts arrive per event.** Tokens arrive one SSE event at a time, but "may it go" and "what does it cost" are decided once per request. So a store is touched at the granularity of the decision, never of the data: each request counts in memory and the stores see blocks and batches.
2. **How long an error lives.** A limit that is a little wrong is right again after one window. A balance that is a little wrong stays wrong forever, because a balance is the sum of everything that ever happened. That is why limits may live in Redis, which can lose a write, and money only in an append-only ledger in PostgreSQL.

## 3. The numbers that chose the design

Measured before deciding (scorecard §1.2, benchmarks, `tools/storebench`):

| Fact | Number |
|---|---|
| the gateway's own time per request | 0.12–0.18 ms |
| added time to first token, p50 | 0.4–0.7 ms against a target of 0.5 ms: no room left |
| one gateway, two cores | 2,000 requests/s |
| one Redis Lua round trip | 0.18 ms (1 caller), 1.5 ms p50 with 64 |
| one PostgreSQL reservation on **one** account | 0.48 ms alone; 12.8 ms p50 and 87 ms p99 with 64 callers; at most about 3,400 a second |
| a batch of 1,000 charges | 4.8 ms, so 5 µs each |

So the budget for limits and money together on the request path is **0.05 ms**. One Redis round trip is 3.6 times that; one PostgreSQL reservation is 10 times that alone and far worse on a busy account. Hence the design (P4-10, D-58): **decide in memory, talk to the stores by blocks in the background.** In the database literature this is escrow (O'Neil, 1986).

## 4. Escrow in one picture

```
PostgreSQL account: balance 1000
        │  grant a block (a lease): held += 250         ← background, when the local block is half used
        ▼
gateway process: lease 250 in memory
        │  each request: take its worst case from the lease (memory, ~0.1 µs)
        │  at its end:   give back worst − actual, queue a charge
        ▼
every second: one statement writes all queued charges: balance −= spent, held −= covered, lease shrinks
```

Three equations hold after every statement and after any crash, and the tests check them after every step:

```
balance = sum of entries        held = sum of leases        (balance − held < 0 only by overspend)
```

When little money is left, a block shrinks to one request's worst case, and escrow becomes exactly the per-request design: precise at the edge, fast in the middle.

## 5. The modules (D-58)

| Module | One job | Interface | Status |
|---|---|---|---|
| `store` | every conversation with PostgreSQL (and, optionally, Redis) | a few named operations | built |
| `auth` | whose key is this, before the body is read | `Who`, `Load`, `Generate` | built |
| `admin` | the REST API through which the owner and agents change things | HTTP | built, with `cmd/tracerctl` |
| `budget` | may this request go, and can it pay | `Take`, `Settle`, an admit stage, one loop | built (§5.4) |

Limits and money are one module, not two, because they are the same operation (reserve the worst case, settle the actual). One mechanism is written and enumerated once; the request path has one admit stage and one give-back, so "limits taken, money not" cannot happen.

### 5.1 `auth`: who, before the body

`internal/auth/auth.go`. A key is `sk-` and 43 base64url characters: 256 random bits. Only its SHA-256 is stored; a slow password hash would buy nothing, because 256 bits leave nothing to guess. The usable keys sit in an immutable map behind an `atomic.Pointer`, replaced whole every 5 s from a snapshot, so the request path takes no lock.

The point is the order: the server asks `auth` from the headers alone, before it reads a byte of the body (`internal/server/middleware.go`). Before, a stranger could make the gateway read up to 8 MB per request. Now a wrong key costs a hash and a map lookup: 92 ns, the same for a right and a wrong key, so timing reveals nothing. The proof is a test that sends headers announcing 8 MB and no body: the answer is 401 at once. With the check moved after the body read, the same test waits for the body timeout and gets 408, so the test really tests the order.

A revoked key stops within one reload; an expiry is checked per request, not per reload; when a reload fails, the last good keys stay.

### 5.2 `admin`: every change audited

`internal/admin/admin.go`, on the loopback admin listener, behind a token of at least 32 characters. Accounts, keys, prices, credits, the audit. Each change and its audit row are **one transaction**, so a change that leaves no trace cannot happen. A new key is shown once, in the answer to its creation; the tests search lists, the audit, every table and every log file for it. `tracerctl` maps each command to one API call; the owner's agents call the same API.

Admin mode (D-59) is this API: every account visible, balances adjusted, each adjustment audited. A credit may carry an id, so a retry after a lost answer counts once.

### 5.3 `store`: the money statements

`internal/store/money.go`. Every statement that changes money or leases is one round trip and can be repeated without harm:

| Statement | What it does | Why it is safe to repeat |
|---|---|---|
| `Grant` | moves up to a block of available money into this process's lease | a second grant is just another block |
| `Flush` | writes the second's charges; the balance pays all, the lease and `held` the part the lease covered | a charge's request id is unique: a replay inserts nothing and charges nothing |
| `GiveBack`, `GiveBackPart` | returns a lease or part of it | returning nothing changes nothing |
| `ReleaseDead` | returns the leases of processes silent for a minute | a second release finds nothing |
| `Credit` | adds money, with its entry and audit row | with an id, a retry is a no-op |

Every one of them first locks the accounts it touches, in id order (`s.locked`). That is the cure for a deadlock our own test hit (BUG-38): statements that locked accounts and leases in different orders. A static rule now refuses a money statement outside `s.locked` or an audited transaction, so this cannot come back by accident.

The schema refuses nonsense on its own: a negative `held`, a charge that adds money, a negative price, a key hash of the wrong length. A bug in Go must not become money.

### 5.4 `budget`: decide in memory, settle once, one loop for the stores

`internal/budget`, five files. The six rules of phases/step-4-accounts.md §14.1 answer every case:

1. **Numbered and repeatable**: every write is keyed by an id (a charge by its request id, a slot by its request id), so a retry after a lost reply changes nothing.
2. **Every holding ends without its holder**: a lease after a minute of silence, a Redis slot at its request's own deadline, local blocks after 30 s without a successful beat.
3. **The store is the truth, memory a cache**: a wallet keeps the lease PostgreSQL reports, the worst cases of open requests and the settled, unflushed charges; what is available is computed from these three, never accumulated, and every money statement returns the lease.
4. **Unknown falls to the safe side**: money unknown → refuse (503); limits unknown → count per gateway.
5. **Time from the owner of the state**: PostgreSQL `now()`, Redis `TIME`, the monotonic clock inside a process.
6. **Decide once, settle once, one writer**: a ticket keeps what it was admitted with; only the loop talks to PostgreSQL.

A request: `Take` takes every limit and the worst case of money (input estimate + `max_tokens`, capped at the price's `max_output`, and the cap is sent upstream) or nothing; at the end `Settle` gives back what was not used and queues one charge. The loop: grants (merged for every waiting request, a quarter of the free money, at least $0.1), a flush each second, a beat every 10 s, give-backs of wanted and idle money, release of the dead. Measured: 0.37 µs per request with limits, 1.19 µs with money; +3 µs end to end.

Ten defects were found while it was built, each first a failing test (BUG-47..54 by a review agent, two by the tests themselves), and 23 deliberate damages of the rules are all caught (`scripts/mutate.sh`).

## 6. Processes come and go: identity, heartbeat, wanted money

A lease belongs to a process identity: an instance name from the configuration and a random boot id per start. Three situations had to be thought through, and each one was first a failing test:

1. **A machine disappears forever** (BUG-36). Originally only a later start of the same name released its leases, so a machine that never came back froze its share of the balance forever. Now each process beats every 10 s (a grant beats too, so no lease exists without a recent beat), and **any** process gives back the leases of a process silent for one minute.
2. **Two processes share a name** (BUG-38, found by a second agent's review). A new process released the leases of an older one with the same name, which might still be draining. Now **only silence releases**: one rule instead of two, and less code.
3. **A process was cut off, declared dead, and comes back** (BUG-38). A beat used to re-create its row, so it could keep spending money already given back. Now a beat only updates and says whether the process still holds anything; if not, its local blocks must be dropped (a rule for `budget`). The other side of the same rule: a process whose last successful beat is older than 30 s stops charging from its leases, so it never spends money another process may already have been given.

And one more about idle money (BUG-37): with a small balance and several machines, one machine could hold money in an idle lease while another refused requests. Now a grant that fails marks the account as wanted (in the same statement) and reports how much others hold, so the answer is "wait a second", not "no money"; holders give back their unused part in their once-a-second work.

## 7. Redis is optional

Redis only matters with more than one gateway: without it each gateway counts its own limits, so "600 a minute" becomes 600 per gateway. With one gateway a bucket in memory is enough, and Redis would only add a network hop. So Redis is **one setting and three small files**: `store.redis_env` names an environment variable (the value never sits in the file), and `store/redis.go` with two Lua scripts (`lua/take.lua`: a block from a token bucket; `lua/acquire.lua`: a concurrency slot scored by its request's deadline) implement `budget.Shared`. Money does not depend on it at all. Built: the Lua bucket equals the Go one on 2,000 random steps; Redis stopped under load refused nothing.

## 8. Scaling out

The gateway has no per-process state on the request path: request ids are 128 random bits, no session has to stick to a machine. What scaling out needs is short:

- money in PostgreSQL, limits optionally in Redis (above);
- processes that do not break shared files: two processes writing one log directory during a rolling restart broke lines and lost lines (BUG-34); now a line is written whole, a day is compressed two days later, a file is claimed by an atomic rename and a claim is never taken over;
- a balancer in front, which is deployment, not code.

Channel rests stay per process on purpose: N gateways send at most N probes after a rest. Sharing them would add machinery for nothing. Tested with real gateways: two side by side answer 400 of 400 and log each request once; in a rolling restart the old one finishes its 50 streams while the new one takes 50 new requests.

## 9. What went wrong, and what each taught

| Bug | What happened | Lesson |
|---|---|---|
| 34 | two processes broke the shared log | ask of every shared thing: "what if two processes share this?" |
| 35 | migrations: two commands in one prepared statement; eight processes collided on `CREATE TABLE IF NOT EXISTS` | concurrency at start-up is real: test several processes starting at once |
| 36 | a machine gone for good froze its money | ask "what if it never comes back?" |
| 37 | idle money out of reach | a share of ÷ 4 only makes it rarer; a signal makes it right |
| 38 | namesake release, revival, deadlock, positive charges, double credits, log claims | a second reviewer with concrete orders of events finds what the author does not; make each fix a static rule where possible |
| 39–41 | a key's models and channels not enforced; `/v1/models` open; a changed mapping kept old state | a field that is stored but not enforced is a bug; state belongs to a configuration, not to a name |
| 68 | a grant took effect, its reply was lost, then a graceful shutdown: the lease stayed in PostgreSQL | "the store is the truth" applies to the last step too: shutdown asks the store what it holds. Found only by enumerating every order with lost replies |
| 69 | an account without money: one grant statement per refused request | a refusal must be cheaper than a success; a stress test that prints time per stage names the place (430 µs → 7–13 µs) |
| 80–84 | a stray `}` accepted in the config; a clamp raising the cap; a debt booked into a forgotten limiter; `max_tokens` = 2⁶³−1 wrapping the tpm check; a price that overflows the cost | every number from outside needs a bound, and every comment that says "checked elsewhere" needs a test that it is |

Every one followed the seven steps of testing.md §3: a test that failed on the old code, the cause named, the fix, green, then more tests or a static rule.

## 10. What each step cost and bought

Recorded in phases/step-4-accounts.md §12. In short: the request path gained **92 ns** (the key check) and nothing else; everything that talks to a store is in the background, with costs that grow with money, not with requests (a lease top-up 0.32 ms, a charge 13 µs in a batch). Memory: about 250 bytes per key. What it bought: no body memory for strangers, keys that stop within one reload, every change audited, money that obeys three equations through crashes, dead machines and repeated statements.

## 11. How it is tested

Database tests run on the own container `tracer-postgres` (`make stores`), each test in a schema of its own, in `make check` and `make release` whenever the container runs. Besides unit and end-to-end tests: concurrent grants from five processes, mixed statements from four processes against deadlocks (ten runs), kills without flush, beats after release, bad inputs to every admin call. Three static rules guard the fixes (money under the lock, drivers only in `store`, the key format only in `auth`). Coverage across packages: 93.7% (`-coverpkg`). Since 2026-11-26 also: every order of the money protocol (concurrency.md, "Step 4 v2, as built"), race tests with real goroutines on money and limits, a store race on the real database, and a money stress test with two gateways (testing.md §2). `make check` and stress (plain and race) passed on the final branch; the release on Linux (Colab) passed 43 of 44 steps, the last being the `failover` pass mark that contradicted the rule and is now derived from it.

## 12. Questions an interviewer will ask

- **Why not keep the balance in Redis?** Because an error in a balance never goes away, and Redis can lose acknowledged writes; and because the measured round trip is 3.6 times the whole budget anyway. Escrow gives memory speed with PostgreSQL's guarantees.
- **What if a gateway dies holding money?** Its lease is returned within a minute by any other gateway; at most about a second of unflushed charges is lost, and we pay it, not the client.
- **How do you know it is correct under concurrency?** Order can matter only where the loop lets go of locks, around its statements; so every statement is split into "takes effect" and "reply arrives or is lost" and every order of those with requests, other gateways, time and death is enumerated (1.5 million histories at every push), checked against rules from the database's side; old bugs put back are caught. What that model cannot see (inside a request's code) is covered by race tests with real goroutines, and speed by a stress test with two gateways.
- **Is Redis needed?** Only with two or more gateways. It is one setting; the proof is E8 (two gateways, limit 600: about 1,200 without Redis).
- **What does the key check cost?** 92 ns, constant for right and wrong keys, and a wrong key's body is never read.

## 13. What is left before going online

Built and tested locally, in Docker compose, and on Colab: keys, admin, budget, optional Redis, scale-out. No cache salt (D-63). Deployment to a real host waits for the owner (D-61). For strangers: v3 (journal and a simple fair queue). The plan, with sizes and proofs: phases/step-4-accounts.md §13.
