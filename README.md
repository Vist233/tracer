# Tracer

English | [简体中文](README.zh-CN.md) · [API reference](docs/API.md) · [Deploy](DEPLOY.md)

Tracer is a self-hosted, OpenAI-compatible LLM gateway written in Go. It puts several model providers behind one
endpoint and one key per client, fails over between them, and charges each client exactly the tokens it used.
It adds about 0.1 ms to a request.

It is built for one person or a small group who use more than one provider (DeepSeek, Command Code, OpenCode,
any OpenAI-compatible API) and want to share their access with their own tools, agents or a few other people
without losing control of limits or money.

## The problem it solves

- **Many providers, many keys.** Each provider has its own key, URL, model names and spelling of parameters (there
  are seven ways to say "do not think"). Every client would have to know all of it.
- **Providers refuse.** Rate limits, 5-hour plans and outages turn into failed requests and blind retries.
- **Sharing costs money.** A key given to someone else needs its own rate limits and a prepaid balance that can
  never be overspent, even when several gateway processes serve it.
- **A proxy must not be the slow part.** Model answers take seconds; the gateway should add microseconds and stay
  up under overload.

## What it does

- One OpenAI-compatible endpoint (`/v1/chat/completions`, streaming and non-streaming, `/v1/models`).
- Client keys with requests-per-minute, tokens-per-minute and concurrency limits, and accounts with a prepaid
  balance charged per token (input, cached, output prices per model).
- Several channels per model: a refused or failing channel rests until its reset time, and the request moves to
  the next one before the client has received anything.
- Prompt-cache affinity (`-route affinity`): each conversation stays on one provider, so the provider's cache of
  its earlier turns is hit; conversations spread over the channels and move only while their channel rests.
- A JSON profile per provider translates parameters and reads its errors; unknown spellings are refused, not
  silently ignored.
- A fair queue: while every channel rests and the reset is near, requests wait their turn instead of failing.
- Optional encrypted journal of every request and answer (AES-256-GCM, kept 30 days); the plaintext log has no
  prompts.
- Several gateway processes can share one PostgreSQL (keys, money) and one Redis (limits).
- A single static binary; an admin API and the `tracerctl` client.

## Measured

| | Result |
|---|---|
| Time the gateway adds | about 0.1 ms per request (0.08–0.09 ms p50 in front of real providers) |
| Throughput, 2 physical cores (4 vCPU), 3.5 GB | 6,000 streamed requests/s and 10,000 non-stream requests/s, all answered |
| Overload | above capacity, extra requests get a fast 503 and the rest are served: at 8,000 offered streams/s, 5,600/s answered with p50 21 ms |
| Prompt cache | agent conversations through three providers, each with its own cache: 80% of input tokens cached with `-route affinity` (the best possible on that workload), 54–58% with round robin (56.4% measured live) |
| Failover, real providers | three providers in one route, 1,000 requests: 100% answered on the first try (4.4% with the smallest provider alone) |
| Money | two gateways, an account with money for exactly 100 requests, 300 sent at once: exactly 100 answered, balance 0 |
| Accounting | 1,000 real requests to each provider: tokens charged equal tokens reported, exactly |
| Correctness | every order of the money protocol checked (59 million histories), race tests on 1/4/8 CPUs, 36 deliberate code mutations all caught, 93% statement coverage |

Measured on a Linux VM with an instant mock upstream unless stated; the load generator ran on separate CPUs and
each rate was also measured without the gateway as a baseline.

## Quick start

Requirements: Go 1.26. For keys and money, PostgreSQL 18 (Redis 7 optional).

```bash
go build -o bin/tracer ./cmd/tracer
go build -o bin/tracerctl ./cmd/tracerctl
```

Without a database (local use, no keys, loopback only):

```bash
export COMMANDCODE_API_KEY=...          # the provider's key, named by the channel's key_env
bin/tracer -config configs/tracer.example.json
```

Then call it like the OpenAI API:

```bash
curl -N http://127.0.0.1:8080/v1/chat/completions \
  -d '{"model":"deepseek-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}'
```

```python
from openai import OpenAI
client = OpenAI(base_url="http://127.0.0.1:8080/v1", api_key="sk-...")  # a Tracer key when a store is configured
print(client.chat.completions.create(model="deepseek-flash", messages=[{"role": "user", "content": "hi"}]))
```

Full API (every field, error code, the admin API): [docs/API.md](docs/API.md).

