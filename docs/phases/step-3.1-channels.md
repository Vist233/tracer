# Step 3.1: channels and capacity (design and execution)

Decisions D-46 to D-49. Design only: nothing in §3–§7 is built yet. Facts marked † come from
provider documentation (2026-11-25); facts marked ‡ were measured against the live APIs the same day.

## 1. What was found (live calls, direct and through the real gateway)

| # | Finding | Consequence |
|---|---|---|
| F1 | "1017" is the *version* of DeepSeek's flash model (`DeepSeek-V4.1-Flash-1017`†); the callable id is `deepseek-flash`‡ (Command Code: `deepseek/deepseek-v4.1-flash`‡) | the public name, the upstream id and the version are three different facts; model mapping is per channel |
| F2 | the same model, asked the same way: first content 0.33 s direct at DeepSeek, 3.1 s at Command Code‡ (one call each, not a benchmark) | a channel's speed must be measured by us, not assumed from the model |
| F3 | the first probe blamed Command Code for ignoring `thinking: disabled`; that was **our request**. Each provider has its own spelling (§1.1) and several silently ignore the others'‡ | thinking control is a mapping in the profile, verified by a live test that reads `reasoning_tokens` |
| F4 | Command Code puts a running usage on every event and packs several tokens into one event; DeepSeek sends usage once, on the finish event‡ | last usage wins; event count is not token count; a cut stream keeps a *partial* usage (now labelled so) |
| F5 | DeepSeek can send headers and empty lines or `: keep-alive` comments for up to 10 minutes before the answer† | found two keep-alive gaps in the gateway: BUG-17 and BUG-18 (fixed) |
| F6 | error status and fields differ (bad parameter: DeepSeek 422, Command Code 400; an upstream error nested as a JSON *string* inside `message`; a 401 that echoes the end of the key)‡ | one error normalizer, tested on recorded bodies; 401 text is never forwarded (already true) |
| F7 | the overhead metric counted dialling and early headers as the gateway's own time (277 and 882 ms shown) | BUG-19 (fixed): connecting has its own histogram |
| F8 | neither provider sent a rate-limit or reset header on a successful answer‡ | remaining quota cannot be read in advance; count ourselves and believe the refusal |
| F9 | limits: DeepSeek by concurrency (2,500 for flash, per account) with 429 and no documented reset†; Command Code by rolling 5-hour and 7-day credit windows that open on the first request, shown as a relative time in its CLI†; its provider plan page says no windows† | the limit kind is configuration per channel |
| F10 | OpenCode Go has a usage endpoint with `resetsAt` (ISO time)†; its own client reads the reset from `retry-after`, for the error type `GoUsageLimitError` (from a third-party mirror, to verify) | a reset time can arrive in three forms: header, JSON field, text |

### 1.1 Thinking control, measured‡ (17 × 23, one call each; "ignored" = status 200 and it still thought)

| Request | DeepSeek | DashScope CN | Command Code |
|---|---|---|---|
| `reasoning_effort: "none"` | **off** | **off** | 400 |
| `reasoning_effort: "off"` | 422 | 400 | **off** |
| `thinking: {type: disabled}` | **off** | **off** | ignored |
| `enable_thinking: false` | ignored | **off** | ignored |
| `chat_template_kwargs.enable_thinking: false` | ignored | **off** | ignored |
| `reasoning: {enabled: false}` or `{effort: none}` | ignored | ignored | ignored |
| `reasoning_effort: low / high` | accepted | accepted | accepted |

Lesson: *ignored* is worse than *refused*. The gateway accepts one public spelling, translates it, and refuses
spellings the profile does not know, so a client can never pay for thinking it turned off.

### 1.2 Keys and regions‡

- The local DashScope key is **China, pay-as-you-go** (China endpoint 200 with 191 models, international 401, not a
  coding-plan key). Its flash id is `deepseek-v4.1-flash-1017`. A Singapore channel needs its own key.
- The OpenCode key has no Go subscription (`EntitlementError`, 403, on the usage endpoint). Its free flash
  model answered 429 `FreeUsageLimitError` with no time, so OpenCode's parameters are **not measured yet**. Its unknown-model
  error is 400 `server_error`.
- Command Code's credits endpoint (`/alpha/billing/credits`, undocumented) works with the key and gives `windowLimits.fiveHour`
  and `.weekly`, each with `used`, `cap`, `exceeded`, `resetAt` (an integer; Magpie reads it as milliseconds). Values are private and not stored.

### 1.3 What Magpie does (yetone/magpie, MIT, commit e6f4af3; read, not copied)

