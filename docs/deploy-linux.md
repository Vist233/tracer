# Linux deployment checklist

The gateway is deployed on Linux behind Cloudflare. These settings follow from measured behaviour
and from the code's limits; check each one on the server before load tests (phase 2) and before the
deployment (step 4.4). `make linux` checks that the code builds and vets for linux/amd64 and arm64.

| # | Setting | Why | Value |
|---|---|---|---|
| L1 | `net.core.somaxconn` (accept queue; Go uses it as the listen backlog) | a burst of new connections beyond the queue is reset by the kernel (seen on macOS at 128, step 1.6) | ≥ 4096 (current kernels default to 4096; verify) |
| L2 | open files (`LimitNOFILE` in the systemd unit) | every stream holds two sockets (client and upstream) plus pooled idle connections; 10,000 streams need > 20,000 descriptors | 65536 |
| L3 | `net.ipv4.ip_local_port_range` | gateway → upstream connections use local ports; pooling keeps the number low, but bursts open new ones | default 32768–60999 is enough for one upstream; widen if many upstreams |
| L4 | systemd `TimeoutStopSec` | shutdown drains for 30 s, then cancels and waits 2 s; systemd must not kill earlier | 45s |
| L5 | systemd `KillSignal=SIGTERM`, `Restart=on-failure` | SIGTERM starts the drain; a listener failure now exits the process (review fix), so systemd restarts it | as stated |
| L6 | run as an unprivileged user; ports above 1024 | no root needed (public 8080 is one of the HTTP ports Cloudflare proxies) | user `llm-gateway` |
| L7 | request log directory on local disk, owned by the gateway user | the log writer never blocks the request path; a slow network disk would only fill its queue (drops counted) | `/var/log/llm-gateway`, mode 750 |
| L8 | trusted proxy ranges | `CF-Connecting-IP` is believed only from these; Cloudflare publishes changes at cloudflare.com/ips | refresh before deployment and periodically |
| L9 | admin and ops listeners on loopback | enforced by config validation; reach them over SSH or a local agent | 127.0.0.1 |
| L10 | GOMAXPROCS | Go 1.25+ follows the container CPU limit automatically; nothing to set on a plain VM | default |
| L11 | origin TLS between Cloudflare and the gateway | the gateway speaks plain HTTP today; decide at step 4.4 between Cloudflare Tunnel, origin certificate with TLS in the gateway, or a local TLS terminator | open (step 4.4) |

## Reload (step 3.1)

`kill -HUP` reads the configuration again: channels, profiles and routing are swapped at once, running requests finish on the channel they started on, a bad file changes
nothing and is logged. Listeners, limits and the log directory need a restart.
