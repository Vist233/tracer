# Deploying Tracer

How to run Tracer on a Linux server for real traffic: one or more gateway processes, PostgreSQL for keys and
money, optionally Redis for limits shared between processes, behind a TLS-terminating proxy (for example
Cloudflare). The README covers building and a local run; this file covers a server.

## 1. What you need

| Part | Version | Needed for |
|---|---|---|
| Linux, amd64 or arm64 | any current kernel | the gateway (`make linux` checks it builds and vets for both) |
| Go | 1.26 | building only; the binaries are static |
| PostgreSQL | 18 | client keys, accounts, prices, the ledger, the audit. Without it there are no keys and the gateway listens on loopback only |
| Redis | 7 (optional) | limits and concurrency shared between several gateways; run it with `--maxmemory-policy noeviction` |
| A TLS terminator | — | the gateway speaks plain HTTP/1.1 on its public port |

Sizing, measured on 4 vCPU (2 physical cores, Xeon 2.2 GHz) with a 3.5 GB Go memory limit, streamed short
requests against an instant upstream: 6,000 requests/s answered, about 0.1 ms of the gateway's own time per
request, about 0.5 ms of CPU per request. Real traffic is bounded by the providers long before that; plan for
memory per open stream (about 75 KB) and for open streams = request rate × average answer time.

