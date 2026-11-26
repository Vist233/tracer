# Bug and race log

Every defect found while building, how it was found, the root cause, the fix, and the test that now
guards it. Concurrency defects first. Kept for learning and for the interview story ("how do you
know it is correct?").

## Concurrency

### BUG-1 · Keep-alive timer read before it was assigned (data race) · step 1.6

- **Found by**: `go test -race` on `TestNonStreamKeepAlive`.
- **Where**: `internal/proxy/nonstream.go`.
- **What happened**: the handler did `ka.timer = time.AfterFunc(after, ka.fire)`. `AfterFunc` starts
  the timer immediately; its callback `fire` runs on another goroutine and calls `ka.timer.Reset`.
  The write of `ka.timer` (handler goroutine) and the read inside `fire` (timer goroutine) had no
  ordering between them. With a short delay, `fire` could run before the assignment finished and
  see a nil or half-written field.
- **Fix**: take the keep-alive mutex around the assignment. `fire` takes the same mutex first, so it
  cannot run until `ka.timer` is set; the mutex gives the happens-before edge the race detector
  asked for.
- **Guard**: `TestNonStreamKeepAlive`, `TestNonStreamKeepAliveThenError` under `-race`, run 3×.

### BUG-2 · A client that stopped reading was recorded as "client gone" · step 1.6

- **Found by**: `TestSlowClientIsCutAndUpstreamCancelled` (outcome `client_gone`, expected
  `client_timeout`).
- **Where**: `internal/proxy/relay.go`, the error handling after the relay loop.
- **What happened**: two goroutines react to the same event. The relay's write hits its 30 s
  deadline and returns `client_timeout`; at the same time `net/http` notices the broken connection
  and cancels the request context. The code checked "is the client context cancelled?" first, so
  the more precise cause was lost. The upstream was cancelled correctly either way; only the record
  was wrong, but records feed billing and abuse signals.
- **Fix**: check the specific cause (`client_timeout` from our own write) before the generic one
  (context cancelled).
- **Guard**: `TestSlowClientIsCutAndUpstreamCancelled`.

### BUG-9 · Shutdown could crash: a log line written after the request log closed · step 1.6

- **Found by**: a new stress test written to look for it (`TestRequestLogWriteAfterClose`: 8 writers
  racing `Close`, 50 rounds) — `panic: send on closed channel`.
- **Where**: `internal/telemetry/requestlog.go`.
- **What happened**: `Close` closed the queue channel; `Write` sent on it. When shutdown passes its
  drain deadline it cancels the remaining requests and returns, then the request log closes; a
  request that finishes a moment later still records its line, and sending on a closed channel
  panics in Go, so the process would crash while shutting down.
- **Fix**: `Write` holds a read lock and checks a `closed` flag; `Close` takes the write lock, sets the
  flag and closes the channel. A late line is dropped and counted; `Close` is idempotent.
- **Guard**: `TestRequestLogWriteAfterClose`, `TestShutdownUnderLoad` (300 open streams, drain 300 ms).

### BUG-10 · Shared caps used "add, then undo": false refusals and an over-limit gauge · step 1.6

- **Found by**: a new chaos test (`TestBudgetUnderChaos`: 200 clients, random sizes, chunked and
  abandoned uploads) — the body budget read 325 KB against a 256 KB limit.
- **Where**: `internal/server/body.go` (body budget) and `middleware.go` (open-request cap).
- **What happened**: `used.Add(n); if used > limit { used.Add(-n) }`. Memory never really exceeded
  the limit (the undo comes before any allocation), but between the add and the undo other goroutines
  saw the inflated value: requests that would have fit were refused with 503, and `/metrics` could
  show more than the limit. Near the open-request cap the same pattern refused requests needlessly.
- **Fix**: a compare-and-swap loop (`casAdd`): read, refuse if it would exceed, otherwise swap only if
  nobody changed the value meanwhile, else retry. The counter never passes the limit.
- **Guard**: `TestBudgetUnderChaos` (peak stays ≤ limit; 200, 413 and 503 all exercised),
  `TestCasAddNeverOvershoots` (16 goroutines × 20,000 operations with a watcher).

### BUG-11 · Streams could be cut by Cloudflare before their first token · review, step 1.6

- **Found by**: code review against the deployment (Cloudflare cuts after 100 s of silence; the
  first-content limit is 120 s; before the first event the gateway sent nothing). Also reported
  independently by the bug-hunting agent.
- **Fix**: the non-stream keep-alive (D-44) applied to streams: after 30 s without an event, status 200
  and an SSE comment (`: keep-alive`) every 20 s; clients ignore comments. A failure after that point
  is sent as an SSE error event.
- **Guard**: `TestBUG11StreamKeepAliveBeforeFirstEvent`, `...ThenUpstreamError`, `...ThenFirstContentTimeout`.

### BUG-12 · Usage on the final content event swallowed that event · review, step 1.6

- **Found by**: corner-case review (and the bug-hunting agent).
- **What**: when the client had not asked for usage, every event carrying `usage` was dropped. Some
  providers attach usage to the last content event, so its text and `finish_reason` were lost.
- **Fix**: drop only usage-only events (`choices` empty); forward the rest.
- **Guard**: `TestBUG12UsageOnFinalContentEvent`, `TestChunkChoicesCount`.

### BUG-13 · A non-stream reply to a stream request became a vague error · review, step 1.6

- **What**: an upstream answering a stream request with plain JSON (some providers do this for
  errors) produced no events, so the client got "closed early" without the upstream's reason.
- **Fix**: a 200 reply that is not `text/event-stream` is read (bounded) and reported with the
  upstream's message, sanitized.
- **Guard**: `TestBUG13NonStreamReplyToStreamRequest`.

### BUG-14 · Upstream error text reached clients unsanitized on three paths · bug-hunting agent

- **Found by**: the Sonnet bug-hunting agent (reproduction test included in its report).
- **What**: non-200 replies were sanitized, but an error event mid-stream, an error as the first event,
  and a non-stream 200 reply that is an error object went out with the upstream's text, which can
  name the upstream address or key. `sanitize` also missed a bare host without its port.
- **Fix**: every upstream error message passes through `sanitize`, which now also masks the bare host;
  a non-stream 200 error object is answered in our format.
- **Guard**: `TestBUG14UpstreamErrorTextIsSanitizedEverywhere`.

### BUG-15 · logprobs refusal could be bypassed with "true" or 1 · bug-hunting agent

- **What**: the non-stream logprobs refusal (D-44) recognised only JSON `true`; Python upstreams
  (Pydantic) coerce `"true"`, `1` and similar to true: a parser differential.
- **Fix**: anything other than `false` or `null` counts as requested.
- **Guard**: `TestBUG15LogprobsCoercedValuesRefused`, `TestLogprobsTruthyVariants`.

### Avoided in review · Unlocked map read during metric exposition · step 1.6

- **Where**: first draft of `internal/telemetry/expose.go`.
- **What**: to print histogram labels, the draft iterated the family's map without its lock while
  request goroutines could add new label sets: a map read concurrent with a write, which crashes Go
  programs.
- **Fix before any test**: each series stores its label values when created; exposition reads only
  the series list, copied under the read lock.
- **Guard**: `TestConcurrentObserve` (exposition while 8 goroutines observe) under `-race`.

### Known, accepted · Phase change racing the phase timer · step 1.6

- **Where**: `internal/proxy/stage.go`, `phaseTimer`.
- **What**: if the timer fires at the same instant the relay moves from "first content" to "idle",
  the cancel may be labelled with the previous phase's cause. The phase is an atomic, so there is no
  data race; the request is still cancelled; only the timeout message could name the neighbouring
  phase. Accepted: it requires the two to coincide within nanoseconds.

### BUG-8 · Request log could overwrite a day's compressed file after a restart · step 1.6

- **Found by**: `TestEndToEnd` (after shutdown, today's log was already `.gz`).
- **Where**: `internal/telemetry/requestlog.go`.
- **What happened**: closing the log (shutdown) compressed the current day's file. After a restart
  on the same day, a new plain file for that day was started; at the next rotation it would be
  compressed to the same `.gz` name with truncate, overwriting the morning's lines. Not a data race,
  but a lifecycle bug across restarts: exactly the kind of loss the journal rules forbid.
- **Fix**: shutdown only closes. Finished days (older than today, including files left by a restart
  or crash) are compressed when a new day starts; compression appends a new gzip member when the
  `.gz` exists, never truncates. (Superseded by BUG-44: appending after a crash's half member loses the
  rest, so a later compression now gets a file of its own.)
- **Guard**: `TestRequestLogRotatesGzipsAndPrunes` (restart on the same day appends),
  `TestGzipAppendsInsteadOfOverwriting` (now `TestGzipNeverOverwritesOrAppends`), `TestEndToEnd`.

## Concurrency test inventory

| Test | Shared state under attack | Run |
|---|---|---|
| `server.TestBudgetUnderChaos`, `TestCasAddNeverOvershoots` | body budget, open-request cap | `make race` |
| `server.TestDrain*`, `cmd/tracer.TestShutdownUnderLoad` | shutdown vs open streams, request log close | `make race` |
| `proxy.TestKeepAliveRaceStress` | keep-alive timer vs the answer arriving (300 rounds) | `make race` |
| `proxy.TestPhaseTimerRaceStress` | phase timer vs events arriving at the limit (200 streams) | `make race` |
| `proxy.TestClientCancelAlwaysCancelsUpstream`, `TestSlowClientIsCutAndUpstreamCancelled` | cancellation from two sides | `make race` |
| `telemetry.TestConcurrentObserve`, `TestConcurrentLabelCreation` | metric registry, label creation during exposition | `make race` |
| `telemetry.TestRequestLogWriteAfterClose` | request log queue vs close | `make race` |
| `cmd/tracer.TestTwoThousandStreamsNoLeaks` | everything at 2,000 concurrent streams | `make race` |

`make race` runs these packages 5 times on 1, 4 and 8 CPUs under the race detector; it is part of
`make full`.

## Review fixes without a user-visible failure (2026-11-24)

| Fix | Guard |
|---|---|
| a listener that stops serving now stops the process (`Server.Err`) instead of leaving it up and deaf | `TestListenerFailureIsReported`, `TestShutdownTwice` |
| optional fields sent as `null` mean "not set" (SDKs send nulls) | `TestNullOptionalFieldsMeanNotSet` |
| decimal token counts in usage are accepted instead of losing the record | `TestChunkCornerValues` |
| `jsonscan.Unescape` returns an error on malformed input instead of panicking | `FuzzUnescape` |
| an oversized upstream event is reported as such | `TestOversizedUpstreamEventIsNamed` |
| a byte-order mark at the start of an SSE stream is ignored (SSE standard) | `TestSSEByteOrderMarkIsIgnored` |
| socket deadlines use real time, never the injectable clock | server tests |

## Logic and tooling

| # | Step | Found by | Cause | Fix | Guard |
|---|---|---|---|---|---|
| BUG-16 | 2 stress | `make stress` chaos (2 of 63,365 requests) | any failed write to the client was recorded as `client_timeout`; a disconnect seen first by a write (EPIPE, reset) looked like a slow reader | only an expired deadline is a timeout; everything else is `ErrClientGone` | `TestBUG16DisconnectIsNotAClientTimeout` |
| BUG-17 | 3.1 study | live DeepSeek/Command Code study (early headers, role-only events) | keep-alive stopped at the first event; a role-only event followed by a long prefill left the client silent for up to 120 s, beyond Cloudflare's 100 s cut | keep-alive restarts after every event until content arrives | `TestBUG17KeepAliveAfterARoleOnlyEvent`, `TestBUG17KeepAliveRestartStress` (both fixes were reverted to check the tests fail: BUG-17 and BUG-18 tests did) |
| BUG-18 | 3.1 study | same | non-stream keep-alive stopped when the upstream's headers arrived; an upstream that sends headers at once and the answer minutes later left the client silent | keep-alive runs until the body is complete | `TestBUG18NonStreamKeepAliveUntilTheBodyIsComplete` |
| BUG-19 | 3.1 study | request log of live calls showed 277 and 882 ms "overhead" | dialling and the wait after early headers were counted as the gateway's own time | marks `up_get_conn` and `up_event`; overhead excludes the upstream; `tracer_upstream_connect_seconds` added | `TestBUG19OverheadMarksExcludeTheUpstream`, `TestFullRequestLineAndMetrics` |
| BUG-20 | 3.1 study | `TestLiveStreamsCutAtEveryByte` on its first run | a JSON string cut at the end of the stream: the scanner returned positions together with an error and the classifier sliced with them before looking at the error: **panic** (slice bounds); related: facts of half an event were recorded | `Str` returns an empty range on error; `ClassifyChunk` returns no facts on error | `TestBUG20EveryPrefixIsAnErrorWithoutFacts`, `FuzzClassifyChunk` |
| BUG-21 | 3.1f, before commit | `TestUsersDuringReloadsAndFailures` (a user race), and the exhaustive sequence test | a nil error meant both "answered" and "this place said later", so after a rate limit the client got an empty 200 and no other place was tried | the loop decides on "may another place be tried", not on the error | `TestEveryFailureSequence` (all 8³ sequences), the same user-race test |
| BUG-22 | release run, 3.1h | `make release` on 1 CPU: a pooled connection the upstream had just closed gave a 502 | one dead connection was classified as overload and rested the whole channel for 30 s, with one channel an outage for everybody | overload with no named time rests a place only after three failures in a row; a failed probe rests at once | `TestBUG22ItTakesSeveralFailuresInARow` |
| BUG-23 | 3.1 review | reading `capacity` while writing its walk-through; then a test | failures were counted per request: 50 requests that met an empty account together climbed the money ladder from 30 minutes to 7 days | a failure counts only if its request was sent after the last counted one was known (`streak`) | `TestBUG23ABurstOfFailuresCountsOnce`, `TestEveryInterleaving` |
| BUG-24 | 3.1 review | same | a request sent with the old key (or holding the old table) rested the channel after a reload had brought a new key: 10 minutes | state belongs to the configuration object, not to the channel's name; `Clear` deleted (a first fix with an epoch counter did not cover requests that reserve after the reload) | `TestBUG24AnOldTableSaysNothingAboutTheNewKey` |
| BUG-25 | 3.1 review | same | a 402 or 429 that arrived after our keep-alive had begun was classified *cut*: nothing rested, the named reset time was lost | `Started` forbids a retry; the meaning comes from what the provider said | `TestClassify` (three cases) |
| BUG-26 | 3.1 review | same, then e2e: 503 while the probe streamed | after a rest everybody waited for the *end* of the probe's answer (minutes) | the first content ends the rest (`Lease.Answered`) | `TestE2EBUG26…`, `TestBUG26AnAnsweringProbeOpensThePlace` |
| BUG-28 | owner's review of open errors | written down as open on 2026-11-25 (concurrency.md §1 audit); test first | answers that broke after they began never rested anything: a provider that cuts every answer stayed open | broken answers count in a row of their own that only a **whole** answer ends; 3 in a row over 5 s rest the model | `TestBUG28AnswersThatBreakRestThePlace` (failed: open after 100), `TestBUG28OnlyAWholeAnswerEndsARowOfBrokenOnes`, two mutations |
| BUG-29 | same | same | a provider that answers nothing was rested only after three timeouts one after another (45 s) | one request that itself waited 5 s with no sign of life from the place to anybody since it was sent rests it: the wait *is* the time without a sign of life | `TestBUG29OneTimeoutWithoutASignOfLifeRests` (failed), `TestBUG29ALongSilenceIsEnough`, two mutations |
| BUG-30 | same (OPT-6) | same | with one channel a guessed rest of 30–36 s refused everybody long after the provider was well | when no other place is feasible a guessed rest is 5–6 s | `TestBUG30AloneAPlaceIsTriedSooner` (failed: 30 s), `TestRestUntil` |
| BUG-31 | same (D-24, P4-8) | same | Command Code thought by default although D-24 says off | profile rule `reasoning_effort` default `off` | `TestCommandCodeRequests` (failed: nothing added) |
| BUG-32 | `make release` fuzz 60 s | `FuzzKeys` | test bug: `null` decodes into a map without an error; the scanner rightly wants an object | the test skips a nil map; input kept in the corpus | the corpus entry |
| BUG-33 | known flake | `TestTwoThousandStreamsNoLeaks` on a busy machine | the 2,000 streams did not overlap when the machine was slow (peak 1,542) | the fake upstream holds every stream after its first event until all are open | the same test |
| BUG-34 | system review for scaling out (2026-11-26) | reading `requestlog.go` with "what if two processes share this?"; test first | two processes on one log directory (a rolling restart) broke lines (a 64 KB buffer split them over two writes) and lost lines (the first to see midnight compressed and removed the day the other still wrote) | whole lines per write; a day is compressed two days later; a file is claimed by an atomic rename before compression | `TestBUG34TwoProcessesNeverBreakALine` (failed: a broken line), `TestBUG34ADayIsCompressedOnlyWhenNobodyWritesIt` (failed: 2 of 4 lines) |
| BUG-35 | v1.1, before commit | the first run of the store tests | two faults in migrations: a statement with parameters held two commands (PostgreSQL refuses that with the extended protocol), and eight processes starting at once collided on `CREATE TABLE IF NOT EXISTS` (it is not safe between sessions) | one command per statement; the version table is created under the advisory lock | `TestMigrateUpDownUp`, `TestManyProcessesMigrateAtOnce` |
| BUG-36 | owner's review of v2a-1 | "what if the machine never comes back?" | only a later boot of the same instance name released a lease; a machine gone for good froze its share of the balance forever | a heartbeat (`instances`, every 10 s; a grant beats too, so no lease exists without a recent beat); any process gives back the leases of processes silent for 1 minute, never its own; a process whose last successful beat is older than 30 s must stop charging from its leases (rule for budget, v2a-2), so one only cut off never spends money already given back | `TestBUG36ADeadMachinesLeaseComesBack` (failed: 300 held), `TestBUG36LiveProcessesKeepTheirLeases` |
| BUG-37 | owner's review of v2a-1 | "one machine holds money, another says not enough"; test first | an idle lease kept money another process needed; a share of ÷ 4 and an idle timeout only make it rarer | a grant that fails marks the account wanted (same statement) and reports what others hold, so the answer is "wait a second", not 402; holders give back their unused part in their once-a-second work | `TestBUG37MoneyInAnIdleLeaseReachesTheProcessThatNeedsIt` (failed: 0 after one second), `TestBUG37NothingWantedNothingGivenBack` |
| BUG-38 | review by a second agent (2026-11-26) | reading the code with concrete orders of events | (1) a process with the same instance name freed the leases of one still alive; (2) a beat re-created a dead process's row, so it could spend money already given back; (5) money statements locked accounts and leases in different orders: a deadlock (our own test hit it once); (6) a log claim of another process could be taken over; (7) the schema let a charge add money; (8) a retried credit counted twice; plus the key format in three places and the import rules of the old plan | (1) only silence releases (one rule, `ReleaseEarlierBoots` deleted); (2) a beat only updates and says whether the process still holds anything; (5) every money statement locks its accounts first, in id order; (6) claims are never taken over; (7) a CHECK on the amount's sign; (8) a credit may carry an id; the key format lives in `auth` only; the import table is D-58's | `TestAKilledProcessIsReleasedAndANamesakeIsNot`, `TestABeatDoesNotReviveADeadProcess`, `TestMixedMoneyStatementsNeverDeadlock` (10 runs), `TestACreditRetriedCountsOnceAndAChargeNeverAddsMoney`, `TestGenerateMakesKeysThatWhoAccepts` |
| BUG-39 | review of what v1 still lacks | test first | a key's models and granted channels were stored but not enforced: a key for one model could use every model, a key without a grant could use a plan channel | `dispatch` refuses a model the key does not have, or one with no channel the key may use, exactly like a model that does not exist (404); a plan channel is "not granted" for other keys | `TestBUG39AKeyIsLimitedToItsModelsAndChannels` (failed: a key for another model was served) |
| BUG-40 | same | test first | `/v1/models` answered without a key while keys were on, and listed every model | the key is checked there too; the list is the key's models with a channel it may use | `TestBUG40ModelsNeedAKeyAndShowTheKeysModels` (failed: 200 without a key) |
| BUG-41 | suspected in the BUG-28 review, confirmed by a test | test first | a reload that changed only a channel's model mapping kept its state, so a rest about the old upstream model held back the new one (question 3, like BUG-24) | a changed mapping starts clean, like a changed address, key or profile | `TestBUG41ANewMappingStartsClean` (failed: still resting) |
| BUG-42 | `LIVE=1 make live` (2026-11-26) | `TestLive` (`temperature: 99` against Command Code) | Command Code embeds its upstream provider's JSON error string inside `error.message`; `statusError` forwarded the escaped JSON verbatim | `extractErrorMessage` unwraps nested `{"error":{"message":...}}` JSON strings (up to 2 inner layers) in `statusError` and `notStreamError` | `TestBUG42StatusErrorUnwrapsNestedJSONError` (failed first) + `LIVE=1 make live` |
| BUG-43 | Colab `release` fuzz 60 s (`lgw-rel`, 2026-11-26) | `FuzzParseChat` (`"streAm":true`) | test bug: `encoding/json.Unmarshal` into a struct matches keys case-insensitively (`"streAm"` matched `Stream`), whereas RFC 8259 and `ParseChat` are case-sensitive | decode into `map[string]json.RawMessage` and check exact keys; failing input kept in corpus | `testdata/fuzz/FuzzParseChat/7dc224a0e55f4fb0` |
| BUG-44 | review of R13 (2026-11-26) | experiment: half a gzip member followed by a whole one reads 163,849 of 340,000 bytes, then `flate: corrupt input` | R13 re-compresses a stale claim by appending to the day's `.gz`; a crash during an earlier compression leaves half a member there, and a reader stops at it, so the whole copy is lost (before R13 the claim simply stayed, readable) | `gzipFile` writes a part file and links it into place only when whole; a link never replaces, so an existing `.gz` is never touched; a later compression of the day gets `requests-DAY-<id>.jsonl.gz`; stray parts are pruned with their day | `TestACompressionNeverAppendsAfterAHalfMember` (failed first), `TestGzipNeverOverwritesOrAppends` |
| BUG-45 | review of R3 (2026-11-26) | `tracerctl account credit 1 500 top up -id X` | Go's flag parser stops at the first word, so a flag after the note was taken as note words: the given id was dropped and a random one sent, defeating R3; `key add 1 -models a NAME` dropped the name | one `parse` helper reads flags wherever they are; `key add` refuses a second name | two cases in `TestCommands`, `TestBUG45KeyAddRefusesTwoNames` (failed first) |
| BUG-46 | review of R6 (2026-11-26) | a request that read the table before a reload tries the old mapping after it | places were named by the public model; R6 reset a model's place and then switched tables, so a request on the old table could create the place again and its refusal rested the new mapping (the BUG-41 family) | places are named by the **upstream** model: a new mapping is a new place, no reset needed (`ResetModel` and the reset code removed) | `TestBUG46ARefusalOfTheOldMappingDoesNotRestTheNew` (failed first), mutation "places named by the public model" |
| BUG-47 | review agent of the first budget code (2026-11-26) | a request arriving while the loop gives an idle lease back | the wallet was forgotten only after `GiveBack` returned, so a request in between reserved against the lease being returned | the wallet is forgotten (gone, lease 0) under its lock before the statement | `TestBUG47NoSpendingDuringTheIdleGiveBack` (failed first) |
| BUG-48 | same | a request during a partial give-back to another process | `spare` was computed, then the lock released during `GiveBackPart`: a request spent part of it, and `lease = left` made available negative | the spare leaves the lease under the lock before the statement | `TestBUG48NoSpendingDuringAPartialGiveBack` (failed first) |
| BUG-49 | same | lease 300, reserved 100, free 400, a request of 500 | the grant asked for the whole worst case with min = worst case, ignoring the 200 in the wallet: refused, 402 with enough money | the grant asks for what is missing (at least a block) and takes whatever is free (min 1); a waiter hears 402 only when a grant found nothing free | `TestBUG49AGrantAsksOnlyForWhatIsMissing` (failed first) |
| BUG-50 | same | Redis applies an acquire but the reply times out | the fallback counted the slot here and never released the ghost in Redis (up to 30 minutes for a stream) | a failed acquire also queues a release by id (idempotent) | `TestBUG50ALostAcquireIsReleased` (failed first) |
| BUG-51 | same | many tpm refunds from the shared bucket | refunds piled up in the local `have` without bound and were spent on top of the shared bucket | at most a block stays here | `TestBUG51RefundsKeepAtMostABlock` (failed first) |
| BUG-52 | same | a waiter whose context ends before the loop asked | its worst case stayed in the wallet's need and inflated the next grant | a waiter that gives up takes its need back | `TestBUG52AWaiterThatGivesUpTakesItsNeedBack` (failed first) |
| BUG-53 | same | the only holder of an account is refused a top-up | the grant marked the account wanted, so the holder gave its own spare back each second and asked again | wanted only when another process holds a lease of it | `TestBUG53NobodyElseHoldsItNothingIsWanted` (failed first) |
| BUG-54 | same | `max_tokens` 100000 with a price whose `max_output` is 8192, or no `max_tokens` | the worst case assumed the cap but the request went upstream without it: unbounded debt per request | the ticket names the cap, the stage puts it on the request (`Chat.CapTokens`), the translation adds or lowers `max_tokens` | `TestTheBudgetsCapReachesTheUpstream` (failed first), `TestBUG54TheTicketNamesTheCap` |
| BUG-55 | `TestMoneyForAHundred` (budget, 2026-11-26) | 500 requests at once, money for 100: only 34 admitted | requests waiting together each asked for their own worst case; one grant served a few and the rest were told 402 with money left | waiting needs are added into one grant; a request keeps waiting while grants still bring money | `TestMoneyForAHundred` (failed first), `TestOneGrantServesEveryWaiter`, mutation "waiting needs are not added" |
| BUG-56 | `TestSharedLimitAcrossGateways` (2026-11-26) | 310 Redis calls for 100 admitted requests | after Redis said a key's bucket was empty, every refused request asked again | the limiter remembers "empty until" the time Redis named | `TestSharedLimitAcrossGateways` (failed first) |
| BUG-57 | second review agent (2026-11-26) | a profile rule on `max_tokens` (clamp, set) and a capped request | the cap's edit and the rule's edit hit the same bytes: a panic in `Build`, a 500; rules never saw an added `max_tokens` (a default added a second one, a rename did nothing) | the cap passes through the member's rules (clamp/set lower it, rename renames, drop drops, default does nothing) and is written once | `TestBUG57TheCapGoesThroughTheRules` (panicked first) |
| BUG-58 | same | `max_tokens` and `max_completion_tokens` both sent (equal values are allowed) | only one was capped; the other let the upstream write past the reservation | every token field sent gets the cap | `TestBUG58BothTokenFieldsAreCapped` |
| BUG-59 | same | a Redis that accepts and never answers | go-redis ignores a call's deadline for socket reads unless told: a request waited 3 s (holding the key's limiter) instead of 50 ms | `ContextTimeoutEnabled` | `TestBUG59And62ARedisThatDoesNotAnswer` (5 s first) |
| BUG-60 | same | an unpriced model with a tpm limit, large answers, Redis on | a debt beyond the limit asked Redis for more than a bucket can hold: the key was refused forever | a debt beyond one window is forgiven | `TestBUG60ADebtBeyondTheLimitIsForgiven` (failed first) |
| BUG-61 | same | a stream whose attempts each take up to 30 min | a slot lived one deadline, a request up to three | slot ttl = attempts × deadline + 1 min (`dispatch.MaxAttempts`) | `TestBUG61ASlotOutlivesEveryAttempt` (failed first) |
| BUG-62 | same | Redis down when the gateway starts | the start failed, although Redis is optional and handled as an outage later | unreachable at start is a warning; limits count per gateway until it answers | `TestBUG59And62…`, `TestOpenFailures` (failed first) |
| BUG-63 | same (suspected) | a request open past the drain deadline | its settle could come after the last flush | not reproduced (the server cancels and waits for handlers); hardened: the budget stops only after open requests reach 0, at most 10 s more | `TestBUG63ARequestCutByTheDrainIsChargedWithTheDatabase` (passes before and after) |
| BUG-64 | same | an idle give-back whose statement failed | the wallet was already forgotten: the lease stayed held until exit, not given back even at shutdown | a beat gives back leases of accounts it has no wallet for | `TestBUG64AnOrphanLeaseIsGivenBack` (failed first) |
| BUG-65 | same | `make release` | the outage tests needed `TRACER_DOCKER=1`, set by nothing; Redis tests skipped without a line | set in the release step; a "redis skipped" line | release summary |
| BUG-66 | same | the Redis outage test | "Redis used again" was checked with answers the fallback also gives | the fallback counter must stop rising after the restart | `TestRedisStoppedUnderLoadWithTheDatabase` |
| BUG-67 | same | start-up failing after the budget loop began (a busy port) | the loop was never stopped | `stopBudget` is deferred (twice is harmless) | `TestBUG67AFailedStartStopsTheBudgetWithTheDatabase` (failed first) |
| BUG-68 | `TestEveryInterleavingOfMoney` (budget, 2026-11-26), history: a waiter, grant takes effect, its reply is lost, shutdown | a grant whose reply is lost (a timeout) and a graceful shutdown before the next beat | shutdown gave back only what memory held (0), so PostgreSQL kept the lease until another process declared this one dead (R-c broken: memory decided) | shutdown asks PostgreSQL for its leases (Beat) and gives back each, plus every wallet with a lease when that fails | `TestEveryInterleavingOfMoney`; mutation "shutdown gives back what memory holds" |
| BUG-69 | money stress test (`TestStressDMoney`, 2026-11-26): 27,000 refusals in 20 s, budget stage 430 µs mean | a client hammering an account without money | the loop asked PostgreSQL for a grant for every refused request (200 refusals, 200 grants): load on the database grows with the refusals | a grant that finds nothing free marks the wallet for a second: requests that do not fit get the same answer without a statement (402, or 503 retry when another process holds money; the money stress test also showed two gateways passing 1 µ$ of dust back and forth with a grant per request); a credit shows within the second | `TestBUG69AnEmptyAccountAsksPostgreSQLAtMostOnceASecond`; mutation |
| test bug | Colab 5 `release` `stores` (`37a9235`, 2026-11-26) | `TestMoneySharedByTwoGatewaysWithTheDatabase`: `answered 100, refused 200, balance 1 (held 1)` | `paid()` used `call()`, which closed `resp.Body` right after 200 headers without reading the stream; under `-race` load, 1 of 100 requests disconnected after 1 content event and settled from the D-43 low estimate (cost 1 instead of 2; all 3 equations held) | `paid()` reads the full body via `callWhole()` (except `TestBUG63`'s gated probe, which uses `call()`); `TestPostgresStoppedUnderLoadWithTheDatabase`'s warmup also uses `callWhole()` | `TestMoneySharedByTwoGatewaysWithTheDatabase`, `TestPostgresStoppedUnderLoadWithTheDatabase` |
| test bug | Colab 1 and the local release | `failover` at 1.101 against 1.1 | the pass mark contradicted the rule: a channel rests after failures over 5 s, so about 5–6 s of double sends at 200/s in 60 s is designed: 1 + 6 × 200 ÷ 12,000 ≈ 1.10 | mark 1.12, derived from the rule | `experiments/failover.json` |
| BUG-27 | experiment `flaky` | 0 of 16,885 requests answered in front of a provider that answers 80%: it was closed for 30 s again and again | overload rests counted overlapping failures as "in a row"; and a count alone fires in proportion to traffic, with failures known before successes | in a row **and** over at least 5 s without a sign of life | `TestBUG27…` (two), `TestE2EBUG27AFlakyProviderIsNotClosed`, experiment `flaky` with a pass mark |
| BUG-3 | 1.6 plan | design review | the 15 s response-header timeout would kill every non-stream answer longer than 15 s (vLLM sends non-stream headers only when generation ends) | header timer applies to streams only | `TestHeaderTimeoutOnlyForStreams` |
| BUG-4 | 1.3 | `TestParseChatRejects` | a truncated body (`{"model":`) was reported as "model must be a string" (a type error) instead of invalid JSON | scanner distinguishes "no value" from "wrong type" (`mismatch`) | same test |
| BUG-5 | 1.3 | fuzzing (`FuzzKeys`) | not a scanner bug: `encoding/json` rewrites invalid UTF-8 in keys to U+FFFD, the scanner keeps bytes; such a key can never equal an ASCII field name | documented; UTF-8 validity left to the upstream | corpus entry in `testdata/fuzz` |
| BUG-6 | 1.3 docs | corpus run | a Makefile edit replaced the `it:` inside `unit:`; `make` failed and an output filter hid it (commit fc48411 was not green) | Makefile restored; checks now use the exit code | `make test` exit code, `TestMakefileParses` (dry run of every target) |
| BUG-7 | 1.5 | server tests | test helper read the body after `Finish` released it; a blocking stage made a synchronous test request hang | test fixes only | the server tests |

## Why there were so many, and what changes (2026-11-25)

Twenty-two defects (BUG-21 and 22 were added later), grouped by the *reason the earlier tests could not see them*:

| Reason | Defects | What now prevents the next one |
|---|---|---|
| tests used one friendly upstream (the mock copies vLLM) | 11, 12, 13, 17, 18, 19 | recorded bodies of real providers (`live_test.go`); step 3.1e makes every live habit a mock fault |
| timing nobody scheduled | 1, 2, 9, 10, 16, 22 | race repetitions on 1/4/8 CPUs, stress under the race detector, "never above, not even for an instant" assertions |
| a classifier not fuzzed although its scanner was | 4, 20 | a fuzz target per *caller* of untrusted bytes, not only per parser; every-prefix tests |
| one error or value standing for several causes | 2, 3, 14, 16, 21 | causes named at the point they happen; static rule: `client_timeout` is decided in one place |
| a path added later without the rule of the others | 14, 15, 18 | one function per rule (sanitize, clientWriteError, keep-alive) and a static check that nobody bypasses it |
| tooling that hid a failure | 6, 7, 8 | exit codes, dry run of every make target |

BUG-5 was not a defect of ours. Two habits that found most: cut or split the input at **every** position, and run the real thing.

Also found, not a gateway defect: in a 4 GB container the race run of `cmd/tracer` was killed. That test keeps 2,000
streams with the client, the gateway and the upstream in one instrumented process. Measured (macOS, race build): peak memory footprint 2.6 GB for one repetition and 3.6 GB for three in one process, so it
grows with repetitions. The rerun with 7 GB was killed too, and on the slow container the 2,000 streams did not overlap (peaks 1,613 and 1,724), so that test's
capacity assertion failed. Without -race the same loop is flat (344, 356, 360 MB for 1, 3, 8 repetitions, macOS): the growth is the race
detector's bookkeeping, not a gateway leak. That the kill was out-of-memory is likely but not confirmed. Next: one process per repetition for this package.

Earlier wrong conclusion, corrected: "Command Code ignores thinking off" was our wrong parameter (step-3.1 brief §1.1).

## BUG-23 to BUG-27: wrong meaning, correct memory

No data race in any of them. The definition of "correct" that they led to, and the audit with it: [walkthroughs/concurrency.md](walkthroughs/concurrency.md) §1. Three lessons about the *tests*:
fake providers answered instantly, so a probe never lasted (26) and failures were never faster than successes (27); tests ended one request before the next began, so nothing was ever out together (23, 27);
a chaos test checked what must not be left over, not what must be believed (23, 24).

Also found by the same experiment: the report read a missing target as zero, so "good" was 0% (`TestOneTargetGivenKeepsTheDefaultOfTheOther`).
The flake of `TestTwoThousandStreamsNoLeaks` is fixed (BUG-33).

## Do the tests catch what they claim? (mutations, 2026-11-25)

Since 2026-11-25 `scripts/mutate.sh` does this for `capacity` in every release: fourteen damages since BUG-28/29 (four new), all caught.

| Deliberate damage | Caught by |
|---|---|
| probe taken by check-then-act instead of compare-and-swap (no data race, a user race) | `TestOneProbeAtTheResetInstant`, `TestChaosLeavesNothing` |
| a plain counter instead of an atomic (a data race) | the race detector, in the same tests |
| lease not given back on a panic | `TestPanicGivesTheLeaseBack` |
| keep-alive fixes BUG-17, BUG-18 reverted | their own tests |

## BUG-28 to BUG-33: the open errors, fixed by one process (2026-11-26)

Each followed the seven steps of walkthroughs/testing.md §3: a test written first and seen to fail on the old code, the root cause named with the five questions, the fix, the test green, then more tests and a mutation for the rule.
BUG-28 and BUG-29 are questions 2 and 5 again: a beginning answer is a sign of life, not of a whole answer; a timeout is itself a measured time without a sign of life, so counting three of them in a row was counting traffic.

## Suspected, not changed (found while reading for BUG-28..33)

| Where | What | Why it may be wrong | Next |
|---|---|---|---|
| `dispatch.attempt`, kind `client` | a 400 from a probe ends the rest and resets the ladder | a provider may judge the request before it checks the limit; "it judged the request" is not "it has capacity" (question 4, one value for two questions) | check the order at Command Code from a real limit answer; then decide |

## Fixed: second independent review of 2505b56..76afb14 (2026-11-26), R1–R13

All 13 findings fixed (one commit each, `5babe13`..`c771cc4`), each with a test that failed first (D-56). `scripts/mutate.sh` 14/14 caught; `make check` all ok on `c771cc4`. C = confirmed in code, S = suspected.

| # | Where | Defect | Fix |
|---|---|---|---|
| R1 (C) | `store/money.go` Grant, CTE `b` | a grant re-creates a dead process's `instances` row, so its next beat says "alive" and it spends a block already given back (BUG-38's revival, through Grant instead of Beat) | **Fixed**: Grant returns `fresh` (`RETURNING xmax = 0`); the caller drops all local blocks then. Guard: `TestR1AGrantAfterDeathSaysFresh` (failed first) |
| R2 (C) | `ReleaseDead` | the accounts to lock and the instances to delete are chosen in two statements at two times: an instance crossing the threshold in between is released without the ordered lock (deadlock possible) | **Fixed**: one choice (`chooseDead`) gives the processes and their accounts; `release` deletes only those still silent, under those locks. Guard: `TestR2OnlyTheProcessesChosenWithTheLocksAreReleased` (failed first) |
| R3 (C) | `cmd/tracerctl` `account credit` | never sends an id, so a retry after a client timeout credits twice | **Fixed**: generates a random id (or takes `-id`), prints `credit id: <id>` to stderr before the call, and sends it in the body. Guard: `TestR3AccountCreditSendsID` (failed first) |
| R4 (C) | `Credit` | an id reused for another account or amount answers success and changes nothing; a Scan error ignored | **Fixed**: checks Scan errors; on conflict compares existing `account_id` and `amount`, returning `ErrConflict` if they differ. Guard: `TestR4ReusedCreditIDForAnotherAccountOrAmountConflicts` (failed first) |
| R5 (C) | `dispatch` `alone` | computed from the table as it was before the attempts: after A fails and rests, B's failure still counts as "not alone", so both rest 30 s (BUG-30 defeated with two failing places) | **Fixed**: mark a row infeasible after a failed attempt, a nil Reserve or a Translate error. Guard: `TestR5TheLastPlaceStandingIsAlone` (failed first) |
| R6 (C) | `dispatch.Load` (BUG-41) | any mapping change resets the whole channel, losing a money or auth rest and the ladder | **Fixed**: `capacity.Channel.ResetModel` resets only models whose mapping changed (after validation succeeds), keeping channel-wide rests and unchanged models. Guard: `TestR6MappingChangeKeepsChannelAndOtherModels` (failed first). Window found later, fixed by naming places by the upstream model (BUG-46) |
| R7 (S) | `capacity` silent rule (BUG-29) | with one request at a time, a slow but legitimate first token (> 5 s) followed by a 529 rests at once: one-failure rests again | **Fixed**: split `Rest.Silent` (`overloadSilent = 12 s`, below 15 s header timeout, well above normal TTFT) from `Rest.Over` (5 s); mutation updated. Guard: `TestR7SlowSingleFailureDoesNotRest` (failed first) |
| R8 (C) | `GiveBackPart`, `Grant` | a negative amount raises the lease and `held` without checking money; `want < min` grants less than min | **Fixed**: reject `amount <= 0` in `GiveBackPart` and `min <= 0 \|\| want < min` in `Grant` before touching the database. Guard: `TestR8RejectsBadGrantAndGiveBackAmounts` (failed first) |
| R9 (C) | `Grant` on a frozen account | reports money elsewhere, so the caller waits instead of refusing | **Fixed**: `elsewhere = 0` when the account is frozen (or missing). Guard: `TestR9FrozenAccountReportsNoMoneyElsewhere` (failed first) |
| R10 (C) | `config/validate.go` | `key_reload` not checked: negative or tiny values fail start-up or make every reload fail | **Fixed**: added `key_reload` to positive timeouts and enforced a minimum of 1 s (`keys_test.go` updated to 1 s). Guard: `TestInvalidConfigs/negative_key_reload` & `tiny_key_reload` (failed first) |
| R11 (C) | `dispatch` decision record | a not-granted row is logged feasible | **Fixed**: logs `rows[i].Feasible`. Guard: `TestR11NotGrantedRowIsLoggedInfeasible` (failed first) |
| R12 (C) | static rules | slip past with odd whitespace, SQL in package consts, an empty `locked` call before the SQL, raw strings with `sk-` | **Fixed**: unquote string literals (catching raw `sk-`), normalise SQL whitespace, resolve const/var SQL identifiers, and require money SQL inside the closure passed to `locked`/`audited`. Guard: `TestR12StaticRulesCatchEvasions` (failed first) |
| R13 (C) | `telemetry/requestlog.go` | write errors ignored, lines counted when buffered; a crash's claim is never compressed | **Fixed**: count written lines only after `f.Write` succeeds, count write errors in `tracer_request_log_write_errors_total`; reclaim and compress `.jsonl.claim.*` files older than 24 h. Guards: `TestR13StaleClaimIsCompressedAndFreshClaimIsLeftAlone`, `TestR13WriteErrorsAreCountedAndNotMarkedWritten` (failed first) |
| note | the lease protocol | no production caller until `budget`: its contracts (R1, R8) are promises; `elsewhere` and `wanted_at` could wait | keep, but write `budget` against these findings |


## Bug hunt on branch bug-hunt (2026-11-26), BUG-80 upward

Each row followed D-56 (walkthroughs/testing.md §3): the test failed on the old code first.

| # | Found by | Trigger | What happened | Fix | Guard |
|---|---|---|---|---|---|
| BUG-80 | bug hunt, reading `config.Decode` | a config file ending in a stray `}` or `]` (`{...}}`) | `Decode` promised to reject trailing data but asked `json.Decoder.More`, which answers "another item in this array or object?" and is false before `}` or `]`: the stray bracket was accepted | after the object only the end of input may follow (`dec.Token()` must return `io.EOF`) | `TestInvalidConfigs/trailing_brace`, `/trailing_bracket` (failed first) |
| BUG-81 | bug hunt, reading `provider.applyToCap` | a channel profile with `{"member":"max_tokens","clamp":[16,4096]}` and a priced model whose `max_output` (the cap) is 10 | the cap went through the clamp in both directions, so its lower bound raised `max_tokens` to 16: the upstream could write more than the worst case the budget reserved (the BUG-54 bound broken); the comment said a clamp "can only lower it" | a clamp on a capped member applies only its upper bound (`set` already took the minimum); a provider that wants more refuses the request, which is the safe side | `TestBUG81AClampNeverRaisesTheCap` (failed first) |
| BUG-82 | bug hunt, reading `budget.pruneLimiters` against `Ticket.Settle` | a key with a tpm limit, one stream longer than 10 minutes (deadline 30 min × 3 attempts) that writes more than it reserved (an unpriced model without `max_tokens` reserves only the input) | the loop forgets limiters unused for 10 minutes, but the ticket kept a pointer to its limiter: the settle booked the debt into the forgotten one and the key's next request met a fresh, full limiter (with Redis, the debt was never taken from the shared bucket): the key's tokens per minute were exceeded | the settle looks the limiter up again by its name (which carries the limit), so a pruned one is re-created and holds the debt; one line in `Settle`, nothing restructured | `TestBUG82ADebtSettledAfterThePruneStillCounts`, `TestBUG82ASharedDebtSettledAfterThePruneIsTakenFromTheSharedBucket` (both failed first) |
| BUG-83 | bug hunt, reading `budget.Take` | a key with a tpm limit asks for a model without a price with `"max_tokens": 9223372036854775807` (the parser accepts any positive int64) | the need `input + max_tokens` wrapped to a negative number: the "more than the key's tokens per minute, lower max_tokens" refusal passed, and taking a negative amount filled the bucket (local) or the block (`have`, with Redis) instead of emptying it, so the key's requests went unlimited until the settle | the need saturates at the int64 maximum (one line in `Take`); such a request is refused with 400 as the rule says | `TestBUG83AHugeMaxTokensDoesNotOverflowTheNeed` (failed first; local and shared) |
| BUG-84 | bug hunt, a comment in `budget.cost` ("prices are at most 1e10 … checked by the store") | `POST /admin/prices` with an input, cached or output price above 1e10 micro-dollars per million tokens (an owner's typo) | nothing checked the bound the cost arithmetic relies on: price × up to 10 million tokens could overflow int64 to a negative cost; a negative charge breaks the `entries` CHECK (a charge is ≤ 0), so the whole flush batch would fail on every retry and no charge would reach PostgreSQL | `store.AddPrice` (the only writer of prices) refuses a price above `MaxPrice` = 1e10 with `ErrRefused` (400); a database CHECK would need a migration, left as a possible hardening | `TestBUG84APriceAboveTheBoundIsRefused` (failed first: 201), `TestBUG84TheWorstCostAtThePriceBoundDoesNotOverflow` |

Found by `TestUsersRaceMoney` (2026-11-26), **not changed** (safe side; `budget/sync.go` is being changed on another branch): after a flush whose reply was lost (PostgreSQL applied the charges), a beat or a grant before the next answered flush sets `lease` to PostgreSQL's lease, which already paid those charges, while they are still in `pending`: `available = lease − reserved − pending` subtracts them twice. Available is understated by that amount (requests may wait or hear 402/503 with money left) until the next answered flush corrects `pending`; never an overspend. Confirmed by experiment: with lost flush replies turned off the race's watcher saw no negative available in 6 runs, with them on in 2 of 4. The race test allows exactly that understatement (`flaky.unacked`) and flags anything beyond it. Possible fix: a beat or grant does not take the lease of an account while charges of a failed flush wait to be retried.

Suspected and not confirmed: on a listener failure (`srv.Err()` in `cmd/tracer` `run`), `stopBudget` runs right after `srv.Shutdown()` without the BUG-63 wait for open requests. After `Shutdown` falls back to `Close`, every blocking point of a handler (body read, client write, upstream call) unblocks at once, so the window between `Close` returning and the last settle is microseconds; making `Serve` fail needs a production seam (`server.Start` calls `net.Listen` itself). No reliable failing test, so nothing was changed.
