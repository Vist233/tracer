#!/bin/sh
# Damages internal/capacity, a rule of internal/dispatch and the rules of internal/budget on purpose, one rule at a time, and checks that its tests notice. The working tree is
# not touched: the damaged file is an overlay. Exit 1 if a damage survives or no longer applies.
set -u
cd "$(dirname "$0")/.."
f=internal/capacity/capacity.go
out=bin/test/_mutate # "_": go ./... skips it, the damaged copy is not a package
mkdir -p "$out"
failed=0
mut() { # name perl-expression [test-name-regexp]
  if [ -n "${TRACER_MUTATION_FILTER:-}" ] && ! printf '%s' "$1" | grep -qE "$TRACER_MUTATION_FILTER"; then return; fi
  perl -0pe "$2" $f >"$out/m.go"
  if cmp -s $f "$out/m.go"; then echo "NOT APPLIED  $1"; failed=1; return; fi
  if [ -n "${TRACER_MUTATION_APPLY_ONLY:-}" ]; then return; fi # make check: every damage still applies, no tests
  printf '{"Replace":{"%s":"%s"}}' "$PWD/$f" "$PWD/$out/m.go" >"$out/o.json"
  if go test -short -count=1 -run "${3:-.}" -overlay "$out/o.json" "./$(dirname $f)" >"$out/m.log" 2>&1; then
    echo "SURVIVED     $1"; failed=1
  elif grep -q 'build failed' "$out/m.log"; then
    echo "NO BUILD     $1"; failed=1
  elif ! grep -q '^--- FAIL:' "$out/m.log"; then
    echo "NO TEST FAILURE $1 (see $out/m.log)"; failed=1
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
mut 'any success ends a rest' 's/if h\.probe \{\n\t\tp\.rest, p\.reason/if true {\n\t\tp.rest, p.reason/'
mut 'an answer proves nothing until its end (BUG-26)' 's/(func \(l \*Lease\) Answered\(\) \{\n)/$1\treturn\n/'
mut 'a lease ends twice' 's/if !l\.done\.CompareAndSwap\(false, true\) \{/l.done.Store(true)\n\tif false {/'
mut 'a long silence proves nothing (BUG-29)' 's/silent := r\.Silent > 0/silent := false \&\& r.Silent > 0/'
mut 'an answer elsewhere does not break a silence (BUG-29)' 's/ && p\.lives == h\.lives//'
mut 'broken answers end with a beginning one (BUG-28)' 's/row = &p\.cuts/row = &p.strikes/'
mut 'a whole answer does not end broken ones (BUG-28)' 's/\t\tp\.cuts = streak\{\} \/\/ a whole answer\n//'
f=internal/dispatch/dispatch.go
mut 'places named by the public model (BUG-46)' 's/ch\.cap\.(Ready|Reserve)\(ch\.Models\[model\]/ch.cap.$1(model/g'
f=internal/dispatch/queue.go
mut 'the queue does not rotate between keys (D-60)' 's/\t\tq\.pos\+\+\n/\t\t_ = 0\n/'
mut 'a turn handed to a leaving request is lost' 's/\tcase <-ch:\n\t\tq\.passLocked\(\)\n/\tcase <-ch:\n/'
mut 'two requests hold the turn' 's/\tif !q\.held \&\& len\(q\.ring\) == 0 \{/\tif len(q.ring) == 0 {/'
mut 'a key leaving moves the turn past the next key' 's/\t\t\tif i < q\.pos \{\n\t\t\t\tq\.pos--\n\t\t\t\}\n//'
mut 'a key may queue without bound' 's/q\.waiting\[key\] >= q\.perKey \|\| //'
f=internal/budget/wallet.go
mut 'available forgets pending (R-c)' 's/return w\.lease - w\.reserved - w\.pending/return w.lease - w.reserved/'
f=internal/budget/budget.go
mut 'a ticket settles twice (R-f)' 's/if t == nil \|\| !t\.settled\.CompareAndSwap\(false, true\) \{/if t == nil {/'
mut 'spending goes on without a beat (R-b)' 's/if b\.o\.Clock\.Since\(\*b\.lastOK\.Load\(\)\) > b\.o\.StaleAfter \{/if false {/'
mut 'a refused take keeps what it took (all or nothing)' 's/(if e := t\.limit\(ctx, lim\.prefix, lim\.l\); e != nil \{\n\t\t\t\t)t\.undo\(\)\n/$1/'
mut 'an empty account asks PostgreSQL per request (BUG-69)' 's/if b\.o\.Clock\.Now\(\)\.Before\(w\.empty\) \{/if false {/'
mut 'waiting needs are not added (BUG-49)' 's/w\.need \+= worst/w.need = max(w.need, worst)/'
f=internal/budget/sync.go
mut 'a failed flush drops its charges (R-a)' 's/b\.entries, b\.attempts = append\(es, b\.entries\.\.\.\), append\(as, b\.attempts\.\.\.\)/_ = as/'
mut 'a fresh grant keeps other blocks (R1)' 's/if g\.Fresh \{/if false {/'
mut 'a wanted give-back leaves the spare in reach (BUG-48)' 's/\t\t\tw\.lease -= spare \/\/ out of reach/\t\t\t_ = spare \/\/ out of reach/'
mut 'a beat keeps the lease memory had (R-c)' 's/\t\tw\.lease = leases\[w\.account\] .*\n//'
mut 'a fresh grant adds to the lease memory had (R1)' 's/w\.lease, w\.elsewhere, w\.granted = g\.Lease, g\.Elsewhere, g\.Got/w.lease, w.elsewhere, w.granted = w.lease+g.Got, g.Elsewhere, g.Got/'
mut 'a lease no wallet knows is kept (BUG-64)' 's/_ = b\.o\.Bank\.GiveBack\(sctx, account\)\n/_ = sctx\n/'
mut 'shutdown gives back what memory holds (BUG-68)' 's/give\[account\] = lease > 0/give[account] = lease < 0/'
mut 'a failed grant says "no money" (R-d)' 's/\t\tw\.failed = err != nil\n//'
mut 'a flush ignores the lease it reports (R-c)' 's/\t\tif l, ok := leases\[account\]; ok \{\n\t\t\tw\.lease = l\n\t\t\}\n/\t\t_ = leases\n/'
f=internal/budget/bucket.go
mut 'shared refunds unbounded (BUG-51)' 's/l\.have = min\(l\.have\+n, l\.block\(1\)\)/l.have += n/'
f=internal/protocol/chat.go
mut 'case aliases accepted (SEC-1)' 's/(func caseAlias\(key string, names \.\.\.string\) string \{\n)/$1\treturn ""\n/' '^TestParseChatRejectsCaseAliases$'
f=internal/config/load.go
mut 'production upstream timeouts ignored (BUG-97)' 's/if c\.UpstreamTimeouts\.UpstreamHeader != def\.UpstreamHeader \{/if false {/' '^TestBUG97ProductionUpstreamTimeoutsConfigurable$'
f=internal/provider/profile.go
mut 'extends overrides base rules (BUG-98)' 's/mergeRules\(bp\.Request, p\.Request\)/append(bp.Request, p.Request...)/' '^TestBUG98'
f=internal/observe/observe.go
mut 'early client_gone emits ms.overhead (BUG-99)' 's/ms\("overhead", logOverhead\(m, rc, len\(r\.stageNames\)\), true\)/d, ok = overhead(m, rc.Queued)\n\tms("overhead", d, ok)/' '^TestBUG99'
f=internal/route/route.go
mut 'affinity ignores the key (rotates)' 's/\t\tif key == 0 \{\n\t\t\treturn rotate/\t\tif true {\n\t\t\treturn rotate/' '^TestAffinity|^TestARest|^TestAdding'
mut 'affinity keeps the table order' 's/slices\.SortStableFunc\(order, /slices.SortStableFunc(order[:0], /' '^TestAffinity|^TestARest|^TestAdding'
mut 'rendezvous score ignores the channel' 's/return mix\(key \^ mix\(h\)\)/return mix(key)/' '^TestAffinity|^TestARest|^TestAdding|^TestScoreIsPinned'
mut 'session key reads only the head of a long opening' 's/h = hash64\(2, opening\[:sessionSpan\]\) \^ mix\(hash64\(3, opening\[len\(opening\)-sessionSpan:\]\)\+uint64\(len\(opening\)\)\)/h = hash64(2, opening[:sessionSpan])/' '^TestSessionKey$'
f=internal/dispatch/dispatch.go
mut 'prompt_cache_key is not read' 's/rc\.Req\.Find\("prompt_cache_key"\); n == 1/rc.Req.Find("prompt_cache_key"); n == 99/' '^TestTheClientsNameForAConversationWins$'
mut 'the policy gets no conversation key' 's/route\.Apply\(s\.policy, rc\.Decision\.Session, rows\)/route.Apply(s.policy, 0, rows)/' '^TestEveryTurnOfAConversationGoesToOneChannel$|^TestAConversationReturnsHomeAfterARest$'
f=internal/proxy/relay.go
mut 'the header wait is fixed whatever the prompt' 's/extra := s\.T\.prefill\(bodyLen\)/extra := time.Duration(0)/' '^TestTheHeaderWaitGrowsWithThePrompt$'
f=internal/capacity/capacity.go
mut 'a successful probe keeps the reason (SEC-4)' 's/p\.rest, p\.reason, p\.probing, p\.fails = time\.Time\{\}, "", false, streak\{\}/p.rest, p.probing, p.fails = time.Time{}, false, streak{}/' '^TestARestKeepsItsReasonUntilAProbeSucceeds$'
f=internal/dispatch/cachebook.go
mut 'a miss on the same channel is billed to the gateway (D-70)' 's/ok && prev\.channel != channel && /ok && /' '^TestTheCacheBook'
mut 'the cache never expires (D-70)' 's/ && now\.Sub\(prev\.at\) < cacheMemory//' '^TestTheCacheBook'
f=internal/budget/budget.go
mut 'the cache credit is not billed (D-70)' 's/billed := min\(cached\+clampTokens\(credit\), in\)/billed := min(cached, in)/' '^TestACacheCreditIsBilledAsCached$'
f=internal/dispatch/dispatch.go
mut 'a rest never names its reason (SEC-4)' 's/, Reason: v\.Kind\.String\(\)\}/}/' '^TestSEC4ARestNamesItsReason$'
mut 'the session value ignores the account (D-73)' 's/\tif rc\.Who != nil \{\n\t\tbinary\.BigEndian/\tif false \&\& rc.Who != nil {\n\t\tbinary.BigEndian/' '^TestTheGatewayNamesTheSessionForAProfileThatAsks$'
mut 'the session header is never set (D-73)' 's/rc\.SessionHeader, rc\.SessionValue = name, tag/_, _ = name, tag/' '^TestTheGatewayNamesTheSessionForAProfileThatAsks$'
mut 'dispatch never records the credit (D-70)' 's/o\.CacheCredit = s\.book\.served/_ = s.book.served/' '^TestAConversationMovedByARestIsCredited$'
f=internal/provider/classify.go
mut 'money is read only in a 402 (OP-6)' 's/case status == http\.StatusPaymentRequired, has\(noMoney\.\.\.\):/case status == http.StatusPaymentRequired:/' '^TestOP6AMoneyRefusalAsA400IsMoney$'
mut 'one word is enough for money (OP-6)' 's/"insufficient credit", "insufficient balance"/"insufficient", "balance"/' '^TestOP6AMoneyRefusalAsA400IsMoney$'
f=internal/dispatch/dispatch.go
mut 'an empty account ends the request (OP-6)' 's/\tif f\.Started \|\| !v\.Kind\.Retryable\(\) \{\n\t\treturn false, until, err/\tif true {\n\t\treturn false, until, err/' '^TestOP6AnEmptyAccountRestsAndTheRequestMovesOn$'
f=internal/jsonscan/strict.go
mut 'trailing data after owner JSON is accepted (BUG-80, BUG-89)' 's/\tif _, err := d\.Token\(\); err != io\.EOF \{\n\t\treturn ErrTrailing\n\t\}\n//' '^TestDecodeStrictRefusesUnknownFieldsAndTrailingData$'
mut 'unknown fields in owner JSON are accepted' 's/\td\.DisallowUnknownFields\(\)\n//' '^TestDecodeStrictRefusesUnknownFieldsAndTrailingData$'
f=internal/provider/profile.go
mut 'a clamp raises the token cap (BUG-81)' 's/k\.value = min\(k\.value, r\.Clamp\[1\]\)/k.value = r.Clamp[1]/' '^FuzzTranslate$'
mut 'only max_tokens is capped (BUG-58)' 's/\[\]string\{"max_tokens", "max_completion_tokens"\}/[]string{"max_tokens"}/' '^FuzzTranslate$'
f=internal/capacity/capacity.go
mut 'a judged probe holds the probe forever' 's/(p\.lives\+\+\n)\tif h\.probe \{\n\t\tp\.probing = false\n\t\}\n\}\n\n\/\/ Fail/$1}\n\n\/\/ Fail/' '^TestAJudgedProbeKeepsTheRestAndFreesTheProbe$'
f=internal/dispatch/dispatch.go
mut 'a client error on a probe ends a money rest (Failover.tla)' 's/lease\.Judged\(\) \/\/ the place is alive/lease.Success(0) \/\/ the place is alive/' '^TestAClientErrorOnAProbeDoesNotEndAMoneyRest$'
f=internal/dispatch/dispatch.go
mut 'the provider words are not kept for the failure log' 's/a\.Said = ch\.up\.Scrub\(failed\.Body\)/_ = failed.Body/' '^TestAFailedAttemptKeepsTheProvidersWords$'
f=internal/proxy/errors.go
mut 'the failure log keeps the upstream key and address' 's/msg = strings\.ReplaceAll\(msg, secret, "\[upstream\]"\)/_ = secret/' '^TestScrubRemovesKeyAndAddressAndBounds$' # first match: Scrub comes before sanitize
exit $failed
