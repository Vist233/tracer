#!/bin/sh
# End-to-end check (make e2e): the real gateway and mockllm binaries as separate processes over TCP.
# Mock: one backend with the calibrated A100 engine profile. Ports 18100-18190 must be free.
set -eu
cd "$(dirname "$0")/.."
work=bin/e2e
mkdir -p "$work/logs"
go build -o "$work/gateway" ./cmd/tracer
(cd tools/mockllm && go build -o "../../$work/mockllm" ./cmd/mockllm)

# The queue is off here: these tests check the rest rules themselves (503 and Retry-After while a place rests,
# nothing reaches it); the queue has its own end-to-end test (cmd/tracer/queue_test.go).
cat > "$work/gateway.json" <<JSON
{
  "listen": {"public": "127.0.0.1:18180", "admin": "127.0.0.1:18181", "ops": "127.0.0.1:18190"},
  "test_timeouts": {"drain": "20s", "keep_alive_after": "100ms", "keep_alive_every": "50ms"},
  "channels": [{"id": "mock", "base_url": "http://127.0.0.1:18101", "profile": "openai", "models": {"qwen3.6": "qwen3.6"}}],
  "routing": {"qwen3.6": ["mock"]},
  "limits": {"max_context_tokens": 200000},
  "queue": {"max_wait": "0s"},
  "request_log": {"dir": "$work/logs"}
}
JSON

"$work/mockllm" -port 18101 -admin-port 18100 -backends 1 -profile a100-35b >"$work/mock.log" 2>&1 &
mock=$!
"$work/gateway" -config "$work/gateway.json" >"$work/gateway.log" 2>&1 &
gw=$!
trap 'kill $gw $mock 2>/dev/null || true' EXIT

for i in $(seq 1 100); do
  if curl -fs http://127.0.0.1:18190/healthz >/dev/null && curl -fs http://127.0.0.1:18100/mock/stats >/dev/null; then break; fi
  sleep 0.1
done

TRACER_E2E_PUBLIC=127.0.0.1:18180 TRACER_E2E_OPS=127.0.0.1:18190 TRACER_E2E_MOCK_ADMIN=127.0.0.1:18100 \
TRACER_E2E_GATEWAY_PID=$gw TRACER_E2E_MOCK=127.0.0.1:18101 TRACER_E2E_LOGS="$PWD/$work/logs" \
  go test -tags e2e -run E2E -v -count=1 -timeout 10m ./cmd/tracer

# The drain test sent SIGTERM; the gateway must have exited cleanly.
wait $gw
echo "gateway exited with status $?"
