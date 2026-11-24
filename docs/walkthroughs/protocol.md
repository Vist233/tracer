# Walk-through: protocol (hop 2)

Plain-language explanations of the protocol module, written for the owner's two-minute explanation.
Code: `internal/protocol`, `internal/jsonscan`. Decisions: D-42.

## ClassifyChunk: reading one stream event

### What a stream looks like

While the model answers, the upstream sends one small JSON message per token (an "event"):

```
data: {"choices":[{"delta":{"content":"Hel"}}],"usage":null}
data: {"choices":[{"delta":{"content":"lo"}}],"usage":null}
data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":null}
data: {"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":2}}
data: [DONE]
```

The gateway forwards every event to the client unchanged. It only needs to *know* four things about
each one, and it must know them **before** forwarding, because one of them decides whether the event
is forwarded at all.

### The four questions, and why the gateway asks them

| Question | Where it is in the event | Why the gateway needs it |
|---|---|---|
| **Is this the usage record?** | top-level `usage` is an object (not `null`) | exact token counts for billing and limits; and if the client did not ask for usage (the gateway forced it, P1-7), this event is dropped instead of forwarded |
| **Why did the answer stop?** | `choices[i].finish_reason` (`stop`, `length`, `tool_calls`) | recorded per request; `length` means the output limit cut the answer |
| **Is this an error?** | top-level `error` object | the stream failed; the gateway records the reason and ends the stream with an error event (P1-5) |
| **Does it carry content?** | `choices[i].delta` has non-empty `content`, `reasoning_content` or `tool_calls` | the first event with content is the real "first token" for TTFT; the role-only first event is not |

### How it answers them: by structure, not by searching text

A JSON event is a tree. ClassifyChunk walks the tree once with the scanner and looks only at the
branches that matter:

```
event
├── usage        ← an object here = the usage record; read the numbers
├── choices
│   └── [each]
│       ├── finish_reason  ← read the word
│       └── delta
│           ├── content            ← non-empty = has content (text itself never decoded)
│           ├── reasoning_content  ← same
│           └── tool_calls         ← non-empty array = has content
├── error        ← an object here = upstream error; read the message
└── anything else (id, model, created, ...) ← checked and skipped
```

Why "by structure" matters: the model can write any text, including the literal characters
`"usage":{"prompt_tokens":999}`. In the event that text sits *inside* the `content` string, so the
walk sees it as the value of `content`, never as the top-level `usage` branch. Likewise, a provider
that nests its own `usage` inside some other object (`{"x_provider":{"usage":{...}}}`) is on a
different branch and is ignored. A substring search would be fooled by both; the tree walk cannot be.
Both cases are in the tests (`chunk_test.go`).

### What it costs

One walk over a typical 200-byte event: about 290 ns, so a 2,000-token answer costs well under a
millisecond of gateway CPU in total. Splitting the stream into events costs another 85 ns per event.
It makes 5 small allocations per event; removing them is backlog item OPT-1 (optimizations.md),
waiting for load-test numbers.

### Same function, non-stream responses

A non-stream response is one big JSON object with the same shape (`message` instead of `delta`), so
ClassifyChunk reads its usage and finish reason too. One piece of code, two uses.
