#!/bin/sh
# The whole test process. scripts/test.sh check   (short, about 3 minutes: before every push)
#                         scripts/test.sh release (long, 1 to 2 hours: before a version is published)
# Every step runs even after a failure; the table at the end and the exit code say what failed. Logs:
# bin/test/MODE/STEP.log. Both kinds of race are in both modes: data races (the race detector) and user
# races (many users against invariants: one probe at a reset, budgets never passed, nothing left over).
set -u
cd "$(dirname "$0")/.."
mode=${1:-check}
out=bin/test/$mode
mkdir -p "$out"
rm -f "$out"/*.log "$out"/summary.txt
failed=0
step() { # name command...
  name=$1; shift
  s=$(date +%s)
  if sh -c "$*" >"$out/$name.log" 2>&1; then r=ok; else r=FAIL; failed=1; fi
  printf '%-26s %-5s %5ss  %s\n' "$name" "$r" "$(($(date +%s) - s))" "$(note "$name")" | tee -a "$out/summary.txt"
  if [ $r = FAIL ]; then grep -E -m 3 -- '--- FAIL|DATA RACE|panic:|FAIL|rror' "$out/$name.log" | sed 's/^/    /'; fi
}
skipped() { # reason: a step that could not run. Locally a note; in CI (CI is set) a failure, because a skip looks green.
  echo "$1" | tee -a "$out/summary.txt"
  if [ -n "${CI:-}" ] && [ "$mode" = check ]; then echo "    a skipped step fails in CI"; failed=1; fi
}
note() { # one fact from the log, where there is one
  grep -hE -o 'DATA RACE|complete [0-9]+, refused [0-9]+, reported cuts [0-9]+|ok [0-9]+, refused [0-9]+, left [0-9]+|race reports: [0-9]+|heap \+[0-9.]+ KB per stream|[0-9]+ histories|flaky provider: ok [0-9]+ of [0-9]+|NOT APPLIED.*|SURVIVED.*' "$out/$1.log" 2>/dev/null | sort -u | tr '\n' ';' | cut -c1-100
}
# The user-race tests, by name, so a new one named TestUsers... or ...Race... joins by itself.
users='Users|Race|Chaos|Stress|Probe|Reload|Concurrent|Leak|Shutdown'
fuzz() { # seconds
  for t in jsonscan:FuzzValid jsonscan:FuzzKeys jsonscan:FuzzUnescape protocol:FuzzParseChat protocol:FuzzSSE protocol:FuzzClassifyChunk protocol:FuzzEdit provider:FuzzClassify provider:FuzzTranslate journal:FuzzRead; do
    # "context deadline exceeded" with no failing input is the Go tool stopping late, not a finding.
    step "fuzz-${t#*:}" "go test -run '^\$' -fuzz '^${t#*:}\$' -fuzztime ${1}s ./internal/${t%:*} >$out/f.tmp 2>&1; r=\$?; cat $out/f.tmp; [ \$r = 0 ] || { grep -q 'context deadline exceeded' $out/f.tmp && ! grep -qE 'Failing input|panic' $out/f.tmp; }"
  done
}

echo "== $mode, commit $(git describe --always --dirty --abbrev=12)"
step format      'test -z "$(gofmt -s -l .)" || { gofmt -s -l .; exit 1; }'
step vet         'go vet ./... && go vet -tags e2e ./cmd/tracer && go vet -tags stress ./cmd/tracer && go vet -tags live ./cmd/tracer && (cd tools/mockllm && go vet ./...) && (cd tools/loadgen && go vet ./...)'
step linux       'make linux'
step static      'go test -count=1 ./internal/archtest'
# staticcheck when installed (make tools): more misuse than vet finds; every module.
if [ -x bin/tools/staticcheck ]; then
  step staticcheck 'bin/tools/staticcheck ./... && (cd tools/mockllm && GOWORK=off ../../bin/tools/staticcheck ./...) && (cd tools/loadgen && GOWORK=off ../../bin/tools/staticcheck ./...) && (cd tools/storebench && GOWORK=off ../../bin/tools/staticcheck ./...)'
else
  skipped "staticcheck not installed: skipped (make tools)"
fi
step unit-race   'TRACER_PG_URL="" TRACER_REDIS_URL="" go test -race -short ./... && (cd tools/mockllm && go test -race -short ./...) && (cd tools/loadgen && go test -race -short ./...)'
step user-races  "go test -race -short -count=1 -v -run '$users' ./internal/... ./cmd/tracer"
step interleave  'go test -count=1 -run EveryInterleavingOfMoney ./internal/budget' # depth 6, 1.5 million histories, about 30 s
step formal      'scripts/formal.sh' # TLA+ models: today's rules pass, the old rules fail (skipped without java)
step mutations-apply "TRACER_MUTATION_APPLY_ONLY=1 scripts/mutate.sh" # a code change must not silently retire a mutation
step e2e         'scripts/e2e.sh'
# The stores: the own container tracer-postgres (make stores), or an explicit TRACER_PG_URL.
pg_url="${TRACER_PG_URL:-}"
if [ -z "$pg_url" ] && docker inspect -f '{{.State.Running}}' tracer-postgres 2>/dev/null | grep -q true; then
  pg_url='postgres://postgres@127.0.0.1:15432/tracer?sslmode=disable'
fi
# Redis: the own container tracer-redis, or an explicit TRACER_REDIS_URL.
redis_url="${TRACER_REDIS_URL:-}"
if [ -z "$redis_url" ] && docker inspect -f '{{.State.Running}}' tracer-redis 2>/dev/null | grep -q true; then
  redis_url='redis://127.0.0.1:16379/0'
fi
slow=''; [ "$mode" = release ] && slow=1 # kill -9 with real processes, about 80 s
# The outage tests stop and start the own containers: only in release and only when the stores are those
# containers (an explicit TRACER_PG_URL elsewhere, e.g. Colab, is not ours to stop) (BUG-65).
own=''
if [ "$mode" = release ] && [ "$pg_url" = 'postgres://postgres@127.0.0.1:15432/tracer?sslmode=disable' ] && { [ -z "$redis_url" ] || [ "$redis_url" = 'redis://127.0.0.1:16379/0' ]; }; then own=1; fi
[ -n "$pg_url" ] && [ -z "$redis_url" ] && skipped "tracer-redis is not running: redis tests skipped (make stores)"
[ "$mode" = release ] && [ -z "$own" ] && echo "stores are not the own containers: outage tests skipped" | tee -a "$out/summary.txt"
if [ -n "$pg_url" ]; then
  step stores    "TRACER_PG_URL='$pg_url' TRACER_REDIS_URL='$redis_url' go test -race -count=1 -v ./internal/store ./internal/admin && TRACER_PG_URL='$pg_url' TRACER_REDIS_URL='$redis_url' TRACER_SLOW='$slow' TRACER_DOCKER='$own' go test -race -count=1 -timeout 600s -v -run 'WithTheDatabase|ShareRedis' ./cmd/tracer"
else
  skipped "tracer-postgres is not running: store tests skipped (make stores)"
fi

if [ "$mode" = check ]; then
  fuzz 3
else
  # One process per repetition: the race detector's own memory grows with repetitions.
  for cpu in 1 4 8; do for rep in 1 2 3 4 5; do
    step "races-cpu$cpu-$rep" "go test -race -count=1 -cpu $cpu -timeout 20m ./internal/server ./internal/proxy ./internal/dispatch ./internal/capacity ./internal/telemetry ./internal/pipeline ./internal/reqctx ./internal/observe ./internal/budget ./internal/journal ./internal/auth && TRACER_PG_URL='$pg_url' TRACER_REDIS_URL='$redis_url' go test -race -count=1 -cpu $cpu -timeout 20m ./internal/store ./internal/admin && go test -race -count=1 -cpu $cpu -timeout 20m ./cmd/tracer"
  done; done
  step interleavings "TRACER_DEPTH=11 go test -count=1 -v -timeout 30m -run EveryInterleaving ./internal/capacity && TRACER_DEPTH=8 go test -count=1 -v -timeout 60m -run EveryInterleavingOfMoney ./internal/budget"
  step mutations   'scripts/mutate.sh'
  step users-long  "go test -race -count=5 -v -timeout 30m -run 'Users|Chaos|Probe|Reload' ./internal/dispatch ./internal/capacity"
  step large-race  "go test -race -count=3 -v -timeout 30m -run 'LargeInputs' ./cmd/tracer"
  fuzz 60
  step corpus      'make corpus'
  step stress      'scripts/stress.sh plain && scripts/stress.sh race'
  step stress-refusal 'make stress-refusal'

  # money under load: two gateways on PostgreSQL and Redis, paying clients, a rolling restart (needs both stores)
  if [ -n "$pg_url" ] && [ -n "$redis_url" ]; then
    step stress-money "TRACER_PG_URL='$pg_url' TRACER_REDIS_URL='$redis_url' scripts/stress.sh money && TRACER_PG_URL='$pg_url' TRACER_REDIS_URL='$redis_url' scripts/stress.sh money-race"
  fi
  step repeatable  'make load SPEC=repeatability'
  for e in flaky limit failover overload burst; do step "experiment-$e" "make load SPEC=$e"; done
  step bench       'scripts/bench.sh release'
  # Known vulnerabilities in the code paths we call (needs the network for the database of vulnerabilities).
  if [ -x bin/tools/govulncheck ]; then step govulncheck 'bin/tools/govulncheck ./...'; else echo "govulncheck not installed: skipped (make tools)" | tee -a "$out/summary.txt"; fi
  # Coverage, reported per package, no threshold: it shows branches nobody tests. With the
  # stores when available.
  step coverage    "TRACER_PG_URL='$pg_url' TRACER_REDIS_URL='$redis_url' go test -short -count=1 -coverpkg=./internal/...,./cmd/... -coverprofile=$out/cover.out ./internal/... ./cmd/... >$out/cover-test.log 2>&1 || { cat $out/cover-test.log; exit 1; }; go tool cover -func=$out/cover.out | tail -1"
  if docker info >/dev/null 2>&1; then
    step docker-tests  'scripts/docker.sh test'
    step docker-stress 'scripts/docker.sh stress'
  else
    echo "docker is not running: Linux steps skipped" | tee -a "$out/summary.txt"
  fi
  if [ -n "${COMMANDCODE_API_KEY:-}" ] && [ "${LIVE:-0}" = 1 ]; then step live 'make live'; else echo "live test skipped (LIVE=1 to run it; it costs a little)" | tee -a "$out/summary.txt"; fi
fi
[ $failed = 0 ] && echo "== $mode: all ok" || echo "== $mode: FAILED, see $out"
exit $failed
