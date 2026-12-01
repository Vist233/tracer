---------------------------- MODULE Failover ----------------------------
(* Channel A can run out of money; channel B is always well. Each request
   tries A unless A rests, and goes on to B when A refuses with a retryable
   verdict. Maps to the code:
     EnterA / SkipA  capacity Channel.Reserve, hold.enter, blockedLocked
     ReplyA          dispatch Stage.attempt: Classify, then lease Success,
                     Fail (rest) or Cancel; healthyLocked ends a rest on a probe
     ReplyB          the next place in the route answers
     Expire          the rest's Until passes
     TopUp           the owner pays the provider
   Constants pick the variant:
     OldClassify     money words in a 400 read as Client (before OP-6)
     ClientFirst     the provider judges a bad request before it checks money
     ClientEndsRest  a Client verdict on a probe ends the rest (code today) *)
EXTENDS Naturals

CONSTANTS Reqs, OldClassify, ClientFirst, ClientEndsRest

VARIABLES rest, reason, probing, funded, st, probe, bad, res

vars == <<rest, reason, probing, funded, st, probe, bad, res>>

TypeOK ==
  /\ rest \in {"none", "resting", "over"}
  /\ reason \in {"", "money"}
  /\ probing \in BOOLEAN /\ funded \in BOOLEAN
  /\ st \in [Reqs -> {"new", "onA", "onB", "done"}]
  /\ probe \in [Reqs -> BOOLEAN] /\ bad \in [Reqs -> BOOLEAN]
  /\ res \in [Reqs -> {"", "ok", "client"}]

Init ==
  /\ rest = "none" /\ reason = "" /\ probing = FALSE /\ funded = FALSE
  /\ st = [r \in Reqs |-> "new"] /\ probe = [r \in Reqs |-> FALSE]
  /\ bad \in [Reqs -> BOOLEAN] /\ res = [r \in Reqs |-> ""]

Blocked == rest = "resting" \/ (rest = "over" /\ probing)

\* What provider A says to request r.
Reply(r) ==
  IF funded THEN (IF bad[r] THEN "client" ELSE "ok")
  ELSE IF bad[r] /\ ClientFirst THEN "client" ELSE "money"

\* The gateway's verdict on that reply.
Verdict(k) == IF OldClassify /\ k = "money" THEN "client" ELSE k

EnterA(r) ==
  /\ st[r] = "new" /\ ~Blocked
  /\ st' = [st EXCEPT ![r] = "onA"]
  /\ probe' = [probe EXCEPT ![r] = (rest # "none")]
  /\ probing' = (probing \/ rest # "none")
  /\ UNCHANGED <<rest, reason, funded, bad, res>>

SkipA(r) ==
  /\ st[r] = "new" /\ Blocked
  /\ st' = [st EXCEPT ![r] = "onB"]
  /\ UNCHANGED <<rest, reason, probing, funded, probe, bad, res>>

ReplyA(r) ==
  LET k == Verdict(Reply(r)) IN
  /\ st[r] = "onA"
  /\ probing' = (probing /\ ~probe[r])
  /\ IF k = "money"
       THEN /\ rest' = "resting" /\ reason' = "money"
            /\ st' = [st EXCEPT ![r] = "onB"] /\ UNCHANGED res
       ELSE /\ IF probe[r] /\ (k = "ok" \/ ClientEndsRest)
                 THEN rest' = "none" /\ reason' = ""
                 ELSE UNCHANGED <<rest, reason>>
            /\ st' = [st EXCEPT ![r] = "done"]
            /\ res' = [res EXCEPT ![r] = k]
  /\ UNCHANGED <<funded, probe, bad>>

ReplyB(r) ==
  /\ st[r] = "onB"
  /\ st' = [st EXCEPT ![r] = "done"]
  /\ res' = [res EXCEPT ![r] = IF bad[r] THEN "client" ELSE "ok"]
  /\ UNCHANGED <<rest, reason, probing, funded, probe, bad>>

Expire == rest = "resting" /\ rest' = "over" /\ UNCHANGED <<reason, probing, funded, st, probe, bad, res>>

TopUp == ~funded /\ funded' = TRUE /\ UNCHANGED <<rest, reason, probing, st, probe, bad, res>>

Done == \A r \in Reqs : st[r] = "done"

Next ==
  \/ \E r \in Reqs : EnterA(r) \/ SkipA(r) \/ ReplyA(r) \/ ReplyB(r)
  \/ Expire \/ TopUp
  \/ (Done /\ UNCHANGED vars)

Spec == Init /\ [][Next]_vars

\* The client never gets an error for a request it sent well (OP-6 symptom).
GoodRequestsAnswered == \A r \in Reqs : (st[r] = "done" /\ ~bad[r]) => res[r] = "ok"

\* A money rest ends only when the account can pay: otherwise the next
\* request is sent to an empty account again.
MoneyRestEndsOnlyWhenFunded ==
  [][(reason = "money" /\ rest # "none" /\ rest' = "none") => funded]_vars

\* At most one probe at a time.
OneProbe == \A r, q \in Reqs : (st[r] = "onA" /\ st[q] = "onA" /\ probe[r] /\ probe[q]) => r = q
=============================================================================
