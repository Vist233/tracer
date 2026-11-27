#!/bin/sh
# Linux runs in a container on this machine (Docker): scripts/docker.sh test|stress|load SPEC...
# The whole container gets 4 GB, which is stricter than 4 GB for the gateway alone. For load, the
# gateway is pinned to CPUs 0-3 (a 4-core server); the mock and the load generator share CPUs 4-7.
# No network: the repository is mounted read-only and copied; the third-party modules (pgx, go-redis, D-32)
# come from this machine's module cache, mounted read-only.
set -eu
cd "$(dirname "$0")/.."
image=golang:1.26.11-bookworm
commit=$(git describe --always --dirty --abbrev=12)
mode=${1:?test, stress or load}; shift
out="$PWD/bin/docker"; mkdir -p "$out"
start='mkdir -p /w && cd /src && tar cf - --exclude=./bin --exclude=./.git . | tar xf - -C /w && cd /w && ulimit -n 1048576'
mem=4g
# The race repetitions hold 2,000 streams with client, gateway and upstream in one instrumented process.
if [ "$mode" = race ]; then mem=7g; fi
case $mode in
# At most two packages at once: eight race-instrumented packages in parallel do not fit in 4 GB (the kernel
# kills the biggest, and the starved timing tests fail with it; 2026-11-27).
test)   cmd="go version && go vet ./... && go test -race -p 2 ./... && (cd tools/mockllm && go test -race ./...) && (cd tools/loadgen && go test -race ./...) && scripts/e2e.sh" ;;
race)   cmd="make race" ;;
stress) cmd="scripts/stress.sh plain; a=\$?; cp bin/stress-plain/gateway.log /out/stress-plain-gateway.log; scripts/stress.sh race; b=\$?; cp bin/stress-race/gateway.log /out/stress-race-gateway.log; [ \$a = 0 ] && [ \$b = 0 ]" ;;
load)
  cmd="go build -o bin/load/gateway ./cmd/tracer && (cd tools/mockllm && go build -o ../../bin/load/mockllm ./cmd/mockllm) && (cd tools/loadgen && go build -o ../../bin/load/experiment ./cmd/experiment)"
  for s in "$@"; do
    cmd="$cmd && { taskset -c 4-7 bin/load/experiment -spec experiments/$s.json -data /datasets -out /out/$s -gateway-prefix 'taskset -c 0-3' || echo $s FAILED; }"
  done ;;
*) echo "unknown mode $mode"; exit 2 ;;
esac
exec docker run --rm --init --name "tracer-$mode" --network none --memory $mem --memory-swap $mem \
  --ulimit nofile=1048576:1048576 --sysctl net.core.somaxconn=4096 --sysctl net.ipv4.ip_local_port_range="20000 65000" \
  -e GOTOOLCHAIN=local -e GOPROXY=off -e GOFLAGS=-buildvcs=false -e TRACER_COMMIT="$commit" \
  -v "$PWD:/src:ro" -v "$PWD/../datasets:/datasets:ro" -v "$out:/out" -v tracer-gocache:/root/.cache/go-build \
  -v "$(go env GOMODCACHE):/go/pkg/mod:ro" -e GOMODCACHE=/go/pkg/mod \
  "$image" sh -c "$start && $cmd"