## 2. Build

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o tracer ./cmd/tracer
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags '-s -w' -o tracerctl ./cmd/tracerctl
```

Copy both to `/usr/local/bin/` on the server.

## 3. Secrets

Secrets never go in the config file. The config names them; they come from the environment or from files.

| Secret | Config field | Example name |
|---|---|---|
| each provider's API key | `channels[].key_env` | `DEEPSEEK_API_KEY` |
| PostgreSQL URL | `store.postgres_env` | `TRACER_PG_URL` |
| Redis URL | `store.redis_env` | `TRACER_REDIS_URL` |
| admin API token (24+ random bytes) | `store.admin_token_env` | `TRACER_ADMIN_TOKEN` |
| journal key (32 bytes, 64 hex digits) | `journal.key_file`, or `journal.key_env` (default `TRACER_JOURNAL_KEY`) | a file of mode 0400 |

Put the environment variables in a root-owned file read by systemd, mode 0600:

```bash
sudo install -d -m 0750 /etc/tracer
sudo install -m 0600 /dev/null /etc/tracer/env
sudoedit /etc/tracer/env
# DEEPSEEK_API_KEY=...
# TRACER_PG_URL=postgres://tracer:...@127.0.0.1:5432/tracer?sslmode=disable
# TRACER_REDIS_URL=redis://127.0.0.1:6379/0
# TRACER_ADMIN_TOKEN=...
openssl rand -hex 32 | sudo tee /etc/tracer/journal.key >/dev/null && sudo chmod 0400 /etc/tracer/journal.key
```

## 4. Configuration

Start from `configs/tracer.example.json`. A server config adds `store`, the journal and the instance name:

```json
{
  "listen": {"public": "0.0.0.0:8080", "admin": "127.0.0.1:8081", "ops": "127.0.0.1:9090"},
  "trusted_proxies": ["... the ranges of your TLS proxy (Cloudflare publishes its ranges) ..."],
  "limits": {"max_context_tokens": 1000000, "max_open_requests": 10000, "body_budget_bytes": 268435456, "max_sched_delay": "20ms"},
  "timeouts": {"upstream_header": "30s", "first_token": "120s", "keep_alive_after": "70s", "prefill_tokens_per_second": 1000},
  "request_log": {"dir": "/var/log/tracer"},
  "journal": {"dir": "/var/lib/tracer/journal", "key_file": "/etc/tracer/journal.key", "keep_days": 30},
  "queue": {"max_wait": "10s", "per_key": 8, "per_model": 1000},
  "store": {"postgres_env": "TRACER_PG_URL", "redis_env": "TRACER_REDIS_URL", "admin_token_env": "TRACER_ADMIN_TOKEN", "instance": "gw1"},
  "channels": [
    {"id": "deepseek", "base_url": "https://api.deepseek.com", "key_env": "DEEPSEEK_API_KEY", "profile": "openai",
     "models": {"deepseek-flash": "deepseek-flash"}}
  ],
  "routing": {"deepseek-flash": ["deepseek"]}
}
```

Rules the gateway enforces at start (it refuses to start otherwise):

- admin and ops listen on loopback only; reach them over SSH or from the same host;
- without `store` there are no keys, so the public listener must be loopback;
- `instance` must be unique per process when several share one database (leases are per process).

Several channels in one route fail over in order: put two providers of the same model in one route and a refusal
of the first (rate limit, outage) is answered by the second before the client sees it. The `-route` flag chooses
which channel is tried first:

| `-route` | First try | Prompt cache | Use it when |
|---|---|---|---|
| `ordered` (default) | the route's first channel | all on one provider: best | the first channel has room for everything |
| `affinity` | each conversation's own channel, spread over the route | each conversation stays on one provider: best | several providers share the load (agents, several users) |
| `round-robin` | the next channel in turn | a conversation's turns land on every provider: each sees only some of them | requests are independent (no long shared prefix) |

Providers cache a conversation's earlier turns (cached input costs about a tenth and starts answering sooner), but
each provider only has its own cache. `affinity` names the conversation by the client's `prompt_cache_key`, else an
`X-Session-Id` or `X-Opencode-Session` header, else its opening messages (up to the first user message, which every
later turn repeats), and ranks the channels by a hash of that name (rendezvous hashing), the same in every gateway
process. If its channel rests, the conversation moves to its second choice and returns when the rest ends; the other
conversations do not move. On an agent workload through three providers, each with its own cache, `affinity`
reached the best possible hit rate (80% there) and `round-robin` 54–58% (56.4% was measured in a live deployment).
`tracer_channel_tokens_total` gives each channel's hit rate (cached / prompt) and `tracer_session_requests_total`
how many answered requests were served by their conversation's channel (`home`) or moved.

Cached input is billed fairly (D-70): the client pays for its own cache misses, never for the gateway's. The gateway
remembers, for 30 minutes, which channel served each conversation's last turn. When a turn lands on another channel
(a rest, a failover, round robin), the prompt the earlier channel had cached is billed at the cached price; a miss
on the same channel is the provider's and is billed as reported. The ledger entry keeps both counts (`cached`,
`billed_cached`), the log line shows `cache_credit_tokens`, and `tracer_cache_credit_tokens_total` is what the
owner absorbed.

A provider reads a prompt in time proportional to its length, so the waits for its headers and first content grow by
one second per `prefill_tokens_per_second` prompt tokens (default 1,000, half the slowest rate seen in production;
0 keeps them fixed). A 250 KB prompt gets about a minute more; a short one a few milliseconds.
Note that built-in `commandcode` defaults `reasoning_effort` to `"off"` and refuses `thinking` whereas `opencode-go` and
`openai` leave the upstream's default thinking behavior intact; when pooling across providers, use an inline profile
with `"extends"` to align defaults (overriding base defaults/refuses while keeping inherited normalization and error
rules) or send explicit client parameters.

On small hosts (2 vCPU / 1.6–2 GiB RAM), bound `limits.body_budget_bytes` (e.g. `67108864`), `journal.queue_bytes`
(e.g. `16777216`), and PostgreSQL `shared_buffers` / `max_connections` to preserve headroom alongside other host
services.

A channel profile is `"openai"` (plain OpenAI chat), a built-in name (`"commandcode"`, `"opencode-go"`) or an object
(see `internal/provider/profiles/`). Only a profile can let a client header through (`forward_headers`, `x-` names
that cannot carry a credential); everything else the client sends in headers stays at the gateway. A profile may
also name a `session_header` the gateway sets itself: one stable value per account and conversation, for providers
that route and cache by a conversation id. Built-in `opencode-go` sets `x-opencode-session` this way, so any OpenAI
client works on an OpenCode Go channel; other profiles set nothing and pay nothing.

## 5. PostgreSQL and Redis

```bash
sudo -u postgres createuser tracer --pwprompt
sudo -u postgres createdb tracer -O tracer
```

The gateway applies its migrations at start (in a transaction, under an advisory lock, so several gateways can
start together). Back up the database as you would any ledger (`pg_dump` daily, WAL archiving for point-in-time
recovery): balances are the sum of the `entries` table, which is append-only.

Redis needs no setup beyond `maxmemory-policy noeviction`. If Redis is down, each gateway counts limits on its own
and refuses nothing; when it returns, limits are shared again.

## 6. The service

```ini
# /etc/systemd/system/tracer.service
[Unit]
Description=Tracer LLM gateway
After=network-online.target postgresql.service
Wants=network-online.target

