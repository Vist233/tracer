# mockllm

A simulated LLM inference server for developing and benchmarking the gateway without GPUs.
Standalone tool (D-38): its own Go module, standard library only, talks to the gateway over HTTP.
Brief: [../../docs/phases/phase-0.md](../../docs/phases/phase-0.md).

## What it models

`engine/` is a pure, deterministic model of one vLLM-style server: continuous batching up to
`MaxNumSeqs`, chunked prefill under a per-step token budget (`MaxBatchedTokens`), KV capacity,
prefix caching (LRU of prompt blocks), cancellation. Step duration:

```
StepBase + PerDecodeSeq × decoding seqs + PerContextToken × their context + PerPrefillToken × prefill tokens
```

Before scheduling, each request spends `RequestOverhead + PerInputTokenOverhead × input` outside the
GPU (HTTP, tokenizer), in parallel. Simplifications: KV for prompt + output is reserved at admission
(no preemption); the frontend overhead never queues.

`server/` drives one engine per backend in real time on an absolute clock (timer lateness does not
accumulate) and serves:

| Endpoint | Notes |
|---|---|
| `POST /v1/chat/completions` | streaming (SSE, `stream_options.include_usage`) and non-streaming; `usage` with `prompt_tokens_details.cached_tokens` |
| `GET /v1/models` | model id and `max_model_len` |
| `GET /metrics` | vLLM names (`vllm:num_requests_running`, `vllm:num_requests_waiting`, `vllm:kv_cache_usage_perc`, `vllm:prefix_cache_queries_total`, `vllm:prefix_cache_hits_total`, `vllm:prompt_tokens_total`, `vllm:generation_tokens_total`) plus `mock_requests_total`, `mock_requests_finished_total`, `mock_requests_cancelled_total`, `mock_engine_cancelled_total`, `mock_engine_steps_total`, `mock_faults_total{kind}` |
| admin `GET/POST /mock/faults[?backend=N]` | per-backend faults (JSON below); without `backend`, all |
| admin `GET /mock/stats` | engine snapshot per backend |

Token counting: `⌈UTF-8 bytes ÷ 4⌉` of the rendered prompt plus 4 per message. Output tokens are
4-byte words, so `usage` is exact by construction (used by the billing accuracy checker).

Output length, first match wins: `"mock": {"output_tokens": N}` in the body, header
`X-Mock-Output-Tokens`, `max_completion_tokens`, `max_tokens` (finish reason `length`), `-default-output`.

Faults (admin API, or per request as `"mock": {"fault": {...}}`):

```json
{"error_rate": 0.1, "error_status": 503, "header_delay_ms": 200,
 "cut_rate": 0.05, "cut_after_tokens": 10, "stall_rate": 0.05, "stall_after_tokens": 5, "stall_ms": 3000}
```

## Run

```bash
go run ./cmd/mockllm -backends 3 -port 18001 -admin-port 18000 -profile a100-35b
```

Profiles: `a100-35b` (fitted below), `4090-35b` (estimate: A100 scaled by bandwidth and compute,
200K context, prefix caching on; replace with measured values after the 4090 runs), `instant`
(no model cost, for measuring the gateway's own overhead), `paced` (30 tokens/s per stream at any
concurrency, for holding thousands of streams). `-prefix-caching on|off|profile`.

## Tests

```bash
go test -race ./...                                     # unit, HTTP, cancellation, faults, real-time vs virtual time
go test -run='^$' -fuzz=FuzzPrompt -fuzztime=30s ./server/
go run ./cmd/calibrate        # model vs A100 table, in virtual time (about one second)
go run ./cmd/calibrate -fit   # refit the cost parameters
```

The real-time driver matches the virtual-time engine: short, concurrency 8, TTFT p50 278 vs 275 ms,
TPOT p50 9.41 vs 9.41 ms.

## Calibration (2026-11-23, profile `a100-35b`)

Fitted: `StepBase` 7.2 ms, `PerDecodeSeq` 267 µs, `PerContextToken` 15 ns, `PerPrefillToken` 39 µs,
`RequestOverhead` 100 ms, `PerInputTokenOverhead` 15 µs. Load as in `vllm bench serve`
(closed loop at fixed concurrency). Times in ms; error = mock ÷ A100 − 1 on p50; * = acceptance set.

