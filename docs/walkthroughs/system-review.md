# System review: design principles, process-once, scaling out (2026-11-26)

Short on purpose: one line per module, only what is wrong or worth knowing. Principles: design.md §1 (P1–P10).

## The new modules against the principles

| Module | Deep, narrow (P1) | One hidden decision (P2) | Pure core / edges (P4, P5) | Finding | Done |
|---|---|---|---|---|---|
| `store` | a few named operations hide SQL, locks, migrations, retries | how outside state is read and written | the only adapter to PostgreSQL | `admin` read PostgreSQL error codes: a database detail outside `store` | `store` turns them into `ErrNotFound`, `ErrConflict`, `ErrRefused`; a static rule keeps drivers inside `store` |
| `auth` | `Who`, `Load`, `Generate` | key format and table | pure, no I/O | the key format lived in three places | one place; a static rule forbids `"sk-` elsewhere |
| `admin` | thin on purpose: HTTP to store calls | the API's shape | an edge (P5) | store's row types carry the API's JSON names | accepted: one shape, no second copy to keep in step |
| money statements | each is one statement in one transaction | lock order | – | two orders of locks deadlocked (BUG-38) | `s.locked` locks accounts first in id order; a static rule forbids a money statement outside it |
| `budget` (v2a-2, not built) | `Take`, `Settle` | blocks, debt, prices | pure core with a clock | a key's limits are JSON: parsed per request would break process-once | parse at snapshot load, hand parsed limits to the request |

## Each unit processed once

| Unit | Once? |
|---|---|
| request body | read once; **not read at all** when the key is wrong |
| key | hashed once per request, looked up once |
| snapshot | read in one transaction, swapped whole |
| charge | written once: a repeated flush counts nothing (request id unique) |
| credit | once with an id: a retry changes nothing |
| log line | written whole in one write, even with two processes (BUG-34) |

## Scaling out

Needs only: no per-process state on the request path (true), money in PostgreSQL and limits optionally in Redis (D-58), processes that do not break shared files (BUG-34), a balancer (deployment). Leases belong to a process identity; **only silence releases them** (one rule, BUG-36, BUG-38), a beat never revives a dead process, and money in an idle lease reaches a process that needs it within a second (BUG-37). Channel rests stay per instance (N instances, at most N probes). Not built, on purpose: shared rest state, SO_REUSEPORT.

## Coverage (2026-11-26, `-coverpkg`, short tests with the stores)

93.2% of statements in `internal`. Lowest files are the new adapters' error branches (database down in the middle of a statement); they are exercised by the release's database outage runs once v2a-2 exists.