[Service]
User=tracer
Group=tracer
EnvironmentFile=/etc/tracer/env
ExecStart=/usr/local/bin/tracer -config /etc/tracer/tracer.json
ExecReload=/bin/kill -HUP $MAINPID
KillSignal=SIGTERM
TimeoutStopSec=45
Restart=on-failure
LimitNOFILE=65536
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=/var/log/tracer /var/lib/tracer
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

```bash
sudo useradd --system --home /var/lib/tracer --shell /usr/sbin/nologin tracer
sudo install -d -o tracer -g tracer -m 0750 /var/log/tracer /var/lib/tracer
sudo install -d -o tracer -g tracer -m 0700 /var/lib/tracer/journal
sudo chown root:tracer /etc/tracer/journal.key && sudo chmod 0440 /etc/tracer/journal.key
sudo systemctl daemon-reload && sudo systemctl enable --now tracer
```

Why these values: `TimeoutStopSec=45` covers the 30 s drain plus the final cancel; `LimitNOFILE` covers two
sockets per stream plus pooled connections; SIGTERM starts the drain; a listener that fails exits the process so
systemd restarts it.

Kernel settings for high connection rates:

```bash
sudo sysctl -w net.core.somaxconn=4096
sudo sysctl -w net.ipv4.ip_local_port_range='20000 65000'   # many upstream connections
```

## 7. Users, money and keys

On the server (tracerctl reads `TRACER_ADMIN_TOKEN` and talks to the admin listener on loopback):

```bash
set -a; . /etc/tracer/env; set +a
tracerctl price add deepseek-flash 280000 28000 1100000 8192 # input, cached, output per million tokens; max output
tracerctl user add alice -credit 5000000                     # a user with $5 and a key, limited only by money
tracerctl user add bob -credit 2000000 -rpm 60 -tpm 100000 -concurrency 5 -models deepseek-flash -key-name laptop
```

`user add` registers a user in one transaction: the account, its opening balance (with its ledger entry) and its
key; every limit is optional (`-rpm`, `-tpm`, `-concurrency`, `-models`, `-channels`, `-expires`). Without limits,
only the money holds a key back. The same call is `POST /admin/users` with `name`, `credit_micro_usd`, `key_name`,
`limits`, `models`, `channels`, `expires_at`. Later: `tracerctl account credit ID MICRO_USD` to top up,
`key add` for another key, `key revoke` to stop one (within a key reload).

The key is shown once. A model without a price is free (nothing is charged for it): set a price for every model
before strangers get keys.

## 8. In front: TLS and the client IP

The gateway trusts `CF-Connecting-IP` only from `trusted_proxies`. With Cloudflare: proxy the hostname, set the
origin to port 8080 (or use a Cloudflare Tunnel and listen on loopback), keep `trusted_proxies` equal to
Cloudflare's published ranges and refresh them when they change. Long answers are kept alive: streams get SSE
comments before the first token and non-stream answers get JSON-legal spaces timeout (100 s at Cloudflare) does not cut them; the `after` threshold is controlled by `timeouts.keep_alive_after`
(default `70s`, keeping it greater than `timeouts.upstream_header` so failover completes first while below Cloudflare's
100 s idle cut).

## 9. Several gateways

Run the same config on each host with a different `store.instance`. They share money exactly through PostgreSQL
(each holds a lease of an account's free balance and settles every second) and limits through Redis. Put them
behind the proxy's load balancer, with `/readyz` on the ops port as the health check (it turns 503 as soon as a
drain starts).

Rolling restart: `systemctl restart tracer` on one host at a time. A stopping gateway answers `/readyz` with 503,
finishes open streams (up to 30 s), gives its leases back and exits; the others keep serving. A gateway that dies
without stopping (kill -9, power loss) has its leases given back by the others after a minute.

## 10. Reload

`systemctl reload tracer` (SIGHUP) reads the config again: channels, profiles and routing change at once; running
requests finish on the channel they started on; requests waiting in the queue use the new table at their next
try; a bad file changes nothing and is logged. Listeners, limits, the journal and the log directory need a restart.

## 11. Watching it

The ops listener (`127.0.0.1:9090`) serves `/healthz`, `/readyz` and `/metrics` (Prometheus text). The ones to
alert on:

