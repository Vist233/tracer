# Survey: how existing gateways and routers work (2026-11-23)

Purpose: before the architecture is confirmed module by module, look at what existing products do,
how they do it, where they break, and what this project should copy, avoid, or do differently.
Vendor numbers are vendor claims unless marked otherwise; sources at the end.

## 1. Two families that do not talk to each other

| Family | Products | Sees | Does not see |
|---|---|---|---|
| **API relays / AI gateways** (in front of providers) | new-api / one-api, LiteLLM proxy, Bifrost, Portkey, Helicone, TensorZero, OpenRouter, Envoy AI Gateway, Kong / WSO2 / Gravitee AI gateways | keys, quotas, prices, many providers, failover | GPU load: they route by weight, priority, price or past latency |
| **Inference routers** (in front of GPU replicas) | llm-d endpoint picker, SGLang model gateway, AIBrix, vLLM production-stack router, NVIDIA Dynamo | queue depth, KV-cache usage, prefix-cache hits per replica | money: no keys, no billing, no paid third-party spill-over |

**This project sits in the gap**: one gateway that schedules its own GPUs by measured load (like the
second family) *and* spills to paid providers under a budget with keys and billing (like the first).
None of the products below does both. This is the design argument of the portfolio piece.

## 2. Product by product

### 2.1 new-api / one-api (Go, Gin + GORM; most popular relay in China)

- **Routing**: channels grouped by (user group, model) and sorted by **priority**; inside one priority
  tier, **weighted random**. A failed request retries at the next priority tier.
- **State**: channel table cached in memory; Redis is an optional cache, not the routing state.
- **Billing**: quota pre-deducted with an estimate, corrected after the response (same idea as our
  reserve → settle).
- **Lesson**: simple and robust; blind to load. Three 8K prompts and three "hi" look the same to it.
  This is the baseline we measure against (scorecard §4).

### 2.2 LiteLLM proxy (Python, FastAPI, PostgreSQL + Redis)

- **Routing strategies**: `simple-shuffle` (default, weighted random), `least-busy`,
  `usage-based-routing-v2` (lowest TPM this minute under each deployment's RPM/TPM cap; per-minute
  counters in Redis with `INCR` + `MGET`), `latency-based-routing` (lowest recent TTFT within a buffer),
  cost-based. Fallbacks by model group.
- **Shared state across instances**: each worker keeps an in-memory tier that syncs with Redis about
  once per second, so limits can lag by ~1 s. The docs say the Redis-based strategies add latency.
- **Known pain**: per-request **spend logs in PostgreSQL**. Official sizing docs say the write path,
  not reads, sizes the database; they recommend batching spend writes (`proxy_batch_write_at: 60`) and,
  above ~1,000 RPS, a Redis transaction buffer; rollups run under a lock timeout; storage is dominated by
  the spend-log table; their docs warn that 1M+ log rows can slow API requests.
- **Overhead**: Python; vendor benchmarks of competitors put its added latency in the tens of ms.
- **Agent port**: **LiteAdmin MCP**, an MCP server over the management API (keys, budgets, models,
  teams), at `/admin/mcp` or over stdio; needs an admin identity; a read-only mode exposes reviewed
  read operations only.
- **Lessons**: (1) never put a synchronous per-request database write on the hot path; (2) shared
  counters need a deliberate consistency choice, not a cache that happens to lag; (3) an MCP admin
  surface is now an expected feature, and it needs its own permission model.

### 2.3 Bifrost (Go, Maxim AI)

- Vendor claim: ~11 µs added per request at 5,000 RPS on a t3.xlarge (59 µs on 2 vCPU); in another
  test with a 60 ms mock upstream, 0.99 ms overhead vs LiteLLM's 40 ms. An independent write-up found
  tens of µs in-process and noted that the **extra network hop costs more than the gateway code**.
- Goroutine per request, allocation-conscious parsing, object pools. Virtual keys carry budgets, rate
  limits and access rules; MCP support.
- **Lesson**: a Go gateway's own cost is microseconds if the hot path does no I/O and few allocations.
  Our scorecard target (< 0.5 ms p50 / < 2 ms p99 added) is realistic and should be measured
  honestly, network hop included and separated.

