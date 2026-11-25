# Step 3.1: channels and capacity (design and execution)

Decisions D-46, D-47, D-48. Design only: nothing in §3–§7 is built yet. Facts marked † come from
provider documentation (2026-11-25); facts marked ‡ were measured against the live APIs the same day.

## 1. What was found (live calls, direct and through the real gateway)

| # | Finding | Consequence |
|---|---|---|
| F1 | "1017" is the *version* of DeepSeek's flash model (`DeepSeek-V4.1-Flash-1017`†); the callable id is `deepseek-flash`‡ (Command Code: `deepseek/deepseek-v4.1-flash`‡) | the public name, the upstream id and the version are three different facts; model mapping is per channel |
| F2 | the same model, asked the same way: first content 0.33 s direct at DeepSeek, 3.1 s at Command Code‡ (one call each, not a benchmark) | a channel's speed must be measured by us, not assumed from the model |
| F3 | `thinking: {type: disabled}` works at DeepSeek and is ignored by Command Code‡ | parameter support is a channel fact; an unsupported parameter is refused or documented, never silently dropped |
| F4 | Command Code puts a running usage on every event and packs several tokens into one event; DeepSeek sends usage once, on the finish event‡ | last usage wins; event count is not token count; a cut stream keeps a *partial* usage (now labelled so) |
| F5 | DeepSeek can send headers and empty lines or `: keep-alive` comments for up to 10 minutes before the answer† | found two keep-alive gaps in the gateway: BUG-17 and BUG-18 (fixed) |
| F6 | error status and fields differ (bad parameter: DeepSeek 422, Command Code 400; an upstream error nested as a JSON *string* inside `message`; a 401 that echoes the end of the key)‡ | one error normalizer, tested on recorded bodies; 401 text is never forwarded (already true) |
| F7 | the overhead metric counted dialling and early headers as the gateway's own time (277 and 882 ms shown) | BUG-19 (fixed): connecting has its own histogram |
| F8 | neither provider sent a rate-limit or reset header on a successful answer‡ | remaining quota cannot be read in advance; count ourselves and believe the refusal |
| F9 | limits: DeepSeek by concurrency (2,500 for flash, per account) with 429 and no documented reset†; Command Code by rolling 5-hour and 7-day credit windows that open on the first request, shown as a relative time in its CLI†; its provider plan page says no windows† | the limit kind is configuration per channel |
| F10 | OpenCode Go has a usage endpoint with `resetsAt` (ISO time)†; its own client reads the reset from `retry-after`, for the error type `GoUsageLimitError` (from a third-party mirror, to verify) | a reset time can arrive in three forms: header, JSON field, text |

Not verified: a real "limit reached" body from Command Code. We did not exhaust the quota on purpose. The parser
is built from F9/F10 and must be confirmed by the first real refusal (log the body once, sanitized).

## 2. Design rules

1. **Facts, not names.** The router sees protocol, models, capacity, price, health. No `if provider == …`.
2. **Configuration is data.** A new provider with a known protocol is a row, never code.
3. **The provider's answer wins** over our own count.
4. **Never wait blindly.** Every refusal produces a time; until then the channel is not eligible. No sleeping retries.
5. **Only retry what is safe**: nothing sent to the client yet, failure is retryable, and the retry budget allows it.
6. **Fail closed on money, fail open on optional facts.** Unknown price with a finite budget: refuse. Unknown quota: allow.
7. **No I/O on the decision.** Read one snapshot and a few atomics; background work refreshes them.
8. **Simple first.** Two channels, OpenAI-compatible only (D-48). No Anthropic adapter, no region failover, no plan scraping.

## 3. Modules

```
request → router asks eligible(model, key) → reserve(channel) → proxy sends → classify(result)
                    ▲                                                            │
              Snapshot (atomic.Pointer)  ◄── config reload        Cooldown / settle(channel)
```

| Module | Job | Hides |
|---|---|---|
| `upstream` | channel table, model and parameter mapping, key pool | provider differences |
| `upstream/classify` | pure function `(status, headers, body, now) → Verdict{Kind, RetryAt, Scope}` | every error dialect |
| `capacity` | windows, in-flight counts, cooldowns, budgets: `Reserve`, `Settle`, `Until` | counting |
| `proxy` | sends; retries on another channel before the first byte | connection and stream |

`Scope` says what is cooled: the key, the model on that channel, or the whole channel.

| Verdict | Examples | Action |
|---|---|---|
| `client_fault` | 400, 413, 422 | return to the client, no retry, no effect on health |
| `auth` | 401, 403 | take the key out until the configuration changes; alert |
| `out_of_money` | 402 | take the channel out; probe slowly |
| `limited` | 429, plan limit types | cool until `RetryAt`; next channel |
| `overloaded` | 502, 503, 504, connect error, timeout before the first byte | short backoff, breaker; next channel |
| `broken` | cut stream after the first byte | report to the client; counts toward the breaker; no retry |

**Reset time**, first match wins: `retry-after-ms`, `retry-after` (seconds or HTTP date), `x-ratelimit-reset*`, body fields
(`resetsAt`, `reset_at`, `resets_in`…), then the text form "Resets in 2h 41m". Bounds: not in the past, not beyond 31 days;
outside the bounds or absent → exponential backoff with jitter, 1 s to 5 min. At `RetryAt` one
request is let through as a probe (half-open); success opens the channel.

