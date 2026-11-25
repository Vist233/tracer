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
| 5b | [placement.md](placement.md) | `provider`, `capacity`, `route`, `dispatch` | which channel, how, and what a failure means (step 3.1) |
| 5c | [step-2-and-3.1.md](step-2-and-3.1.md) | `loadgen`, step 3.1 | the detailed walk-through from the real code, with interview questions |
| 6 | [concurrency.md](concurrency.md) | all | what is correct, every shared spot, the tool chosen and why |
| 7 | [testing.md](testing.md) | all | how correctness and speed are proven |

Phase 1 approved 2026-11-24. Pending walk-through: step 2 (`tools/loadgen`) and step-2-and-3.1.md.
