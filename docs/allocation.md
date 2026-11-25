# Allocation: the core algorithm

What the gateway is for, reduced to one problem, and the space left for the owner's algorithm. Status 2026-11-25:
design. Nothing here is built. Placement details: phases/step-3.1-channels.md §3.4. Facts marked ‡ were measured, † come from provider
documentation; prices are examples and must be configured.

## 1. The root

Bytes cost almost nothing: the gateway can receive, keep and forward them by the gigabyte. What a byte *causes* elsewhere is expensive: 1 GB of uncached prompt is
263M tokens, about $39.5 of API input or 8,000 seconds of three busy 4090s (step-3.1 §3.4.2). So the gateway is not a pipe. It is a
**market maker**: it buys compute from sellers who meter it differently and resells it under one price list.

> For every request, choose the place where the resources it uses up are worth least, among the places that keep the promise made to the client.

"The resources it uses up" is the only thing that differs between a GPU, a metered API, a token plan, a request plan and a credit plan. Express that difference as data and
one algorithm serves all of them, including sellers that do not exist yet.

## 2. Four quantities, and which of them decide

| Quantity | What it is | Role |
|---|---|---|
| time | when capacity is free or resets, peak hours, queue | a constraint and a price that changes |
| speed | time to first token, time per token | a **constraint** (the promise), then a tie-break |
| our cost | resources used × what they are worth to us | the **objective** |
| the client's price | our published price × usage as we define it | the **same at every place**, so it cannot change the choice; it decides whether to accept at all (margin) and which promise the client bought |

If the client's price depended on where we sent the request, clients would see random bills and we would be paid for bad placement. One
price list per public model. A faster or cheaper promise is a **service class of the key** (interactive, standard, batch), which changes the constraint, not the place's price.

## 3. One vector for every way of billing

Each request has a usage vector (estimated before, exact after):

```
x = [ requests, input_uncached, input_cached, cache_write, output, reasoning, prefill_seconds, decode_seconds, kv_token_seconds ]
```

Each place lists **meters**: which resource it draws and with which weights. A meter is linear, so any billing scheme is a row of numbers:

| Place | Resource | Weights on x | Cache matters? |
|---|---|---|---|
| API paid by money (DeepSeek flash, off-peak†) | USD | uncached 0.15, cached 0.003, output 0.60 per million | yes, 50× |
| DashScope-like API† | money | implicit cache: creation 100%, hit discounted; explicit: creation 125%, hit about 10% | yes; explicit only pays from about the second hit |
| plan metered in tokens | tokens per window | uncached 1, cached 1, output 1 | **no**: moving a session costs nothing here |
| plan metered in credits | credits per 5 h, week | per-model multipliers | as the multipliers say |
| plan metered in requests | requests per window | requests 1 | no: **best used for the longest requests** |
| rate limits | RPM, TPM, concurrency | 1 per request / per token | as defined by the provider |
| our GPU | prefill time, decode slots, KV memory | measured rates | yes for prefill, see §5 |

Schedules (peak hours double the price†) are a time table on the weights. New billing scheme = new row; no code.

`cost(place) = Σ over its meters: price of the resource × (weights · x at this place)`

## 4. The price of a resource

| Resource | Price |
|---|---|
| money | 1 |
| perishable (GPU time, plan window) | 0 while it would otherwise be wasted, rising to what replacing it costs (the cheapest feasible paid place) as it gets scarce |

- Window: `pace = share used ÷ share of the window elapsed`. `pace ≤ 1` → price 0. Above: `(pace − 1)` × replacement, at most the replacement. With 80% used after 40% of the window, pace is 2 → full price: the plan is saved for the requests that gain most.
- GPU: 0 below 70% of the limit it is nearest to (prefill, decode or KV), rising linearly to the replacement at 100%.
- Hard limits stay hard: a price only orders choices; `Reserve` still refuses.

