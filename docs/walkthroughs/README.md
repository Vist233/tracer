# Phase 1 walk-throughs

Plain-language explanations of every phase-1 module, for the owner's walk-through (execution-plan
§0: "owner can explain it in two minutes"). Read in data-flow order. Each page answers: what problem,
what the module does, what it hides, which first principle it follows, what it costs, how it is
tested, what went wrong while building it.

| # | Page | Modules | Hop |
|---|---|---|---|
| 1 | [foundation.md](foundation.md) | `config`, `clock`, `archtest`, `reqctx`, `pipeline` | the skeleton every hop uses |
| 2 | [server.md](server.md) | `server` | hop 1: the front door |
| 3 | [protocol.md](protocol.md) | `jsonscan`, `protocol`, `parse` | hop 2: reading the request; stream events |
| 4 | [proxy.md](proxy.md) | `proxy`, `cmd/gateway` | hops 9–10: send and relay |
| 5 | [telemetry.md](telemetry.md) | `telemetry`, `observe` | hop 12 (basic): numbers and the request log |
| 6 | [concurrency.md](concurrency.md) | all | every shared spot, the tool chosen and why |
| 7 | [testing.md](testing.md) | all | how correctness and speed are proven |

After the walk-through: approve each module in modules.md, then step 2 (load generator, E1/E2).
