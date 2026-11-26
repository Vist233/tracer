#!/bin/sh
# Stress run (make stress): usage scripts/stress.sh plain|race|money|money-race
# The gateway binary is built plain or with the race detector; mock and client are always plain.
# money: two gateways with PostgreSQL and Redis (the own containers, make stores) under paying clients
# (TestStressDMoney starts them itself); money-race the same with the race detector.
# A data race makes the gateway exit 66, and its report stays in bin/stress-MODE/gateway.log.
set -eu
mode=${1:?plain, race, money or money-race}
cd "$(dirname "$0")/.."
work=bin/stress-$mode
rm -rf "$work"; mkdir -p "$work/logs"

case $mode in money|money-race)
  flag=""; clients=${TRACER_STRESS_CLIENTS:-200}; dur=${TRACER_STRESS_DURATION:-60s}
  # race: fewer clients (the race runtime's goroutine limit) and longer
  if [ $mode = money-race ]; then flag=-race; clients=${TRACER_STRESS_CLIENTS:-60}; dur=${TRACER_STRESS_DURATION:-120s}; fi
  pg=${TRACER_PG_URL:-postgres://postgres@127.0.0.1:15432/tracer?sslmode=disable}
  redis=${TRACER_REDIS_URL:-redis://127.0.0.1:16379/0}
  go build $flag -o "$work/gateway" ./cmd/tracer
  (cd tools/mockllm && go build -o "../../$work/mockllm" ./cmd/mockllm)
  go test -c -tags stress -o "$work/stress.test" ./cmd/tracer
  "$work/mockllm" -port 18301 -admin-port 18300 -backends 1 -profile paced -step 2ms >"$work/mock.log" 2>&1 &
  mock=$!
  trap 'kill $mock 2>/dev/null || true' EXIT
  for i in $(seq 1 100); do curl -fs http://127.0.0.1:18300/mock/stats >/dev/null && break; sleep 0.1; done
  status=0
  (cd cmd/tracer && TRACER_STRESS_BIN="$PWD/../../$work/gateway" TRACER_STRESS_LOGS="$PWD/../../$work/logs" TRACER_E2E_DIRECT=127.0.0.1:18301 \
    TRACER_PG_URL="$pg" TRACER_REDIS_URL="$redis" TRACER_STRESS_CLIENTS=$clients TRACER_STRESS_DURATION=$dur \
    ../../"$work/stress.test" -test.run StressDMoney -test.v -test.timeout 30m) || status=$?
  echo "stress $mode: tests exit $status, race reports: $(cat "$work"/logs/gw*.log | grep -c 'DATA RACE' || true), panics: $(cat "$work"/logs/gw*.log | grep -ci 'panic' || true)"
  exit $status;;
esac
flag=""; levels=500,1000,2000,5000; chaos=120s; cap=5000; step=200ms
# The race runtime dies above 8128 goroutines; the gateway uses 4 per stream.
if [ "$mode" = race ]; then flag=-race; levels=250,500,1000,1500; chaos=300s; cap=1600; fi
go build $flag -o "$work/gateway" ./cmd/tracer
(cd tools/mockllm && go build -o "../../$work/mockllm" ./cmd/mockllm)
go test -c -tags stress -o "$work/stress.test" ./cmd/tracer

cat > "$work/gateway.json" <<JSON
{
  "listen": {"public": "127.0.0.1:18280", "admin": "127.0.0.1:18281", "ops": "127.0.0.1:18290"},
  "test_timeouts": {"drain": "20s", "idle_gap": "20s", "client_write": "20s"},
  "channels": [{"id": "mock", "base_url": "http://127.0.0.1:18201", "profile": "openai", "models": {"qwen3.6": "qwen3.6"}}],
  "routing": {"qwen3.6": ["mock"]},
  "limits": {"max_context_tokens": 200000, "max_open_requests": $cap},
  "request_log": {"dir": "$work/logs"}
}
JSON

"$work/mockllm" -port 18201 -admin-port 18200 -backends 1 -profile paced -step $step >"$work/mock.log" 2>&1 &
mock=$!
GORACE="halt_on_error=1" "$work/gateway" -config "$work/gateway.json" >"$work/gateway.log" 2>&1 &
gw=$!
trap 'kill $gw $mock 2>/dev/null || true' EXIT
ready=0
for i in $(seq 1 100); do
  if curl -fs http://127.0.0.1:18290/healthz >/dev/null && curl -fs http://127.0.0.1:18200/mock/stats >/dev/null; then ready=1; break; fi
  sleep 0.1
done
[ $ready = 1 ] || { echo "gateway or mock did not start"; tail "$work/gateway.log" "$work/mock.log"; exit 1; }

status=0
(cd cmd/tracer && TRACER_E2E_PUBLIC=127.0.0.1:18280 TRACER_E2E_OPS=127.0.0.1:18290 TRACER_E2E_MOCK_ADMIN=127.0.0.1:18200 \
TRACER_E2E_DIRECT=127.0.0.1:18201 TRACER_E2E_GATEWAY_PID=$gw TRACER_STRESS_LEVELS=$levels TRACER_STRESS_CHAOS=$chaos TRACER_STRESS_CAP=$cap \
  ../../"$work/stress.test" -test.run Stress -test.v -test.timeout 30m) || status=$?
kill -TERM $gw 2>/dev/null || true
gwstatus=0; wait $gw || gwstatus=$?
echo "stress $mode: tests exit $status, gateway exit $gwstatus, race reports: $(grep -c 'DATA RACE' "$work/gateway.log" || true), panics: $(grep -ci 'panic' "$work/gateway.log" || true)"
[ $status = 0 ] && [ $gwstatus = 0 ]
