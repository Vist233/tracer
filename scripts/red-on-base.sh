#!/bin/sh
# Red on base: a change to the Go code brings a test that fails on the code before the change.
# The test functions the change adds (func Test.../Fuzz...) run on BASE with the change's test files copied
# over; at least one must fail there. That they pass on the change itself is make check's job.
# No Go code changed (docs, tests, scripts): passes. A change that needs no test says why in a commit
# message line "No-test: <reason>", or carries the PR label no-test (NO_TEST=1).
# usage: scripts/red-on-base.sh BASE [HEAD]
set -eu
cd "$(dirname "$0")/.."
base=$1
head=${2:-HEAD}
code=$(git diff --name-only --diff-filter=AMR "$base" "$head" -- '*.go' ':!*_test.go')
if [ -z "$code" ]; then echo "red-on-base: no Go code changed"; exit 0; fi
waiver=$(git log --format=%B "$base..$head" | grep -m1 '^No-test: ' || true)
if [ -n "$waiver" ] || [ "${NO_TEST:-}" = 1 ]; then echo "red-on-base: waived (${waiver:-label no-test})"; exit 0; fi
new=$(git diff -U0 "$base" "$head" -- '*_test.go' | awk '
  /^\+\+\+ b\// { file = substr($0, 7) }
  /^\+func (Test|Fuzz)[A-Za-z0-9_]+\(/ {
    match($0, /(Test|Fuzz)[A-Za-z0-9_]+/); dir = file; sub(/\/[^\/]*$/, "", dir)
    print dir, substr($0, RSTART, RLENGTH)
  }')
if [ -z "$new" ]; then
  echo "red-on-base: Go code changed but no test function was added:"
  echo "$code" | sed 's/^/  /'
  echo "add a test that fails before the change, or a commit message line 'No-test: <reason>'"
  exit 1
fi
wt=$(mktemp -d)
trap 'git worktree remove --force "$wt" >/dev/null 2>&1 || true; rm -rf "$wt"' EXIT
git worktree add -q --detach "$wt" "$base"
for f in $(git diff --name-only --diff-filter=AMR "$base" "$head" -- '*_test.go'); do
  mkdir -p "$wt/$(dirname "$f")"
  git show "$head:$f" >"$wt/$f"
done
red=0
for dir in $(echo "$new" | cut -d' ' -f1 | sort -u); do
  names=$(echo "$new" | awk -v d="$dir" '$1 == d { print $2 }' | paste -sd'|' -)
  if [ ! -d "$wt/$dir" ] || [ -z "$(cd "$wt/$dir" && ls ./*.go 2>/dev/null | grep -v _test.go)" ]; then
    echo "red      $dir: a new package, nothing to fail on before it"; red=1; continue
  fi
  if (cd "$wt" && go test -count=1 -run "^($names)\$" "./$dir") >"$wt/red.log" 2>&1; then
    echo "green    $dir: $names pass on $base"
  elif grep -q -- '--- FAIL' "$wt/red.log"; then
    echo "red      $dir: $(grep -o -- '--- FAIL: [A-Za-z0-9_]*' "$wt/red.log" | sed 's/--- FAIL: //' | sort -u | paste -sd' ' -)"; red=1
  else
    echo "red      $dir: does not build on $base (the test uses what the change adds)"; red=1
  fi
done
if [ $red = 1 ]; then echo "red-on-base: ok"; exit 0; fi
echo "red-on-base: every added test passes on the code before the change, so none shows what the change fixes"
exit 1