| scenario | conc | out tok/s A100 / mock | TTFT p50 A100 / mock | TTFT p99 A100 / mock | TPOT p50 A100 / mock | TPOT p99 A100 / mock | p50 error TTFT, TPOT |
|---|---|---|---|---|---|---|---|
| short | 1 | 126 / 125 | 124 / 135 | 128 / 135 | 7.4 / 7.5 | 7.5 / 7.5 | +9%, +1% * |
| short | 8 | 658 / 766 | 301 / 275 | 351 / 275 | 11.0 / 9.4 | 11.3 / 9.4 | −9%, −14% * |
| short | 32 | 1514 / 1690 | 652 / 594 | 909 / 766 | 18.6 / 16.7 | 20.0 / 17.3 | −9%, −10% * |
| short | 64 | 2132 / 2118 | 930 / 1062 | 1599 / 1437 | 26.5 / 26.1 | 28.8 / 28.6 | +14%, −2% * |
| short | 128 | 2603 / 2427 | 1042 / 1676 | 9753 / 2825 | 40.9 / 46.2 | 43.6 / 51.0 | +61%, +13% |
| short | 256 | 2664 / 2435 | 12339 / 13764 | 21596 / 16222 | 42.1 / 51.2 | 44.1 / 52.1 | +12%, +22% |
| long | 1 | 106 / 103 | 483 / 550 | 542 / 550 | 7.5 / 7.6 | 7.5 / 7.6 | +14%, +1% * |
| long | 8 | 529 / 376 | 872 / 1999 | 985 / 2853 | 11.6 / 13.4 | 13.8 / 19.1 | **+129%**, +16% * |
| long | 32 | 533 / 527 | 4570 / 4663 | 8207 / 10854 | 43.5 / 41.9 | 63.5 / 57.2 | +2%, −4% * |
| long | 64 | 525 / 564 | 8558 / 3115 | 19117 / 21723 | 99.0 / 99.2 | 129.1 / 108.0 | **−64%**, +0% * |
| long | 128 | 452 / 576 | 39463 / 15340 | 62833 / 51167 | 138.6 / 145.8 | 161.2 / 147.5 | −61%, +5% |
| long | 256 | 444 / 578 | 104658 / 75606 | 137209 / 103214 | 139.2 / 147.5 | 165.1 / 147.7 | −28%, +6% |
| sharegpt | 8 | 528 / 623 | 139 / 130 | 191 / 299 | 12.9 / 9.5 | 60.4 / 11.8 | −6%, −26% |
| sharegpt | 64 | 1503 / 1724 | 240 / 174 | 961 / 1114 | 36.8 / 28.3 | 145.0 / 38.1 | −28%, −23% |
| sharegpt | 128 | 2056 / 2120 | 703 / 237 | 1667 / 2191 | 53.2 / 51.6 | 152.7 / 84.3 | −66%, −3% |

**Result against the tolerance (P0-2, ±20% on p50, short and long, concurrency 1–64): 14 of 16
values pass.** Saturation throughput, the knees (short ~64–128, long ~8–32) and TPOT growth with
load are reproduced; TPOT p50 is within 16% everywhere in the acceptance set.

Known deviations:

1. **Long-prompt bursts** (long × 8 and × 64, TTFT p50): the real server prefilled a burst of eight
   8K prompts in under 1 s, yet a single 8K prompt took 0.48 s; no linear cost model fits both, and
   the two misses pull in opposite directions. Likely causes: per-request frontend work that the
   model treats as parallel, and vLLM scheduling details. Steady-state behaviour (long × 32) fits.
2. **Mixed lengths** (`sharegpt`): the mock uses synthetic lengths (lognormal plus an 8% long tail),
   not the dataset, and underestimates the TPOT p99 spike (38 vs 145 ms at 64). The direction is
   right, the size is not. Replaying real length traces (gateway journal, phase 12) would fix it.
3. **Overload** (short × 128): TTFT p99 is too low because the model admits without the bursty
   queueing the real server showed.

Recalibrate with the same command once the 4090 matrix runs (`inference-serving/docs/tuning-plan.md` T1).