## 4. Configuration

Every limit accepts a number or `"infinity"`, and the default is infinity (D-48): nothing is refused until
the owner sets it, but everything is counted from the first day. So setting a limit later needs no new code.

```json
{"channels": [
  {"id": "deepseek", "kind": "openai_chat", "base_url": "https://api.deepseek.com", "key_envs": ["DEEPSEEK_API_KEY"],
   "models": {"deepseek-flash": {"upstream": "deepseek-flash", "limits": {"rpm": "infinity", "tpm": "infinity"}}},
   "limits": {"concurrent": 2500}, "budget_usd": {"hour": "infinity", "day": "infinity", "run": "infinity"}},
  {"id": "commandcode", "kind": "openai_chat", "base_url": "https://api.commandcode.ai/provider", "key_envs": ["COMMANDCODE_API_KEY"],
   "models": {"deepseek-flash": {"upstream": "deepseek/deepseek-v4.1-flash"}},
   "access": "granted_keys", "budget_usd": {"day": "infinity"}}],
 "routing": {"deepseek-flash": ["deepseek", "commandcode"]}}
```

- Limits exist at three levels, all must allow: **model on a channel**, **channel**, **global**.
- Budget counts money reserved + settled from the price table; periods are hour, day, run.
- `access: granted_keys`: only gateway API keys that were granted this channel may use it. The owner
  gives the agents' keys that grant (D-48). A public key has no grant, so it can never reach a plan. Until keys
  exist (step 4.1) such a channel is usable only by the static development key list.
- Not supported: Alibaba's China coding plan (D-48). Its documentation forbids backend use†; a later change may add others.

## 5. Concurrency

| Spot | Shared between | Tool | Why |
|---|---|---|---|
| channel table and routing | all requests, reload | `atomic.Pointer` snapshot | read by every request, replaced whole |
| in-flight count per channel and model | all requests | CAS (`casAdd`, BUG-10 lesson) | one number, bounded; never exceeds the limit even for an instant |
| RPM/TPM windows, plan windows, budgets | requests of one channel | one small mutex per channel | several numbers must be checked and taken *together*; taking three counters one after another can leave a half reservation |
| cooldown time | requests that fail, requests that choose | atomic max on a timestamp | a late answer with an earlier time must not shorten a cooldown; only a success probe clears it |
| half-open probe | all waiting requests | `atomic.Bool` CAS | exactly one probe, no stampede at the reset instant |
| reload while requests run | requests, reload | counters live outside the snapshot, keyed by channel id | a reload must not reset counts or lose in-flight ones |
| settle | the request's own goroutine | finalizer, once | a panic or cancel must still give the reservation back |

Reservation order over levels (model → channel → global) is fixed; a refusal at a later level returns the earlier ones.
No lock is held while sending. Reset stampede: the probe plus jitter on the rest.

Race tests that must exist: N goroutines against a limit (never above, ends at zero); a window turning over
during reservations; cooldown set by two failures in both orders; 1,000 requests at the reset instant → one probe;
reload in the middle of 2,000 streams; cancel between reserve and send; panic in a stage.

## 6. Execution: one step, one commit, each with its tests

| Step | Build | Proof |
|---|---|---|
| 3.1a | config: `channels`, infinity limits, validation; one-channel behaviour unchanged | table tests; the existing suite is green |
| 3.1b | `classify` as a pure function with recorded bodies (F6) | golden files, fuzz (never panics, bounded time), reset-time edges with a fake clock |
| 3.1c | `capacity`: in-flight, windows, cooldown, budget | property test against a slow exact model; race list §5 |
| 3.1d | model and parameter mapping in `upstream`; key pool | golden request bodies per channel; unsupported parameter refused (F3) |
| 3.1e | mock: limit windows, reset headers and bodies, early headers, per-event usage, comments | the live behaviours become reproducible faults |
| 3.1f | retry on the next channel before the first byte, retry budget | chaos: one channel refuses, the client sees success; a retry never doubles the bill |
| 3.1g | live smoke (opt-in `make live`, tiny, keys by env name) on both channels | both answer; log scanned for keys |
| 3.1h | stress + race on two mock channels, numbers into the scorecard | `make full`, `make stress` |

Order reason: pure functions first (b), then state (c), then wiring (d, f), so a failure has one place to be. Before each
step the owner sees the types; after it, a walk-through.

## 7. Open for the owner

1. GPU limits (O-3), from the step-2 capacity results.
2. Order for `deepseek-flash`: DeepSeek first then Command Code (proposed), or the reverse while plan quota lasts?
3. Unsupported parameter (F3): refuse with 400 (proposed) or pass and document?

## Sources

[DeepSeek pricing and versions](https://api-docs.deepseek.com/quick_start/pricing),
[limits](https://api-docs.deepseek.com/quick_start/rate_limit), [errors](https://api-docs.deepseek.com/quick_start/error_codes);
Command Code [provider API](https://commandcode.ai/docs/provider-api), [limits](https://commandcode.ai/docs/resources/pricing-limits);
OpenCode [Go](https://opencode.ai/docs/go/); Alibaba [base URL](https://www.alibabacloud.com/help/en/model-studio/base-url).