| Metric | Meaning | Alert when |
|---|---|---|
| `tracer_open_requests` | requests in progress | near `max_open_requests` |
| `tracer_shed_total` | requests refused because the process was out of CPU | rising: add CPU or gateways |
| `tracer_sched_wait_p99_seconds` | how long goroutines wait for a CPU | above 10 ms for minutes |
| `tracer_no_place_total` | requests refused because every channel rested | rising: providers are limiting you; add a channel |
| `tracer_queue_waiting`, `tracer_queue_full_total` | the fair queue | full count rising |
| `tracer_budget_*` | the money loop | errors or a stale lease |
| `tracer_journal_dropped_total`, `tracer_journal_write_errors_total` | the journal | any increase: the disk is slow or failing |
| `tracer_request_log_write_errors_total` | the request log | any increase |
| `tracer_channel_tokens_total{kind="cached"}` / `{kind="prompt"}` | each channel's prompt-cache hit rate | falls: conversations are moving between providers |
| `tracer_session_requests_total{placed="moved"}` | answers served away from their conversation's channel | a large share: a channel rests often |
| `tracer_attempts_total{verdict="auth"}` or `{verdict="money"}` | a provider refused the channel's key or account | any increase: fix the key or top up at the provider |
| `tracer_attempts_total{verdict="client"}` per channel | answers the gateway judged to be the client's fault | more than half of one channel's attempts for 5 minutes (at least 20) while other channels answer: the provider is refusing in words the gateway does not know |

Client errors follow requests, so they are scattered across channels and keys. One channel refusing nearly everybody
while the others answer is the provider, not the clients: an empty account or a dead key worded in a way the gateway
does not recognise. Find the wording in the client's error (or with one small request to the provider) and add an
`errors` rule to that channel's profile (the rule's form is given below, after `rest_reason`). In Prometheus:

```
sum by (channel) (rate(tracer_attempts_total{verdict="client"}[5m]))
  / sum by (channel) (rate(tracer_attempts_total[5m])) > 0.5
and sum by (channel) (increase(tracer_attempts_total[5m])) >= 20
```

When clients get `503 overloaded`, `tracerctl channels` (`GET /admin/channels`) shows which places rest and why:
`rest_reason` is `auth` (the channel's key: fix it; it is tried again every ten minutes), `money` (the account at
the provider is empty: top it up; it rests 30 minutes, then 2, 8, 24 hours, 3 and 7 days while it stays empty), `rate` or `plan` (the provider's limits), `overload` or `cut` (the provider is struggling), `config` (a
model mapping the provider refuses). Nothing is sent to a resting channel. When the rest ends, the next real request
tries it; if it refuses again, that same request goes on to the next channel at once and the rest starts again, so
clients see no error while another channel can answer. Only an answer ends a rest: if that request is itself
refused as invalid (a 400 about its own content), the client gets that error and the rest stays, so the next request
tries again. Clients are never told about the channel's key or account. An empty account is
recognised by its words whatever status carries it (Command Code answers `400` "insufficient credits"); a provider
whose words are not recognised can be taught with an `errors` rule in its profile (`{"status": 400, "field":
"message", "contains": "...", "kind": "money", "scope": "channel"}`).