### 2.4 TensorZero (Rust) and Helicone (Rust gateway, ClickHouse)

- TensorZero claims < 1 ms p99 overhead at 10,000+ QPS; inference records go to **ClickHouse**,
  with an `async_writes` option that moves the write to a background task. A third-party note says the
  comparison benchmark ran with ClickHouse logging off.
- Helicone logs **after** the response returns (Kafka → ClickHouse); account and config data stay in
  a relational store.
- **Lesson**: everybody fast separates three stores: config (relational), per-request facts
  (append-only / columnar, written asynchronously), and live metrics (in memory). When a benchmark
  says "fast", check whether logging was on. Ours will report both.

### 2.5 OpenRouter (hosted)

- Default provider choice (documented): drop providers with significant outages in the last ~30 s
  to the back; among the cheapest stable ones, pick **weighted by inverse square of price**; the rest
  are fallbacks. Clients can override with `sort` (price / throughput / latency) or a fixed `order`.
  A newer rebuilt router weighs effective cost with throughput, latency and reliability.
- Uptime per endpoint = successes ÷ requests excluding user errors, needs ≥ 100 requests.
- **Lesson**: for third-party spill-over, a randomized, price-and-health-weighted choice with an
  ordered fallback list is proven. Our spill-over score (`cost × expected latency`, budget-capped)
  should borrow the health window and the "unstable goes to the back, not removed" rule.

### 2.6 Envoy AI Gateway (Envoy + external processor, Kubernetes)

- AI logic (token counting, schema translation) runs in an **ext_proc** service beside Envoy;
  token limits use Envoy's global rate-limit service with **Redis** counters, keyed by user + model.
- Tokens are counted from the **response**, so the request that crosses the limit still reaches the
  model; only the next one is rejected.
- **Lesson**: count-after is simple but leaks; our design **reserves an estimate before** and
  corrects after (product.md §4), which is the stricter choice and must stay.

### 2.7 llm-d endpoint picker (Go, Gateway API Inference Extension)

- Two layers: **flow control** (saturation check from queue depth and KV usage, holds requests
  when every pod is saturated) and **scheduling** (filters → weighted scorers → picker).
