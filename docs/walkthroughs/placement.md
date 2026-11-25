# Walk-through: placement (provider, capacity, route, dispatch)

## The path of one request, after parsing

1. **Table**: for each channel of the model, in your order: can it take one now? (`capacity.Ready`)
2. **Order**: the policy returns the order; today: feasible ones in your order (`route`).
3. **Take**: `capacity.Reserve` gives a lease, or somebody else took the last chance and the next place is tried.
4. **Say it in their words**: `provider.Translate` renames the model, adds usage, turns `reasoning_effort: none` into `off` for Command Code. The body is not copied: a list of slices and short inserts.
5. **Send**: `proxy.Send` relays the answer. It decides nothing.
6. **What did that mean?** `provider.Classify` turns a failure into a verdict: kind, what must rest, until when.
7. **Give back**: the lease ends exactly once. A rest is set, or a probe's success ends one.
8. **Again?** Only if the client has received nothing, the kind allows it, and fewer than three were sent.

Everything is written to the request log: the places, why not, each attempt with its verdict.

## Rests, in one picture

```
working ──overloads for 5 s without a sign of life, or one clear refusal──► resting until T ──T reached──► one probe
   ▲                                                         ▲                          │     │
   └───────────────────────── success ───────────────────────┼──────────────────────────┘     │
                                                             └────────── failure ─────────────┘
```

A named time is believed within bounds; without one: rate 60 s, plan 15 min, overload 30 s, money 30 min up to 7 days, credentials 10 min.

## What to change where

| Wish | Where |
|---|---|
| another provider that speaks OpenAI chat | a channel and a profile in the configuration |
| another order | `routing` in the configuration, then SIGHUP |
| a limit that a provider names in a new way | one rule in its profile, or one extractor in `classify.go` |
| our own windows or concurrency limits | `capacity` |
| a better algorithm | one function in `route` (allocation.md) |
| GPUs | rows with two more facts (step 3.2) |

## Two-minute version

Four small modules that do not know each other, joined in one place. Two are pure functions, one is state without I/O, one sends bytes without deciding. So each can be tested to the end: every sequence of
failures, a thousand users at the reset instant, every byte position of a cut stream.