| Idea | Magpie | Taken? |
|---|---|---|
| 429 is three things | per-minute rate, plan window used up, out of money; decided by words, with the vendor's named time first | yes, as verdicts `rate`, `plan`, `money`; structured fields before words |
| vendor time sources | body first (`resets_at`, "resets in", a date with an offset), then headers | yes |
| how far a time is trusted | a `Retry-After` header for at most an hour; a reset named in the body up to 8 days, a month if it says monthly | yes |
| no time given | rate: about a minute; plan: about a quarter of an hour; overload: 30 s, never climbing | yes, as configurable defaults |
| out of money | 30 min → 2 h → 8 h → 24 h → 3 d → 7 d, reset by a success | yes |
| outage | after 1, 2, 5, 10 min a background model-list request; a rest whose end the vendor named is never probed early | yes; a list proves the vendor, not the model, so a failed request after it stops the probing |
| scope | a limit about one model rests that model only; "other models still work" wording | yes (`Scope`) |
| an error inside a 200 | read as the status it stands for | yes (extends BUG-13/14) |
| Command Code plan | reads the credits endpoint above | yes, as an optional background reader, off the request path |
| Command Code streams | a whole reply always has a finish reason; without one it was cut | already so (BUG-12 rules) |
| ~60 vendors' wordings | hundreds of patterns | **no**: our four providers only, each pattern from a recorded body |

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

## 3. Modules, checked against the design principles (design.md §1)

Four new modules. Each hides exactly one decision that may change:

| Module | Interface (all of it) | Hides (P2) | Kind (P4) |
|---|---|---|---|
| `provider` (profiles) | `Profile.Request(chat) (body, *Error)`, `Profile.Classify(status, header, body, now) Verdict` | how one provider spells things | pure, data + functions |
| `capacity` | `Reserve(need) (Lease, until)`, `Lease.Settle(used)`, `Lease.Cancel()`, `Cool(scope, until)` | how limits are counted | state, no I/O, injected clock |
| `channel` (table) | `Snapshot() *Table` (atomic) | where configuration comes from and how it is swapped | shell |
| `route` (first version) | `Candidates(model, grants, table, capacity, now) []Choice` | order and eligibility | pure |

```
route.Candidates ─► capacity.Reserve ─► provider.Request ─► proxy sends ─► provider.Classify ─► Settle / Cool
   (pure)              (counters)            (pure)           (I/O)             (pure)             (counters)
```

| Principle | How this design keeps it | What would break it |
|---|---|---|
| P1 deep, narrow | `capacity` hides windows, budgets, cooldowns behind four methods | a method per limit type |
| P2 one hidden decision | a provider's change touches one profile file and its recorded bodies | `if channel.Name ==` anywhere |
| P3 policy ≠ mechanism | `route` decides, `proxy` sends; retry asks `route` again instead of knowing channels | a retry loop with channel rules in `proxy` |
| P4 pure core | request mapping, classification and routing take facts and return values; tests need no network | reading the clock or the table inside a profile |
| P5 ports only at edges | no interface for `capacity` (one implementation); profiles are values, not interfaces | `type CapacityManager interface` |
| P6 one composition root | only `cmd/gateway` joins the four; they do not import each other (archtest) | `provider` importing `capacity` |
| P7 configuration is data | order, limits, profile overrides are JSON; a variant is a file | a constant for a timeout |
| P8 determinism | `now` and jitter source are parameters | `time.Now()` (now refused by the static rules) |
| P9 explicit errors | every refusal is a `Verdict` with kind, scope and time | a bare `error` string |
| P10 measured | each candidate tried is in the log line with its verdict and wait | a silent retry |

Dependency direction: `reqctx`/`protocol` ← `provider`, `capacity`, `channel`, `route` ← `cmd`. `proxy` receives the functions
it needs as fields, the way it already receives its upstream.

### 3.1 Verdicts

| Verdict | Examples | Default rest when no time is given | Scope | Next channel? |
|---|---|---|---|---|
| `client` | 400, 413, 422 | none | – | no |
| `auth` | 401, 403 | until the configuration changes | key | yes |
| `money` | 402, "insufficient balance" | ladder 30 min … 7 d | channel | yes |
| `rate` | 429 per minute, concurrency | 60 s with jitter | model or key | yes |
| `plan` | 429 window used up | 15 min | channel | yes |
| `overload` | 502, 503, 504, connect error, no first byte | 30 s | channel | yes |
| `cut` | broken after the first byte | counts toward the breaker | channel | no |

A named time always replaces the default (bounds: header ≤ 1 h, body ≤ 8 d, monthly ≤ 31 d; past or absurd → default).

### 3.2 Profiles: official first, tunable for hosts

A profile is data with a small set of named transformations. Built-in and tested live: `vllm`, `deepseek`, `dashscope`
(CN and SG share it, only URL and key differ), `openai`, `commandcode`, `opencode`. DeepSeek, DashScope and OpenAI are *official* APIs of the
model's maker; OpenCode and Command Code are *hosts* that run or resell models, so their behaviour may differ per model and change.
Every field can be overridden per channel and per model:

