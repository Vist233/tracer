# Research: allocation, caching and how many settings (2026-11-25)

Papers, measurements and a small simulation behind [allocation.md](allocation.md). Reading depth is stated: **full text** means the relevant sections were read
in the HTML version through a reading tool, partly as its summary; **abstract** means only that. Numbers are the papers' own and were not reproduced.

## 1. What the papers say, and what it means here

| Paper | Read | What it does | For us |
|---|---|---|---|
| Prequal, NSDI'24 ([2312.10172](https://arxiv.org/abs/2312.10172)) | most | choose servers by requests in flight, then latency (a lexicographic rule), not CPU load; requests-in-flight alone beats every weighted mix of the two tried | **no weighted score**; order the criteria instead |
| SkyWalker, EuroSys'26 ([2505.24095](https://arxiv.org/abs/2505.24095)) | partly, via summary | a replica with any request waiting is "full"; push only to replicas that are not; prefix trie or session hash | "someone is waiting" replaces a tuned concurrency limit |
| LBGR, [2601.18999](https://arxiv.org/abs/2601.18999) | partly | pick the least (predicted service of the **uncached** part + queue + learned residual) | same additive form as ours |
| GORGO, [2602.11688](https://arxiv.org/abs/2602.11688) | partly | TTFT = network + queue + uncached prefill with tuned weights; two runs learned very different weights (0.276/0.5 and 2.0/0.104) | tuned weights do not transfer: measure rates, do not tune weights |
| CacheRoute, [2608.19677](https://arxiv.org/abs/2608.19677) | most | planned prefix placement, large gains when prefixes repeat; **0.50–0.67× the capacity** of plain balancing on one aggregate where hits stayed low (1.1% → 11.8%) | affinity must be priced by what it saves, never forced |
| CONCUR, [2601.22705](https://arxiv.org/abs/2601.22705) | partly | admit agents by additive increase / multiplicative decrease on KV use and hit rate | idea kept for overload (step 7); its constants are its own |
| Online LP routing, ICML'26 ([2607.03948](https://arxiv.org/abs/2607.03948)) | start, rest via summary | shadow prices for batch slots and KV; simulator, 4 GPUs; 11–22 ms per decision period | too slow for the request path, gains shown under overload only |
| PORT, [2509.02718](https://arxiv.org/abs/2509.02718) | most | look at a small share of queries, solve once for one price per budget, then route by value − price × cost; needs the budget to be large relative to one query | the right way to price a **budget**, see §3 |
| Dual mirror descent ([2011.10124](https://arxiv.org/abs/2011.10124)), PID pacing ([2202.06152](https://arxiv.org/abs/2202.06152)) | theory part | price per resource by a gradient step; step size is the most influential parameter and a mistuned one is fragile | avoid controllers with a step size |
| ADP-HT, [2611.05835](https://arxiv.org/abs/2611.05835) | start | budget pacing with unknown output length; about a dozen tunables; gains where the budget binds | confirms: pricing pays only when a budget binds |
| Black-box client scheduling, [2604.06970](https://arxiv.org/abs/2604.06970) | most | a rough guess of request size is worth a lot (short p95 2.07 s → 0.36 s); never shed short requests | our byte estimate is enough information; shed long first |
| Metered or provisioned ([NeurIPS'26 workshop](https://neurips.cc/virtual/2026/170706)) | abstract | own fleet for the base, metered model for overflow | same shape as ours |
| CacheProbe, [2605.30613](https://arxiv.org/abs/2605.30613) | most | a gateway with one upstream key lets customers share the provider's prompt cache, which leaks | applies to us exactly, see §4 |
| Too many knobs, FSE'15 ([review](https://neverworkintheory.org/2016/06/09/too-many-knobs.html)) | review only | most users set 6–17% of parameters; up to 54% are rarely set by anyone; 52% could go | §5 |

## 2. Is a price on our GPUs worth it? (simulation)

`experiments/allocation_study.py`: first 8,000 requests of each Mooncake trace, three 4090s (scaled from A100) as a fluid queue, GPU cache in 2,048-token blocks, API at
DeepSeek flash off-peak prices with a cache that never expires, promise 2 s. API money in dollars:

| trace | offered load | API only | greedy (GPU while the promise holds) | price re-solved from recent demand | best fixed price, chosen in hindsight |
|---|---|---|---|---|---|
| conversation | 0.3× | 11.33 | 2.05 | 2.05 | 2.05 |
| conversation | 1× | 11.33 | 2.97 | 3.00 | 2.91 |
| conversation | 2× | 11.33 | 5.40 | 6.56 | 5.11 |
| conversation | 4× | 11.33 | 8.36 | 9.35 | 8.01 |
| tool & agent | 0.6× | 6.08 | 1.12 | 1.12 | 1.12 |
| tool & agent | 2× | 6.08 | 2.13 | 2.46 | 2.03 |
| tool & agent | 4× | 6.08 | 3.83 | 4.43 | 3.58 |

Greedy already takes nearly all of it. Even a price picked with hindsight saves at most 7%, only in overload; the price rule I had proposed is **worse** than no price (up to 21%), because it keeps a
conversation off the GPU and so destroys the cache that would have made the next turn cheap. **Decision: no price on GPUs.** Limits: no KV limit, no output interference, no cache expiry at the API, scaled GPUs, one API price; E6 repeats
it properly.

## 3. Where does the "price curve" of a quota come from?

A unit of quota is worth what it saves. If the quota will outlast the demand until its reset, the last unit saves nothing: price 0, use it freely. If not, some requests must pay
elsewhere, and the best use gives the quota to those that **save most per unit**. Sort the expected demand by saving per unit and fill the remaining quota from the top: the saving per unit where it runs out **is the
price**. So the curve is not designed. It is the demand curve, and "remaining quota" and "time to reset" only choose the point on it. Capacity divided by time is not enough: the missing third quantity is the demand still to come.

`saving per unit = money the request would cost at the next place ÷ units it draws here`, which puts every way of billing on one scale, dollars per unit:

| Billed in | Units a request draws | Saving per unit differs between requests? | First-come vs best possible, quota = half the demand (simulated, 4,000 requests, two traces) |
|---|---|---|---|
| dollars / credits at API rates | its API price | **no**, about the same for all | **100% of the best**: nothing to gain |
| tokens, cached counts | input + output | yes | 62–75%; re-solved price 93–99% |
| requests | 1 | yes, strongly | 59–61%; re-solved price 99–100% |
| uncached tokens + output | | some | 90–91%; re-solved price 100% |
| money | – | price is 1 by definition | – |

Command Code and OpenCode meter dollars or credits, so for them a price curve can gain almost nothing (credits with different multipliers per model would need a fixed table, not a curve). **Decision: no price curve now.** If a token- or request-metered plan is added, the
re-solved price (no step size, recent 250 requests, as in PORT) is the known answer.

**How it is judged**, always: money and promise against the best possible in hindsight on the same trace (regret). A rule that does not beat first-come there is not built.

## 4. Cache: measured on Command Code (one run, 8,289-token prompt)

| Call | Cached tokens |
|---|---|
| first | 0 |
| same again, twice | 8,192 |
| same conversation, one turn longer | 8,192 |
| same system prompt, different question | **0** |
| same prompt with `user_id` b after a primed it | **8,192: not isolated** |
| same prompt with a few characters in front | 0 |
| the first prompt again about 4 minutes later | 0 |

- Hits are whole earlier requests, matching DeepSeek's published rule (a hit needs a complete stored unit); a shared system prompt alone did not hit.
- `user_id` isolates at DeepSeek according to its documentation, but did not here. A different first token does.
- The lifetime cannot be promised: gone after 4 minutes here (one sample, maybe another host), "a few hours to a few days" at DeepSeek's documentation.

## 5. Settings

The rule from §1 (too many knobs; no transferable weights): a setting may exist only if it is **a fact about the outside that cannot be observed**, or **a preference only the owner has**. Everything else is
measured, derived or a constant with a reason. See allocation.md §6.

## 6. Cost of translating parameters (measured, this laptop)

Building the upstream body for a changed model name and one added member:

| Body | One copied body (today) | Pieces of the original (no copy) |
|---|---|---|
| 2 KB | 345 ns, 2.6 KB | 55 ns, 160 B |
| 31 KB | 2.0 µs, 33 KB | 54 ns, 160 B |
| 800 KB | 49 µs, 828 KB | 55 ns, 160 B |

Both still copy once into the socket; the pieces row measures only building. At 1 GB/s of 31 KB bodies the copy alone would be about 7% of a core and 1 GB/s of garbage, so pieces it is.
