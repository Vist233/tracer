# Phase 0 brief: mock upstream (module M0)

Status: **approved 2026-11-23 (D-38)**: all recommendations in §6 accepted; the mock is a standalone tool
outside the gateway's scope (`tools/mockllm`, own Go module); the prediction exercise (§7) was skipped.

**Built 2026-11-23**: `tools/mockllm` (README there). Tests pass with `-race`; real-time driver matches
the virtual-time engine; calibration 14 of 16 p50 values within ±20% (two long-prompt burst values miss,
mixed-length p99 spike underestimated; details and causes in the tool's README). Model refined during
fitting: decode cost per context token, and per-input-token frontend overhead.

## 1. Problem

Every later phase needs an upstream that behaves like our real vLLM backends under load, without
GPUs: reproducible, cheap, able to run three "GPUs" on a laptop, and able to fail on command.
If the mock is too simple, the gateway will be tuned for a world that does not exist: for example,
a mock with fixed latency cannot show why in-flight **prefill tokens** are the right load signal
(results.md finding 5), and cannot show chunked-prefill stalls (finding 3), which are the reasons
behind our router design.

So the mock is not a stub. It is a **small model of an LLM inference engine**, calibrated on the
A100 measurements, and the same model later drives the offline simulator (design.md §4.2).

## 2. Ideas to understand first

### 2.1 How vLLM spends its time

A vLLM server runs a loop of **engine steps**. Each step is one forward pass of the model over a batch
that mixes two kinds of work:

| Work | What | Cost driver | Measured on A100 (35B-A3B) |
|---|---|---|---|
| **Prefill** | read the prompt, fill the KV cache, produce the first token | compute; ∝ input tokens | ~17–21K tokens/s → an 8K prompt alone ≈ 0.4–0.5 s |
| **Decode** | one new token for each running sequence | memory bandwidth; each step reads all weights once, plus a little per sequence | 1 stream: 7.4 ms/token; 64 streams: ~26 ms/token |

Three rules decide everything:

1. **Continuous batching**: new requests join the running batch at the next step; finished ones
   leave. Up to `max-num-seqs` (128) sequences run at once; others wait.
2. **Chunked prefill with a token budget per step** (`max-num-batched-tokens`, 8,192): each step
   first gives one token to every decoding sequence, then fills the rest of the budget with prompt
   chunks. A big prompt makes that step long, and **every decoding stream waits for it**. That is the
   TPOT p99 spike in the mixed (ShareGPT) runs.
3. **KV cache** holds the tokens of every running sequence; if it is full, new sequences wait.
   On our hardware it is not the binding limit (finding 4), but the mock models it.

### 2.2 The metrics

- **TTFT** = queue wait + prefill (possibly over several steps) + one step.
- **TPOT** = average step length while a sequence decodes. It grows with the batch size and jumps
  whenever a prefill chunk shares the step.
- **Goodput** = requests per second meeting TTFT p99 < 2 s and TPOT ≤ 33 ms (first-principles.md §2).

### 2.3 Queueing as load rises

While capacity is free, latency barely moves with load. Near capacity, waiting time grows sharply,
and past it (more than 128 sequences, or more prefill than the GPU can do) TTFT grows without bound:
short chat TTFT p99 went from 1.6 s at 64 to 9.8 s at 128 and 21.6 s at 256.

## 3. Design

### 3.1 Two layers (design.md P4: functional core, imperative shell)

```
internal/engine     pure model of one backend: Submit(seq), Cancel(id), Step(now) → (events, next step time)
                    no goroutines, no clock, no I/O; deterministic for a given seed
cmd/mockllm         HTTP shell: OpenAI API, SSE, /metrics; drives one engine per backend in real time
cmd/sim (phase 3)   drives the same engine in virtual time, thousands of times faster
```

The calibration (§5) runs the engine in **virtual time**, so checking the model against the A100
table takes seconds, not hours.

### 3.2 Engine model (one step)

```
budget = max_batched_tokens
decode_set  = all sequences in decode (≤ max_num_seqs), 1 token each        → budget -= len(decode_set)
prefill_set = waiting/prefilling sequences in arrival order, chunks until budget is used,
              admitted only if a slot (max_num_seqs) and KV room exist
step_time   = t_base + t_seq × len(decode_set) + t_tok × prefill_tokens_in_step
after the step: decode sequences emit one token; a sequence whose prompt finished emits its first token
```

| Parameter | Meaning | First fit from A100 data |
|---|---|---|
| `t_base` | fixed cost of one forward pass (reading the weights) | ~7 ms |
| `t_seq` | extra cost per decoding sequence | ~0.24 ms |
| `t_tok` | cost per prefill token | ~0.05 ms (≈ 20K tokens/s) |
| `t_req` | fixed per-request cost before the first step (HTTP, tokenizer, scheduling) | ~50–100 ms |
| `max_num_seqs`, `max_batched_tokens`, `kv_tokens` | same as the vLLM flags | 128, 8,192, 743K |
| prefix cache | block size, on/off; cached blocks skip prefill | 2,096-token blocks (hybrid model, results.md) |

Profiles: `a100-35b` (fitted), `4090-35b` (A100 scaled: decode ×1.5 slower from bandwidth, prefill
×1.6 slower from compute; replaced by measured values once the 4090s run), `instant` (zero cost, for
measuring the gateway's own overhead, E1).

### 3.3 What the mock exposes

| Endpoint / feature | Behaviour |
|---|---|
| `POST /v1/chat/completions` | streaming (SSE, `include_usage`) and non-streaming; tool calls and `reasoning_content` echoed in shape; output length from `max_tokens`, or from a `mock` extension field / header for tests |
| `GET /v1/models` | model id, `max_model_len` |
| `GET /metrics` | vLLM metric names the gateway will scrape: `vllm:num_requests_running`, `vllm:num_requests_waiting`, `vllm:kv_cache_usage_perc`, prefix-cache queries and hits, plus mock-only counters (cancelled requests, tokens produced) |
| Token count | deterministic tokenizer (§6 P0-3); `usage` is exact, so billing can be checked against it |
| Cancellation | client disconnect removes the sequence at the next step; counted (scorecard: 100% cancelled) |
| Fault injection | error rate, HTTP 429/500/503, delay before headers, stream cut after N tokens, stall for T, slow reading |
| Several backends | one process, N engines on N ports (`-backends 3`) |
| Control | `POST /mock/config` on a private port to change profile or faults during a test |

Dependencies: standard library only.

## 4. Pitfalls

- **Timer precision**: steps are milliseconds; Go timers are fine, but `time.Sleep` per stream would
  not be. One goroutine per engine runs the loop; streams only read from channels.
- **Slow clients**: a stream that reads slowly must not slow the engine (vLLM does not wait for
  clients). Per-stream buffers are bounded; overflow is a recorded event.
- **Fitting only averages**: p99 comes from the interaction of prefill and decode, so the check uses
  p50 and p99 and the knees, not one throughput number.
- **Over-fitting**: the model has five parameters; if it needs more to fit, the model is wrong, not
  the parameters.

## 5. Tests and standards for this phase (D-22)

| Check | How | Pass |
|---|---|---|
| Engine rules | table-driven unit tests: budget split, slot limit, KV limit, chunking, prefix hits, cancel | all pass, `-race` clean |
| **Calibration** | replay the A100 matrix (short 512/256, long 8192/256, ShareGPT-like lengths; concurrency 1–256, closed loop like `vllm bench serve`) in virtual time | §6 P0-2 tolerance met; knees at the same concurrency levels |
| Real-time driver | same scenarios against the HTTP mock with a small closed-loop client | within 5% of virtual-time results up to 256 streams |
| API shape | golden tests of SSE frames, `usage`, errors; the OpenAI Python client and `vllm bench serve` can talk to it | pass |
| Robustness | fuzz the request parser (`testing.F`) | no panic |
| Standards | `gofmt`, `go vet`, `go test -race ./...` | clean |

Output of the phase: the calibration table (mock vs A100, per scenario and concurrency) and one chart
of mock vs measured curves, added to `benchmarks.html` style.

## 6. Decisions for the owner

| # | Question | Options | Recommendation |
|---|---|---|---|
| P0-1 | Fidelity of the mock | A: step-level engine model (§3.2) · B: formula (TTFT = a + b × input, TPOT = f(concurrency)) | **A**: B cannot produce chunked-prefill stalls or the prefill-token effect, which the router is built on |
| P0-2 | Calibration tolerance | p50 TTFT and TPOT within ±20% of the A100 table for short and long at concurrency 1–64; knees at the same levels; ShareGPT TPOT p99 spike reproduced in kind | as stated |
| P0-3 | Token counting in the mock | A: ⌈UTF-8 bytes ÷ 4⌉ · B: whitespace and punctuation split · C: real Qwen tokenizer | **A**: deterministic, no dependency; the gateway's estimator is a separate knob (design.md §4) |
| P0-4 | Backends per process | A: one process, N ports · B: one process per backend | **A**: simpler experiments; B possible later by running A with N=1 |
| P0-5 | 4090 profile before real data | A: scale A100 by bandwidth and compute ratios · B: wait for measurements | **A**, marked as an estimate |

AI defaults (no decision needed, overturn any time): Go module path `github.com/Vist233/tracer`; one repository
layout as architecture §2a; the mock listens on `127.0.0.1` only by default.

## 7. Prediction exercise (before seeing any mock output)

Using only §2 and §3.2, write down your estimates. After the mock runs, we compare and discuss
every gap; the gaps are where the understanding is.

1. One short request alone (512 in, 256 out): TTFT? TPOT? Total time?
2. 64 short requests at once: TPOT p50? Why higher than (1)?
3. 8 long requests (8,192 in) arriving together: TTFT of the first and of the last?
4. 100 short streams are decoding; one 8,192-token prompt arrives. What happens to those 100 streams'
   token timing during the next steps? How long is the stall?
5. Same as 4, but `max_batched_tokens` = 2,048. What changes for the 100 streams, and for the long
   request's TTFT?
6. Short chat: at what concurrency does TTFT p99 pass 2 s, and why there?
7. If the gateway only counted requests per backend, which backend would it wrongly think is
   lighter: one with 3 long prompts in prefill, or one with 20 short streams decoding?