Logs: one JSON line per request in `/var/log/tracer` (no prompts, no answers; kept 14 days, compressed daily).
`session` (a 16-digit hash, never text), `session_from` and `home` let you follow one conversation's cache hits
turn by turn.
Upstream failures go to `failures-DAY.jsonl` in the same directory, one line per failed attempt: `time`, `id`
(the request log's id), `channel`, `status`, `verdict` and `said`, the provider's own body (its address and key
removed, at most 2 KB). Read it when a channel's verdicts look wrong (the alert above): the words to put in an
`errors` rule are there. It is kept 3 days, because a provider's error text can quote part of a request.
The journal in `/var/lib/tracer/journal` has everything, encrypted; read it with
`tracerctl journal read -key-file /etc/tracer/journal.key SEGMENT...`. Segments older than `keep_days` are deleted.

## 12. Overload

The gateway protects itself in three ways, all answering 503 with `Retry-After` instead of slowing everyone down:
open requests above `max_open_requests`; request bodies in memory above `body_budget_bytes`; and the CPU guard,
which refuses new requests while goroutines wait for a CPU longer than `max_sched_delay` (20 ms at the 99th
percentile, two 100 ms periods in a row). Clients should retry 503 after `Retry-After`. Set `max_sched_delay` to
`"0s"` to turn the CPU guard off.

## 13. Checklist before opening to clients

- [ ] `make check` passes on the commit you deploy; `make deploy-test` passes (two gateways in Docker compose).
- [ ] Secrets only in `/etc/tracer/env` and the key file; config file has no secret.
- [ ] Admin and ops on loopback; the public port reachable only from the TLS proxy.
- [ ] `trusted_proxies` matches the proxy's current ranges.
- [ ] Prices set for every public model; a test key answers and is charged (`tracerctl` entries).
- [ ] Backups of PostgreSQL scheduled and one restore tried.
- [ ] Alerts on the metrics of section 11.
- [ ] A rolling restart tried under light load: no failed request, leases back.
- [ ] Every channel goes to a provider you trust (section 15).

## 14. Docker

`deploy/compose.yaml` runs two gateways, PostgreSQL, Redis and a mock upstream on one host; `make deploy-test`
builds it and tests money for exactly 100 requests across both gateways, kill -9 of one, and PostgreSQL and Redis
stopped under load. Use it as the template for a container deployment: give each gateway its own `instance`,
pass secrets as environment variables from your orchestrator's secret store, and mount the journal directory on
a local volume.

## 15. Security model

What the gateway guarantees, and what it leaves to you.

**Guaranteed by the gateway**

- Client keys are stored as SHA-256 hashes; a key is shown once. A wrong key gets the same `401` in the same
  time as a right one, and the key is checked before the body is read.
- Headers to providers come from a whitelist; the client's key, cookies, IP and other headers are never
  forwarded. The one exception is a header a channel profile names in `forward_headers` (below).
- A field the gateway reads (`model`, `stream`, `max_tokens`, `messages`, ...) given twice, or once more with
  other letter case (`Model`), is refused, so the gateway and the provider never read different requests.
- The plaintext request log holds no prompt and no answer; the journal is encrypted (AES-256-GCM).
- Admin and ops listeners must be on loopback; the configuration refuses anything else. Revoking a key takes
  effect within `timeouts.key_reload` (5 s by default); a new key works after the same delay.
- Billing uses the usage the provider reports, never anything in the client's request.

**The provider is a trust boundary**

Each channel's provider key (`key_env`) is sent to that provider on every request; the provider can of course
read it, and so can anything that controls the provider's servers. The gateway relays a provider's answer as it
is: a provider that writes its own key into an answer reaches every client of that channel, and no filter in the
middle could stop a provider that wants to (it would only change the spelling). Connect only providers you trust
with the key and with your clients' prompts; prefer official APIs over resellers.

Error messages are different: a provider's `4xx` message is passed to the client (it says what to fix), with the
channel's key, base URL and host replaced by `[upstream]`. This catches an honest provider echoing the key; it
is not a guarantee against one that encodes it. A provider's `401`, `403` or `402` (our key or our account) is
never passed on: the client sees `502 upstream error`, the owner sees `rest_reason` (section 11).

**Headers a provider sees from the client**

None, unless a profile names them in `forward_headers` (`x-` names that cannot carry a credential, visible ASCII,
up to 256 bytes, passed as received). Built-in profiles forward nothing.

A profile's `session_header` is not the client's: the gateway sets it to a hash of the account and the
conversation key (`prompt_cache_key`, else `X-Session-Id` / `X-Opencode-Session`, else the opening messages), 32
hex digits. Every turn of a conversation carries the same value, two accounts never share one, and what the
client wrote never reaches the provider. Built-in `opencode-go` sets `x-opencode-session`, which OpenCode Go
requires and caches by; a request with no conversation (no user message) gets none.

The provider's host in a passed-on error message reads `[upstream]`: hosts are always hidden, because a private
channel's address must not leak.

**Ops listener**

`/metrics` and `/debug/pprof/` (Go profiles: stacks and allocation sites, never memory contents; `cmdline` shows
the command line, which holds no secret since secrets are in the environment) have no token. Anyone who can reach
loopback on the host can read them, and a CPU profile costs CPU while it runs. Do not forward port 9090 off the
host; on a shared host, firewall it per user.

**Body limit**

A body larger than `limits.max_body_bytes` is answered `413` at once and the connection is closed instead of
reading the rest. A client that writes the whole body before reading the answer may report a reset connection
instead of the 413.
