#!/bin/sh
# Local deployment test (D-61): builds static Linux binaries, an image FROM scratch, starts deploy/compose.yaml
# (containers tracer-deploy-*), runs cmd/tracer's deploy tests against it and removes it.
set -eu
cd "$(dirname "$0")/.."
arch=$(docker info --format '{{.Architecture}}' | sed 's/x86_64/amd64/; s/aarch64/arm64/')
work=bin/deploy
mkdir -p "$work"
export CGO_ENABLED=0 GOOS=linux GOARCH=$arch
go build -o "$work/tracer" ./cmd/tracer
go build -o "$work/tracerctl" ./cmd/tracerctl
(cd tools/mockllm && go build -o "../../$work/mockllm" ./cmd/mockllm)
unset GOOS GOARCH
for n in 1 2; do
  cat > "$work/gw$n.json" <<JSON
{
  "listen": {"public": "0.0.0.0:8080", "admin": "127.0.0.1:8081", "ops": "127.0.0.1:9090"},
  "channels": [{"id": "mock", "base_url": "http://mock:18101", "profile": "openai", "models": {"qwen3.6": "qwen3.6"}}],
  "routing": {"qwen3.6": ["mock"]},
  "store": {"postgres_env": "TRACER_PG_URL", "redis_env": "TRACER_REDIS_URL", "instance": "gw$n", "admin_token_env": "TRACER_ADMIN"},
  "request_log": {"dir": ""}
}
JSON
done
cp deploy/Dockerfile "$work/"
docker build -q -t tracer-deploy-bin "$work" >/dev/null
compose="docker compose -f deploy/compose.yaml"
trap '$compose down -v >/dev/null 2>&1 || true' EXIT
$compose up -d
TRACER_DEPLOY=1 go test -tags deploy -run Deploy -v -count=1 -timeout 15m ./cmd/tracer