## Keys and billing

Add a `store` section to the config, start PostgreSQL (and Redis), then set a price and register a user:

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

bin/tracerctl price add deepseek-flash 280000 28000 1100000 8192   # per million tokens: input, cached, output
bin/tracerctl user add alice -credit 5000000                       # account + $5 + key; only money limits it
bin/tracerctl user add bob -credit 1000000 -rpm 60 -tpm 100000 -concurrency 5   # every limit is optional
```

The key is printed once; clients send it as `Authorization: Bearer sk-...`. A model without a price is free.
A client pays for its own cache misses only: when the gateway moves a conversation to another provider, the
tokens the first provider had cached are billed at the cached price.

## Deploy

[DEPLOY.md](DEPLOY.md): secrets, configuration, systemd, PostgreSQL, several gateways, reload, metrics, overload
and a checklist. `deploy/compose.yaml` runs two gateways with PostgreSQL, Redis and a mock upstream in Docker
(`make deploy-test` runs and tests it).
What the gateway guarantees and what it leaves to you (the provider is a trust boundary):
[DEPLOY.md, security model](DEPLOY.md#15-security-model).

## Configuration

`configs/tracer.example.json` shows every section. `-route ordered|affinity|round-robin` chooses which channel of
a route is tried first (DEPLOY.md compares them). Secrets are never in the file: a channel names the
environment variable holding its key (`key_env`), and the store names those holding its URLs and the admin token.
A channel's `profile` is `"openai"`, a built-in name (`"commandcode"`, `"opencode-go"`) or a profile object.

## How a request flows

| Step | Package | What happens |
|---|---|---|
| front door | `server`, `auth` | three listeners (public, admin, ops); the key is checked before the body is read; body size, open requests and CPU overload are bounded |
| parse | `parse`, `jsonscan`, `protocol` | one pass over the body validates it and finds the fields that matter |
| budget | `budget` | the key's limits and the account's worst-case cost are taken in memory; refused with 429, 402 or 503 and `Retry-After` |
| dispatch | `dispatch`, `route`, `capacity`, `provider` | the channels serving the model are ordered; a refused channel rests; the request is translated; failover before the first byte |
| proxy | `proxy` | the answer streams through as it arrives; a client that leaves cancels the upstream |
| finish | `budget`, `observe`, `journal` | the real usage is charged once; one log line and one journal record per request; metrics |

Money stays exact without a database round trip per request: each gateway holds a lease (a block of an account's
balance in PostgreSQL) and spends from it in memory; one background loop per gateway writes charges every second,
tops up, gives back what it does not need, and beats. A gateway that dies loses its lease after a minute of
silence.

## Endpoints

| Listener | Path | |
|---|---|---|
| public | `POST /v1/chat/completions`, `GET /v1/models` | OpenAI-compatible |
| admin | `/admin/users`, `/admin/accounts`, `/credit`, `/debit`, `/entries`, `/admin/keys`, `/revoke`, `/admin/prices`, `/admin/usage`, `/admin/channels`, `/admin/audit` | bearer `TRACER_ADMIN_TOKEN`; loopback only; every write audited |
| ops | `/healthz`, `/readyz`, `/metrics`, `/debug/pprof/` | loopback only; Prometheus text format |

## Tests

| Command | Takes | Runs |
|---|---|---|
| `make quick` | seconds | format, vet, architecture rules |
| `make check` | minutes | race detector, end-to-end tests, every interleaving of the money protocol, database tests, short fuzzing (pre-push hook; CI) |
| `make release` | 1–2 hours | repeated race runs, deep interleavings, mutations, stress, fault experiments, benchmarks |
| `make stress`, `make stress-money` | minutes | real processes under load |
| `make docker-test`, `make deploy-test` | minutes | Linux in a 4 GB container; two gateways in Docker compose |
| `make live`, `make live-load` | minutes, small paid calls | real providers through the gateway |

`tools/mockllm` is an OpenAI-compatible mock upstream; `tools/loadgen` runs open- and closed-loop load
experiments (`experiments/*.json`); `tools/storebench` measures database and Redis round trips.

## Layout

```
cmd/tracer       the gateway          cmd/tracerctl   the admin client
internal/...     the packages above   tools/...       mock upstream, load generator, store benchmark
configs/         example config       deploy/         Dockerfile, compose
scripts/         test and benchmark runners           experiments/  load experiment specs
```
