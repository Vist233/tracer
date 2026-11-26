#!/bin/sh
# Damages internal/capacity (and a rule of internal/dispatch) on purpose, one rule at a time, and checks that its tests notice. The working tree is
# not touched: the damaged file is an overlay. Exit 1 if a damage survives or no longer applies.
set -u
cd "$(dirname "$0")/.."
f=internal/capacity/capacity.go
out=bin/test/mutate
mkdir -p "$out"
failed=0
mut() { # name perl-expression
  perl -0pe "$2" $f >"$out/m.go"
  if cmp -s $f "$out/m.go"; then echo "NOT APPLIED  $1"; failed=1; return; fi
  printf '{"Replace":{"%s":"%s"}}' "$PWD/$f" "$PWD/$out/m.go" >"$out/o.json"
  if go test -short -count=1 -overlay "$out/o.json" "./$(dirname $f)" >"$out/m.log" 2>&1; then
    echo "SURVIVED     $1"; failed=1
  elif grep -q 'build failed' "$out/m.log"; then
    echo "NO BUILD     $1"; failed=1
  else
    echo "caught       $1: $(grep -oE '^--- FAIL: [A-Za-z0-9]+' "$out/m.log" | sed 's/.*: //' | tr '\n' ' ')"
  fi
}
mut 'every failure counts (BUG-23, BUG-27)' 's/if s\.n == 0 \|\| order > s\.last \{/if true {/'
mut 'a row never grows' 's/if s\.n == 0 \|\| order > s\.last \{/if s.n == 0 {/'
mut 'the probe is kept on a cancel' 's/\tif h\.probe \{\n\t\tp\.probing = false\n\t\}\n\treturn rested/\treturn rested/'
mut 'the probe is kept when the model rests' 's/(p\.requests--\n)\tif h\.probe \{\n\t\tp\.probing = false\n\t\}/$1/'
mut 'a row counts whatever its length in time (BUG-27)' 's/ && r\.At\.Sub\(row\.first\) >= r\.Over//'
mut 'two probes' 's/case p\.probing:/case false:/'
mut 'a rest may get shorter' 's/if r\.Until\.After\(p\.rest\) \{/if true {/'
mut 'any success ends a rest' 's/if h\.probe \{\n\t\tp\.rest, p\.probing/if true {\n\t\tp.rest, p.probing/'
mut 'an answer proves nothing until its end (BUG-26)' 's/(func \(l \*Lease\) Answered\(\) \{\n)/$1\treturn\n/'
mut 'a lease ends twice' 's/if !l\.done\.CompareAndSwap\(false, true\) \{/l.done.Store(true)\n\tif false {/'
mut 'a long silence proves nothing (BUG-29)' 's/silent := r\.Silent > 0/silent := false \&\& r.Silent > 0/'
mut 'an answer elsewhere does not break a silence (BUG-29)' 's/ && p\.lives == h\.lives//'
mut 'broken answers end with a beginning one (BUG-28)' 's/row = &p\.cuts/row = &p.strikes/'
mut 'a whole answer does not end broken ones (BUG-28)' 's/\t\tp\.cuts = streak\{\} \/\/ a whole answer\n//'
f=internal/dispatch/dispatch.go
mut 'places named by the public model (BUG-46)' 's/ch\.cap\.(Ready|Reserve)\(ch\.Models\[model\]/ch.cap.$1(model/g'
exit $failed
