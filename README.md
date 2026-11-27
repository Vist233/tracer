# Tracer

An OpenAI-compatible gateway for chat completions, in Go. Clients call one endpoint with their own key; Tracer
checks the key, its limits and its account's money, picks an upstream channel, streams the answer back, and
charges exactly what was used. Several Tracer processes can share one PostgreSQL (money, keys) and, optionally,
one Redis (limits).

## Run it

Requirements: Go 1.26, and for keys and money PostgreSQL 18 (Redis 7 optional).

```bash
make tools        # optional: staticcheck, govulncheck
go build -o bin/tracer ./cmd/tracer
go build -o bin/tracerctl ./cmd/tracerctl
```

**Without a database** (local use, no keys: every request is served, so it listens on loopback only):

```bash
export COMMANDCODE_API_KEY=...          # the upstream's key, named by the channel's key_env
bin/tracer -config configs/tracer.example.json
curl -N http://127.0.0.1:8080/v1/chat/completions \
  -d '{"model":"deepseek-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

**With keys and money**: add a `store` section to the config and start PostgreSQL (and Redis):

```json
"store": {
  "postgres_env": "TRACER_PG_URL",
  "redis_env": "TRACER_REDIS_URL",
  "admin_token_env": "TRACER_ADMIN_TOKEN",
  "instance": "gw1"
}
```

```bash
make stores                              # local containers: PostgreSQL on 15432, Redis on 16379
export TRACER_PG_URL='postgres://postgres@127.0.0.1:15432/tracer?sslmode=disable'
export TRACER_REDIS_URL='redis://127.0.0.1:16379/0'
export TRACER_ADMIN_TOKEN=$(openssl rand -hex 24)
bin/tracer -config my-config.json        # migrates the schema on start

bin/tracerctl account add alice
bin/tracerctl account credit 1 5000000                       # $5, in micro-dollars
bin/tracerctl price add deepseek-flash 280000 28000 1100000 8192
bin/tracerctl key add 1 laptop -limits '{"rpm":60,"tpm":100000,"concurrency":5}'
```

The key is printed once; clients send it as `Authorization: Bearer sk-...`.

**In Docker**: `deploy/Dockerfile` builds the binaries; `deploy/compose.yaml` runs two gateways with PostgreSQL,
Redis and the mock upstream (`make deploy-test` runs it and tests it).

## How a request flows

| Step | Package | What happens |
|---|---|---|
| front door | `server`, `auth` | three listeners (public, admin, ops); the key is checked before the body is read; body size and open requests are bounded |
| parse | `parse`, `jsonscan`, `protocol` | one pass over the body validates it and finds the fields that matter |
| budget | `budget` | the key's rpm, tpm and concurrency, and the account's worst-case cost, are taken in memory; refused with 429, 402 or 503 and `Retry-After` |
| dispatch | `dispatch`, `route`, `capacity`, `provider` | the channels serving the model are ordered; a channel that failed or was rate-limited rests; the request is translated to the channel's dialect; failover before the first byte |
| proxy | `proxy` | the answer streams through as it arrives; a client that leaves cancels the upstream |
| finish | `budget`, `observe`, `telemetry` | the real usage is charged once; one log line per request; metrics |

Money is kept in PostgreSQL. Each gateway holds a lease (a block of an account's money) and spends from it in
memory, so a request never waits for the database; one background loop per gateway writes the charges each
second, tops up, gives back what it does not need, and beats. A gateway that dies loses its lease after a minute
of silence, and another gateway gives it back. Limits are shared through Redis when it is configured, and counted
per gateway otherwise.

## Endpoints

| Listener | Path | |
|---|---|---|
| public | `POST /v1/chat/completions`, `GET /v1/models` | OpenAI-compatible; streaming and non-streaming |
| admin | `/admin/accounts`, `/admin/accounts/{id}/credit`, `/debit`, `/entries`, `/admin/keys`, `/admin/keys/{id}/revoke`, `/admin/prices`, `/admin/usage`, `/admin/channels`, `/admin/audit` | bearer `TRACER_ADMIN_TOKEN`; every write audited; `tracerctl` is its client |
| ops | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/` | Prometheus text format |

## Configuration

`configs/tracer.example.json` shows every section. Secrets are never in the file: a channel names the
environment variable holding its key (`key_env`), and the store names those holding its URLs and the admin
token. The context limit is `limits.max_context_tokens` (default 1M).

## Tests

| Command | Takes | Runs |
|---|---|---|
| `make quick` | seconds | format, vet, architecture rules (pre-commit hook: `make hooks`) |
| `make check` | about 4 minutes | the race detector, end-to-end tests with the real binaries, every interleaving of the money protocol, database tests (when `make stores` runs), short fuzzing (pre-push hook; CI) |
| `make release` | 1–2 hours | repeated race runs, deep interleavings, mutations, stress (5,000 streams; money with two gateways), fault experiments, benchmarks |
| `make stress`, `make stress-money` | minutes | real processes under load |
| `make docker-test`, `make deploy-test` | minutes | the same tests on Linux in a 4 GB container; two gateways in Docker compose |
| `make live`, `make live-load` | minutes, small paid calls | real providers through the gateway (keys from the environment): effects of parameters; up to 1,000 requests per provider with exact token accounting |

`tools/mockllm` is an OpenAI-compatible mock upstream with realistic timing; `tools/loadgen` replays traces in
open loop and runs experiments; `tools/storebench` measures the database and Redis round trips.

## Layout

```
cmd/tracer       the gateway          cmd/tracerctl   the admin client
internal/...     the packages above   tools/...       mock upstream, load generator, store benchmark
configs/         example config       deploy/         Dockerfile, compose
scripts/         test, stress, fuzz, benchmark runners    experiments/  load experiment specs
```
