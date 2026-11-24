#!/bin/sh
# Runs every microbenchmark and saves a baseline for later comparison (bottleneck hunting,
# regressions between steps). Usage: scripts/bench.sh <name>   → bench/<name>.txt
# The machine's CPU line is dropped: the file keeps only benchmark names and numbers, plus a
# coarse machine class, so it can live in the repository (project rule: no machine evidence).
set -eu
name=${1:?usage: scripts/bench.sh <name>}
out="bench/$name.txt"
{
  echo "# machine class: ${BENCH_MACHINE:-laptop}; go $(go env GOVERSION); $(date -u +%Y-%m-%d)"
  go test -run '^$' -bench . -benchmem -count "${COUNT:-5}" ./internal/... | grep -v '^cpu:'
} > "$out"
echo "wrote $out"
