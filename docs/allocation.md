# Allocation: the core algorithm

Second version, 2026-11-25, after the study in [research-allocation.md](research-allocation.md). It is smaller than the first: what did not pay in the study was removed. Built so far (step 3.1): the table, feasibility, the owner's order, pieces, the policy seam and the decision record. Not built: predicted numbers, GPUs, cache belief, isolation.

## 1. The root

The gateway receives, keeps and forwards bytes almost for free. What a request causes elsewhere costs compute, quota or money. So the gateway is a buyer: for every request it
chooses the place where **what is used up is worth least, among the places that keep the promise to the client**.

What a unit is worth has one definition: **what it would save if kept for another request** (its replacement). From it:

| Resource | Worth of one unit | Rule that follows |
|---|---|---|
| money | 1 | pay as little as possible |
| GPU second | nothing once it has passed | use the GPUs while the promise holds (greedy; a price gained at most 7% in hindsight and my rule lost, research §2) |
| quota billed in dollars or credits | the same for every request | use it until it is empty, then the next place (first-come is optimal, research §3) |
| quota billed in tokens or requests | differs per request | keep for the requests that save most per unit; not built until such a plan exists |

## 2. One table

Candidates are the places that serve the model: GPUs and channels in one list. Per place, two numbers, both about the tokens it does **not** hold cached (`u`):

```
ttft(p)  = base(p) + (prefill tokens ahead + u) / rate(p)      base and rate are measured, never set
money(p) = price_in·u + price_cached·(input − u) + price_out·expected output     0 for GPUs and for quota that still has room
```

1. Feasible: allowed for this key, not resting, room reserved, fits the context, `ttft ≤ promise`.
2. Order by: the owner's list → `money` → `ttft`. Criteria one after another, never a weighted sum (Prequal).
3. A GPU that has anybody waiting is full (SkyWalker): no concurrency number to set. Local in-flight counts cover the time between scrapes.
4. Nothing feasible: wait for the earliest within the queue limit, else 429 with the time.

Sessions stay where the cache is because `u` is smaller there. No affinity setting, and no loss where caching does not pay (CacheRoute's negative case).

**Now there is one channel** (Command Code, D-51), so the table has one row and steps 1 and 4 are all that runs. The table is still the interface, so GPUs arrive as rows.

## 3. Billing schemes

Facts about a channel, written once in its profile or contract: what it meters (`usd`, `tokens`, `requests`), its windows, its prices. `Reserve` before sending, `Settle` with real usage, the provider's refusal wins. That is all the conversion needed: the
unit only matters for **whether there is room**; choosing between units is needed only in the last row of §1.

## 4. Caching

1. **Get hits**: the message bytes are never changed; sessions stay (§2).
2. **The client is charged what the provider reports.** While a model has one place, we cannot cause a miss, so there is nothing to protect and no lifetime to publish. The shortest lifetime of all providers is not needed: it is unknown, differs, and cannot be promised (gone after 4 minutes at Command Code in one sample, research §4).
3. When a model has two places: if **we** move a session whose old place was believed warm, the client is charged as if warm and we pay the difference. Belief is learned from `cached_tokens`. Not a setting.
4. **No sharing between customers**, and nothing global. Per account, derived from the account id by a keyed hash: `cache_salt` on our vLLM (documented; to verify on this hybrid model), `user_id` at DeepSeek (documented), and where the provider offers nothing that works (Command Code ignored `user_id`), a short salt at the very front of the prompt.
   Inside one account sharing is fine. A plan used only by the owner's agents is one account and needs no salt.

## 5. Where translation happens and what it costs

After the place is chosen and before sending, in the profile of that place (a pure function). The first parse already recorded the positions; translation produces a **list of pieces** (slices of the original body and a few short inserts) which is streamed to the socket:
55 ns and 160 bytes whatever the body size, against 2 µs and 33 KB for a copied 8K-token body (measured, research §6). A retry at another place builds another list; the body stays once in memory. Answers are forwarded byte for byte; only usage, finish reason and errors are read, as today.

## 6. Settings

| Setting | Kind |
|---|---|
| channel: id, base URL, key name (environment), profile, model names | fact |
| channel: prices; windows or limits from its contract, if any | fact |
| channel: who may use it (all / granted keys) | preference |
| order of channels per model | preference |
| promise (time to first token) | preference, one number |
| balance per user; limits per user and per model | preference, per account (step 4). Budget absent = infinity, so there is **no budget setting** |

Not settings any more, and why:

| Removed | Instead |
|---|---|
| resource price curve, pace, 70% threshold, 20% hysteresis | research §2–3: no gain |
| weights of a score, modes `weighted`, `cheapest`, `expiring_first` | one order of criteria |
| concurrency limit per GPU (O-3) | "somebody is waiting" |
| affinity margin and prefix length | follow from `u` |
| `client_cache`, cache lifetime, subsidy cap | §4 |
| shared-cache switch | always isolated |
| `on_unknown_param` | always refused |
| rest durations, reset bounds, probe steps, attempts | constants in code with their reason, one place |
| hour / day / run budgets | user balance |
| owner-written score terms | a Go `Policy` function behind the same interface; must beat the built-in one in replay |

## 7. Policy seam and decision record

`Policy(facts, rows) → order` is a pure function. Only `ordered` (§2) exists. Every decision is recorded (rows, features, why-not, choice, outcome; no text), because regret against the hindsight optimum is the only judge, and it needs the record.

## 8. Before anyone outside uses it (launch gate)

Accounts with balances; rate limits per user **and** per model; reservation before sending; cache isolation verified by a test like CacheProbe on every channel in use; plan channels unreachable for public keys; kill switch. No accounts and no limits, no launch (D-51).

## 9. Tests

| What | Must hold |
|---|---|
| table | never an infeasible place; order of criteria; equal to brute force on small worlds |
| pieces | reading the pieces = the copied body, byte for byte (fuzz); retry with other pieces; content length exact; benchmark kept |
| reserve / settle | never above a limit even for an instant; sums to zero; cancel, panic, reload |
| windows | first-use and calendar anchors, two at once, fake clock |
| cache isolation | two accounts, same prompt: no cached tokens for the second (live, opt-in) |
| charge | equals provider usage; after a forced move equals the warm price |
| regret | decision record replayed: greedy against hindsight, reported per release |

## 10. Order of work

3.1a channel config (Command Code only) and review of existing settings → 3.1b verdicts → 3.1c reserve/settle and windows → 3.1d profile and pieces → 3.1e mock habits → 3.1f policy seam and record → 3.1g live Command Code → 3.1h stress. Then 3.2 GPUs as rows, simulator, E3–E6; 3.3 cache belief, E4; 4.x accounts, balances, limits, two ledgers; launch gate.