- Default scorers: prefix-cache (weight 3) and queue depth (weight 2); highest score wins, ties random.
  Prefix tracking is approximate (hash prompt blocks, remember where it routed them) or precise
  (read each vLLM's actual KV blocks). It breaks affinity when the warm pod's predicted latency is much
  worse; requests carry a priority.
- **Lesson**: our pipeline (hard filters → score → P2C → bounded queue) matches this shape. Their
  "flow control before scheduling" is the same as our admission queue. Copy the plugin shape
  (filter / scorer / picker interfaces) so policies can be compared in phase 3.

### 2.8 SGLang model gateway, AIBrix, vLLM production-stack router

- **SGLang** `cache_aware` (default): an approximate radix tree per worker of what it was sent,
  lazily updated, LRU-evicted; when load is imbalanced it switches to **shortest queue**. Their v0.4
  benchmark: cache hit rate 20% → 75%.
- **AIBrix** (on Envoy Gateway): `least-kv-cache`, `least-request`, `prefix-cache` (best prefix match
  among pods within a standard-deviation load threshold), fallback chains. With more than one gateway
  replica, routing state must be shared or prefix routing becomes inconsistent.
- **vLLM production-stack router**: round robin, session-id affinity, prefix-aware, KV-aware;
  its prefix-aware mode keeps sending a prefix to the same instance even after eviction.
- **Lessons**: (1) affinity must always be bounded by load; (2) multi-instance gateways need shared
  or reconstructible routing state, which matters for our phase 12; (3) with only three backends and
  few shared prefixes, measure the hit rate before and after affinity (phase 3b, D-36, experiment E4).

## 3. What this means for our design

| Area | What the field does | Our choice | Status |
|---|---|---|---|
| Hot-path cost | Go/Rust gateways: µs to < 1 ms; Python: tens of ms | Go, no I/O on the hot path except one Redis round trip | keep (A-8, A-11) |
| GPU scheduling | relays: weights; routers: queue + KV + prefix | self-hosted vs API split, prefill-token load → P2C, bounded prefix affinity, bounded queue | decided (D-36) |
| Third-party spill | OpenRouter: health window + inverse-square price | budget-capped, health window, randomized by cost and latency | refine (borrow the health window) |
| Rate limits | count-after (Envoy), per-minute Redis counters with ~1 s lag (LiteLLM) | reserve estimate before, correct after; Redis Lua; local fallback | keep; the stricter design |
| Billing | pre-deduct + correct (new-api); batched spend logs (LiteLLM) | reserve → settle, append-only ledger, three strategies compared | keep |
| Per-request records | LiteLLM in PostgreSQL (its bottleneck); others async to ClickHouse/Kafka | async append-only journal; PostgreSQL holds rollups, not one row per request on the hot path | decided (D-34) |
| Live metrics | Prometheus everywhere; vendors' own dashboards | in-memory counters/histograms; exposition written by hand; no public status page yet | decided (D-34, D-35) |
| Agent port | LiteLLM LiteAdmin MCP: MCP over admin API, admin identity, read-only mode | REST admin API; MCP wrapper possible later | decided (D-33) |
| Multi-instance | Redis sync (LiteLLM), shared state (AIBrix) | single instance first; two instances in phase 12 | keep |

## 4. Where each product breaks (what our benchmarks should provoke)

1. **Load-blind routing** (new-api, LiteLLM shuffle): mixed 8K + short traffic on three backends.
2. **Count-after limits** (Envoy): one client sending a burst of huge requests.
3. **Synchronous request logging** (LiteLLM spend logs): logging on vs off at high request rates.
4. **Stale shared counters** (Redis sync with lag): two gateway instances, one hot key.
5. **Unbounded affinity** (prefix-aware without load bound): one popular system prompt.

Each one is a test in the scorecard, so the comparison is made on the failure modes, not on a
friendly path.

## Sources

- Bifrost benchmarks: https://www.getmaxim.ai/bifrost/resources/benchmarks ; independent measurement:
  https://dev.to/marcuswwchen/the-latency-tax-of-an-llm-gateway-i-measured-bifrosts-overhead-2pk3
- LiteLLM routing: https://docs.litellm.ai/docs/routing , https://docs.litellm.ai/docs/router/learn/strategies ,
  shared state: https://docs.litellm.ai/docs/router/learn/shared_state ; DB sizing:
  https://docs.litellm.ai/docs/proxy/db_sizing ; at scale: https://docs.litellm.ai/docs/proxy/spending_monitoring ;
  LiteAdmin MCP: https://docs.litellm.ai/docs/proxy/liteadmin_mcp
- new-api (code mirrors, not the official repository; indicative):
  https://huggingface.co/spaces/dedw231/new-api/blob/main/model/channel_cache.go
- TensorZero: https://www.tensorzero.com/docs/gateway , https://tensorzero.com/docs/gateway/benchmarks
- Helicone: https://docs.helicone.ai/ai-gateway/introduction , https://docs.helicone.ai/faq/availability
- OpenRouter: https://openrouter.ai/docs/features/provider-routing ,
  https://openrouter.ai/blog/announcements/how-we-rebuilt-provider-routing/
- Envoy AI Gateway: https://aigateway.envoyproxy.io/docs/concepts/architecture/data-plane ,
  https://aigateway.envoyproxy.io/docs/capabilities/traffic/usage-based-ratelimiting
- llm-d: https://developers.redhat.com/articles/2026/06/04/intelligent-inference-scheduling-llm-d-red-hat-ai ,
  https://docs.redhat.com/en/documentation/red_hat_openshift_ai_self-managed/3.5/html/deploy_models_using_distributed_inference_with_llm-d/configuring-llm-scheduler
- SGLang: https://docs.sglang.io/advanced_features/sgl_model_gateway.html , https://lmsys.org/blog/2024-12-04-sglang-v0-4
- AIBrix: https://aibrix.readthedocs.io/latest/features/gateway-plugins.html ; vLLM production stack:
  https://docs.vllm.ai/projects/production-stack/en/vllm-stack-0.1.6/tutorials/prefixaware.html
