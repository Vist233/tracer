# Step 3.1: channels and capacity (brief, for the owner's review)

Decisions D-46 and D-47. Nothing here is built yet. Facts marked † were read from provider documentation
on 2026-11-25 and must be checked again before a channel goes live.

## 1. First principles

A **channel** is one place a request can be sent: an address, a key, a set of models, a price and a
**capacity**. The router decides on those facts only and never knows provider names. A provider is a
row of configuration; code is needed only for a new *wire protocol*.

## 2. Providers

| Provider | Protocol | Adapter | Notes |
|---|---|---|---|
| own vLLM (A100 trials, later 3 × 4090) | OpenAI chat | phase 1 code | capacity from measurement, load from `/metrics` |
| DeepSeek, OpenAI | OpenAI chat | mapping table only | thinking and max-output parameter names differ |
| Anthropic | Messages | **new adapter** (request, stream events, usage, errors) | built after the OpenAI-style channels work |
| DashScope China / Singapore | OpenAI chat | mapping table | separate base URLs; keys are region-bound and cannot be used across regions† |
| OpenCode Go | OpenAI chat and others, per model† | mapping table where OpenAI chat | 5-hour, weekly and monthly limits in dollars; weekly reset Monday 00:00 UTC; base URL differs between documentation pages† |
| Command Code | OpenAI chat and Messages† | mapping table | credits; no 5-hour or weekly window found in its documentation† |

**Region switch.** China and Singapore are two channels of one model, each with its own key. The owner
enables either, orders them, or lets one take over when the other fails. A cross-region failover
moves user data between countries, so it is off unless the channel says so.

## 3. Configuration (changed without a code change)

```json
{"id": "dashscope-sg", "kind": "openai_chat", "base_url": "https://…", "key_envs": ["DASHSCOPE_SG_KEY"],
 "models": {"qwen3.6": "provider-model-name"}, "enabled": true, "failover_to": [],
 "billing": "api", "limits": {"rpm": 600, "input_tpm": 1000000, "output_tpm": null, "concurrent": 100}}

{"id": "plan-a", "kind": "openai_chat", "billing": "plan", "use": "own_agents", "expires_at": "2026-12-31T00:00:00Z",
 "windows": [{"name": "5h", "length": "5h", "anchor": "first_use", "unit": "usd", "amount": 12},
             {"name": "week", "length": "168h", "anchor": "mon 00:00 UTC", "unit": "usd", "amount": 30}]}
```

Keys are references to the environment, never values. The numbers are examples. Changes are validated whole and
swapped atomically (`atomic.Pointer`): a bad edit keeps the old configuration, and open requests finish
on the channel they started on.

## 4. Capacity: one interface, three kinds

The router asks each channel two questions: *can it take this request now?* and *if not, when?*

| Kind | Limit | Known from | When full |
|---|---|---|---|
| own GPU | in-flight prefill tokens + running streams (O-3) | measured, plus `/metrics` | queue with a deadline, or spill over |
| metered API | RPM, TPM (input/output), concurrent requests, plus our money budget | configured; corrected by rate-limit headers and 429 `Retry-After` | skip until the window frees |
| coding plan | several windows at once (5 h, week, month), in requests, tokens or dollars, plus a plan expiry | configured amounts + our own counting, corrected by the provider's "exceeded, resets at" answer | skip until the reset time |

Rules:

- Reserve before sending (estimated input + output cap), settle with the real usage, the same as
  billing. Two requests must not both take the last slot.
- All windows of a channel must have room; the reset time reported is the latest blocking one.
- Our count can be wrong (the plan may also be used elsewhere), so the provider's answer always wins.
- A plan nearing its reset with quota left is preferred over a paid API: unused quota is lost.
- Never retry a 429 on the same key before its reset.

## 5. Plans are for the owner's agents only (safety default)

Alibaba documents its Coding Plan endpoint as being for interactive AI coding tools and **not for
backend services**†, and says mixing plan and metered URLs and keys causes unexpected charges†.
Subscription terms differ and may forbid proxying or sharing. Therefore:

- `billing: plan` requires `use: own_agents`; public keys can never be routed to it (enforced, tested).
- Each plan is enabled only after its terms have been read and the owner has confirmed they allow use
  through a private gateway. A forbidden plan is not added.

## 6. Open for the owner

1. Budgets: money per hour, per day and per run, per channel and in total (O-2, amounts missing).
2. Which plans exist, and whether their terms allow this use.
3. Provisional GPU limits (O-3): proposed from the step-2 capacity results.
4. Anthropic Messages adapter now or after E3–E6 (recommended: after).
5. Are OpenCode and Command Code meant as *upstreams* (assumed here) or as *clients* of the gateway?
   As clients they only need an OpenAI-compatible URL, which exists.

## 7. Tests

Golden request bodies per provider; a plan is never chosen for a public key; every window type at its
edge with a fake clock (first-use anchor, weekly anchor, two windows at once); concurrent reservations never
pass a limit (race); 429 with and without `Retry-After`; bad configuration keeps the old one; swap under load.

## Sources

Alibaba Model Studio [base URL](https://www.alibabacloud.com/help/en/model-studio/base-url) and
[coding plan](https://www.alibabacloud.com/help/en/model-studio/coding-plan-quickstart);
OpenCode [Go](https://opencode.ai/docs/go/); Command Code
[provider API](https://commandcode.ai/docs/provider-api) and
[limits](https://commandcode.ai/docs/resources/pricing-limits).
