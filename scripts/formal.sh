#!/bin/sh
# Checks the TLA+ models in formal/ with TLC. Each config states its expected result: the current
# code must pass, and the variant with an old rule must fail, which proves the model can see the
# bug it guards against. Needs Java 11+; tla2tools.jar is downloaded once into bin/tools, pinned.
set -eu
cd "$(dirname "$0")/.."
ver=v1.7.4
sum=936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88
jar=bin/tools/tla2tools-$ver.jar
if ! command -v java >/dev/null 2>&1; then echo "formal: skipped, no java"; [ -z "${CI:-}" ] || exit 1; exit 0; fi # in CI a skip fails
mkdir -p bin/tools bin/test/formal
if [ ! -f "$jar" ]; then
  curl -fsSL -o "$jar.part" "https://github.com/tlaplus/tlaplus/releases/download/$ver/tla2tools.jar"
  mv "$jar.part" "$jar"
fi
[ "$(shasum -a 256 "$jar" | cut -d' ' -f1)" = "$sum" ] || { echo "formal: tla2tools.jar checksum mismatch" >&2; exit 2; }
failed=0
check() { # spec config expect(pass|violates:<name>)
  log=bin/test/formal/$(basename "$2" .cfg).log
  (cd formal && java -XX:+UseParallelGC -cp "../$jar" tlc2.TLC -workers auto -metadir "../bin/test/formal/meta-$(basename "$2" .cfg)" -config "$2" "$1") >"$log" 2>&1 || true
  if [ "$3" = pass ]; then
    if grep -q "No error has been found" "$log"; then echo "ok        $2: $(grep -o '[0-9]* distinct states found' "$log")"; else echo "FAIL      $2 (see $log)"; failed=1; fi
  else
    if grep -q "${3#violates:} is violated" "$log"; then echo "ok        $2: ${3#violates:} violated as expected"; else echo "FAIL      $2: expected ${3#violates:} to be violated (see $log)"; failed=1; fi
  fi
}
# the code today, with a provider that judges a request before it checks money
check Failover.tla Failover.cfg pass
# before OP-6: money words in a 400 read as the client's fault
check Failover.tla Failover-op6-old.cfg violates:GoodRequestsAnswered
# before Lease.Judged: a client error on a probe ended a money rest
check Failover.tla Failover-client-ends-rest.cfg violates:MoneyRestEndsOnlyWhenFunded
exit $failed