These are shadow prices (dual variables) of an online linear program, also called bid prices. It is an established approach and has recent
LLM-serving work: online LP with shadow prices on GPU batch capacity and KV memory ([Chen et al., ICML 2026](https://arxiv.org/abs/2607.03948)), a budget price with pacing ([2611.05835](https://arxiv.org/pdf/2611.05835)), a learned dual
per budget ([2509.02718](https://arxiv.org/abs/2509.02718)). Read from abstracts and search summaries only; to be studied before 3.2. What we add is uniform meters for mixed billing plus cache-aware cost.

**Choice** = filter by hard constraints and promise → owner's tier → least cost → least TTFT. Ten rows, no I/O, target under 2 µs.

## 5. Our GPUs: what do they cost, and do they cache?

Yes, our vLLM setup caches prefixes **when enabled**, and it was enabled in the agent trials: hit rate 55–62% in one interactive session‡, in whole blocks of 2,096 tokens
(hybrid model)‡. The first benchmark matrix ran without it. So:

- prompts shorter than 2,096 tokens never hit: for short chat, cached or not makes no difference, which matches the intuition;
- long agent sessions do hit; how much TTFT that saves is **not measured** (tuning-plan T5), so the weight of cached prefill starts at the conservative value and T5 sets it.

Uncached input is not the only cost. Three limits were measured, and which binds depends on the work: prefill (about 17K tokens/s) binds for 8K prompts; KV and decode
bind for agent sessions (about 17 concurrent of 36K tokens against a prefill limit of about 150 users)‡, single session, MTP server. The GPU is therefore three meters, and its price follows the one nearest its limit. (Earlier text
that priced a GPU second by prefill alone was too simple.)

## 6. Cache hits: get them, and keep the client out of it

**Get them.**
1. Same bytes: profile operations touch top-level members only, so the message prefix stays identical (splice rewrite, D-42).
2. Same place: cached tokens lower the cost at places that price them, so sessions stay without a rule; at token or request plans nothing holds them.
3. Same key and account at a provider, as far as caches are per account (to be checked per provider).
4. Belief, not certainty: `affinity` stores per session the prefix length each place has seen and when; after each answer `cached_tokens` corrects it, and the hit error is a metric. DeepSeek's guide says a hit needs a full match of a stored prefix unit†, so the belief is a step function.
5. Two requests with the same new prefix at the same instant both miss: accepted at first, measured in E4.

Shared caches leak timing between users (a fast first token says "someone sent this prefix"). On our vLLM, separating clients (cache salt) costs shared system-prompt hits: an owner decision before public opening.

**Keep the client out of it.** Two ledgers, two meanings of "cached":

| Ledger | Cached tokens | Price |
|---|---|---|
| cost (ours) | what the provider reported | the place's meters |
| charge (client) | **logical cache**: the prefix this client key already sent within the cache lifetime we publish | our price list |

| `client_cache` | Client's cached tokens | Who bears a miss |
|---|---|---|
| `actual` | provider's number | client, even when we moved the session |
| `protected` (**recommended**) | provider's number, but at least the logical number when **we** moved the session or failed over | us, only for misses we caused |
| `logical` | always the logical number | us, for every miss (also expiry at the provider) |

The difference is booked as `cache_subsidy`, per reason, with a cap per key and per day. Because it is our cost, the algorithm already counts it: moving a warm session raises
`cost(place)` by the uncached price, so it moves only when that is still worth it. The client cannot farm it: a prefix counts only if the same key sent and paid for it, and the cached price is never below zero
margin by more than the cap. Estimates: the logical number uses our tokenizer estimate until 4.3 decides better.

## 7. The space left for the owner's algorithm

The gateway fixes the *questions*; the owner fills the *answer*.

```go
type Row struct { Place, Tier int; Feasible bool; Why Reason; TTFT time.Duration; X Usage; Cost MicroUSD; Cached int; Headroom float64; Sticky bool }
type Policy func(req Facts, rows []Row, p Params, rnd *rand.Rand) (order []int)
```

| Level of control | How | Safety |
|---|---|---|
| 1 parameters | tiers, promise, hysteresis, pace curve, meters, price tables, per class | validated, live change |
| 2 terms | `"score": [{"feature": "cost", "weight": 1}, {"feature": "ttft_ms", "weight": 0.00002, "above": 800}]` over named features | linear, bounded, cannot run code |
| 3 a Go function | one file registered in `cmd/gateway` | pure by type; property tests run on every registered policy |
| not offered | scripts, remote calls | a script in the hot path is unbounded; a call adds a network to every request |

Whatever the policy returns, the mechanism keeps the invariants: only feasible rows, at most 3 sends, reservations returned, 2 µs budget measured. A policy that panics or returns nonsense falls
back to `ordered` and raises an alarm.

Built in: `ordered` (baseline), `three_level` (GPU, then API order), `cost` (§4). How a new algorithm earns its place: replay recorded decisions → simulator → **shadow** (computed next to the live one, only logged) →
a share of sessions → default. Every step has a number: cost per good request, promise kept, cache hit share, subsidy, moves per session.

**Decision record, from the first day**: facts, every row with its features and why-not, the choice, then the outcome (real TTFT, usage, cost). No prompt text. Without it no algorithm
can be compared later, so it comes before the algorithm. Sampled if it exceeds its size budget.

## 8. Order of work

The algorithm is the core, but it must not come first: it needs meters, outcomes and a simulator to be judged. The **seams** come now, so nothing is rebuilt later.

| Step | For the algorithm |
|---|---|
| 2 (finishing) | rerun on fixed code on Colab; agent trace with sessions for cache experiments |
| 3.1a–d | config with meters, windows, tiers; `Reserve`/`Settle` on the usage vector; profiles report `cached` and `cache_write` |
| 3.1e | mock: cache per account, per-token, per-request and credit meters, peak prices, resets |
| 3.1f | attempts state machine; `Policy` seam with `ordered` only; **decision record** |
| 3.2 | simulator; `three_level` and `cost`; E3, E5, E6, E6b (cost, promise) |
| 3.3 | cache belief; E4; T5 on the real GPU sets the cached-prefill weight |
| 4.3 | two ledgers, logical cache, subsidy cap; margin report |
| 5 | exactness of both ledgers under concurrency (E7) |
| 12 | shadow and share rollout on real traffic |

## 9. Tests

| What | Must hold |
|---|---|
| meters | every billing row of §3 as a table; sum of weights on recorded usages equals the provider's bill where one exists |
| prices | monotone: more scarce never cheaper; pace curve at its edges; peak switch at the exact second |
| choice | never infeasible; scaling all prices changes nothing; a dominated place is never chosen; equal to brute force on small worlds |
| cache | token plan: session may move; money API: stays until the gap pays; request plan gets the longest requests |
| two ledgers | charge never depends on the place (same request at every place → same charge) in `logical`, and in `protected` whenever we moved it; cost = provider usage; subsidy = difference, capped |
| farming | a client replaying, forking and expiring prefixes never pays less than the published cached price allows |
| policy seam | infeasible, duplicate, out-of-range, empty, panicking policies → `ordered`, alarm |
| stability | load step, reset instant, price switch: no oscillation, no stampede |
| cost of deciding | under 2 µs, no allocation, 10 rows |
| regret | simulator against the offline optimum of the same trace (linear program on small traces): gap reported |

## 10. Answers to the open questions (recommended for this project; used unless the owner objects)

| Question | Answer |
|---|---|
| three layers or one list? | one list; three layers as a configuration and as the experiment's baseline |
| λ and pace prices now? | built as a knob, off until E6; then the data decides |
| six profile operations enough? | yes for the four measured providers; a seventh only with a recorded need |
| default order for `deepseek-flash` | DeepSeek → DashScope China → Command Code |
| client cache | `protected`, published lifetime 5 minutes to start |
| shared prefix cache between clients | off for public keys, on inside one account |
| GPU cost | three meters; cached weight from T5 |
| budgets | infinity, counted from the first day (D-48) |