```json
"profile": "commandcode",
"overrides": {"thinking": {"off": {"reasoning_effort": "off"}, "low": {"reasoning_effort": "low"}},
              "max_tokens_key": "max_tokens", "max_output": 200000, "drop": ["logprobs"], "set": {"top_p": 0.95},
              "headers": {"x-cmd-zdr": "1"}, "usage": "every_event", "on_unknown_param": "refuse"}
```

- `on_unknown_param`: `refuse` (default) or `pass`. Known parameters are always translated, never dropped silently.
- `headers` may not set Authorization, Host or any client-identity header (whitelist stays, D-43).
- Validation builds one sample request per channel at load time, so a bad override fails the reload, not a user.
- DashScope's thinking control takes both its own and the OpenAI spelling; the profile sends `reasoning_effort`.

### 3.3 Order is yours: three places, one rule

1. **Default order** per public model: `"routing": {"deepseek-flash": {"order": ["deepseek", "dashscope-cn", "commandcode"], "mode": "ordered"}}`.
   `mode`: `ordered` (first eligible), `weighted`, later `load` (E3). `fallback: false` pins the first one.
2. **Per gateway key** (step 4.1): a key may carry its own order for a model, limited to channels it is granted.
3. **Admin API** (step 6): `GET/PUT /admin/routing/{model}`, the same JSON, validated, versioned with who and when, applied by
   the atomic swap, one call to roll back. A page can be put on top later; until step 6 it is the file plus SIGHUP reload.

The most specific order wins: key → model default. `GET /admin/routing/{model}/explain` (step 6) returns, for each channel, whether it is
eligible right now and why not (cooling until …, limit, not granted). The same explanation is in the request log.
Clients cannot choose a channel: that would let a public key reach a plan.

## 4. Configuration

Every limit accepts a number or `"infinity"`, and the default is infinity (D-48): nothing is refused until
the owner sets it, but everything is counted from the first day. So setting a limit later needs no new code.

```json
{"channels": [
  {"id": "deepseek", "kind": "openai_chat", "base_url": "https://api.deepseek.com", "key_envs": ["DEEPSEEK_API_KEY"],
   "models": {"deepseek-flash": {"upstream": "deepseek-flash", "limits": {"rpm": "infinity", "tpm": "infinity"}}},
   "limits": {"concurrent": 2500}, "budget_usd": {"hour": "infinity", "day": "infinity", "run": "infinity"}},
  {"id": "commandcode", "kind": "openai_chat", "base_url": "https://api.commandcode.ai/provider", "key_envs": ["COMMANDCODE_API_KEY"],
   "profile": "commandcode", "models": {"deepseek-flash": {"upstream": "deepseek/deepseek-v4.1-flash"}},
   "access": "granted_keys", "budget_usd": {"day": "infinity"}}],
 "routing": {"deepseek-flash": {"order": ["deepseek", "dashscope-cn", "commandcode"], "mode": "ordered", "fallback": true}}}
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
| 3.1d | profiles (§3.2), key pool, `routing` order (§3.3) | golden request bodies per profile; the §1.1 table as a live test; unknown parameter refused; an override cannot set an identity header |
| 3.1e | mock: limit windows, reset headers and bodies, early headers, per-event usage, comments | the live behaviours become reproducible faults |
| 3.1f | retry on the next channel before the first byte, retry budget | chaos: one channel refuses, the client sees success; a retry never doubles the bill |
| 3.1g | live smoke (opt-in `make live`, tiny, keys by env name) on both channels | both answer; log scanned for keys |
| 3.1h | stress + race on two mock channels, numbers into the scorecard | `make full`, `make stress` |

Order reason: pure functions first (b), then state (c), then wiring (d, f), so a failure has one place to be. Before each
step the owner sees the types; after it, a walk-through.

## 7. Open for the owner

1. GPU limits (O-3), from the step-2 capacity results.
2. Default order for `deepseek-flash`: proposed DeepSeek → DashScope CN → Command Code (official first). Configurable either way.
3. A Singapore DashScope key, if that region is wanted; an OpenCode key with a subscription, to measure it.

## Sources

[Magpie](https://github.com/yetone/magpie), [DeepSeek pricing and versions](https://api-docs.deepseek.com/quick_start/pricing),
[limits](https://api-docs.deepseek.com/quick_start/rate_limit), [errors](https://api-docs.deepseek.com/quick_start/error_codes);
Command Code [provider API](https://commandcode.ai/docs/provider-api), [limits](https://commandcode.ai/docs/resources/pricing-limits);
OpenCode [Go](https://opencode.ai/docs/go/); Alibaba [base URL](https://www.alibabacloud.com/help/en/model-studio/base-url).
