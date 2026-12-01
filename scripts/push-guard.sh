#!/bin/sh
# Checks every commit about to be pushed: author and committer are the configured local identity,
# no Co-Authored-By trailer (D-61), no secret in added lines, nothing from local/.
# As a pre-push hook it reads git's ref lines on stdin; by hand: sh scripts/push-guard.sh A..B
# A fake secret in a test is allowed only on a line that also says "secret-scan: fake".
set -eu
want_name=$(git config user.name)
want_mail=$(git config user.email)
zero=0000000000000000000000000000000000000000
fail=0
say() { echo "push-guard: $*" >&2; fail=1; }

ranges=""
if [ $# -gt 0 ]; then
  ranges=$1
else
  while read -r _lref lsha _rref rsha; do
    [ "$lsha" = "$zero" ] && continue
    if [ "$rsha" = "$zero" ]; then ranges="$ranges $lsha --not --remotes"; else ranges="$ranges $rsha..$lsha"; fi
  done
fi
[ -n "$ranges" ] || exit 0

# shellcheck disable=SC2086
commits=$(git rev-list $ranges)
for c in $commits; do
  short=$(git rev-parse --short "$c")
  an=$(git log -1 --format=%an "$c"); ae=$(git log -1 --format=%ae "$c")
  cn=$(git log -1 --format=%cn "$c"); ce=$(git log -1 --format=%ce "$c")
  if [ "$an" != "$want_name" ] || [ "$ae" != "$want_mail" ] || [ "$cn" != "$want_name" ] || [ "$ce" != "$want_mail" ]; then
    say "$short: author or committer is not the local git identity; fix with: git commit --amend --reset-author (on that commit)"
  fi
  if git log -1 --format=%B "$c" | grep -qi '^co-authored-by:'; then
    say "$short: Co-Authored-By trailer (D-61: none in this repository); remove it from the message"
  fi
  if git diff-tree --no-commit-id --name-only -r "$c" | grep -qE '^local/|(^|/)\.env$|\.pem$|(^|/)id_(rsa|ed25519)$'; then
    say "$short: adds a local/, .env, key or certificate file; these stay out of git"
  fi
  hits=$(git show --format= --unified=0 "$c" | grep -E '^\+' | grep -v '^+++' | grep -v 'secret-scan: fake' |
    grep -E 'sk-[A-Za-z0-9_-]{20,}|BEGIN [A-Z ]*PRIVATE KEY|AKIA[0-9A-Z]{16}|gh[pousr]_[A-Za-z0-9]{30,}|xox[baprs]-[A-Za-z0-9-]{10,}' || true)
  if [ -n "$hits" ]; then
    say "$short: added line looks like a secret; move it to an environment variable, or mark a test fake with 'secret-scan: fake'"
  fi
done
[ $fail -eq 0 ] && echo "push-guard: $(echo "$commits" | grep -c . || true) commit(s) ok"
exit $fail
