# State machines lens

Date: 2026-12-06. Lens: `state-machines` version 1. Product kind: daemon
(HTTP MCP server with background workers). The lens applies.

Mode: analysis only. No product code changed. Bullseye was not written;
the targets below are for the master thread to file. Every number is
**by reading** source, tests, or `git log`, not from a build, a test
run, or the live daemon. The dispatch forbade those because the machine
was at very high load. There is no runtime baseline and no run-to-run
spread.

## Baseline

Method: read the state-bearing types, the assignments that write them,
the tests that name the resulting states, and `git log --oneline` for
the packages. Commands were `rg` and `git log` only.

Standing gate the ratchet would join: `make test`, which is
`go test -tags sqlite_fts5 ./...` ([Makefile](../../Makefile) lines
53–57). `make bullseye` runs that same test after fmt, vet, and build
(lines 18–33).

## Lifecycles

| Lifecycle | Where state lives | Shape today |
|---|---|---|
| Boot phase | [internal/boot/status.go](../../internal/boot/status.go) lines 16–47 | 8-value `Phase` plus an orthogonal `Upgrade` string. `Set` (lines 57–67) accepts any phase after any phase. |
| Startup capabilities | [internal/store/startup.go](../../internal/store/startup.go) lines 99–155 | One `capState` per capability. First `resolve` wins. |
| Nightly backup worker | [internal/backup/worker.go](../../internal/backup/worker.go) lines 43–72, 177–209 | A five-step plan in the comment at lines 141–154. Memory: `lastSuccess`, `owedSince`. |
| Backup attempt record | [internal/backup/status.go](../../internal/backup/status.go) lines 25–61 | Four independent bools plus two carried-forward timestamps. |
| Destination answering | [internal/backup/answer.go](../../internal/backup/answer.go) lines 80–106 | Per-directory pending call. Two states, one mutex. |
| Snapshot in progress | [internal/backup/status.go](../../internal/backup/status.go) lines 158–183 | `runNow` nil or one `Running`. |
| Replica copy | [internal/backup/replicate.go](../../internal/backup/replicate.go) lines 86–94, 289 | Progress file of chunk hashes. Resumes after the last verified chunk. |
| Compression backfill | [internal/store/compress.go](../../internal/store/compress.go) lines 443–472 and 920–966 | Untyped phase string, plus per-family `active` map, `started`, `forceDisabled`, leftover. |
| Compaction watcher | [internal/compact/watcher.go](../../internal/compact/watcher.go) lines 160–184, 518–539 | Owed-session query (reconciler-shaped) plus `inFlightSession`, `globalCooldownUntil`, a breaker, and a durable quarantine. 7 `tickOutcome` values. |
| Circuit breaker | [internal/breaker/breaker.go](../../internal/breaker/breaker.go) lines 29–36, 65–131 | 3-value `State`. Transitions live in `Allow` and `Record`, not a table. Shared by compaction, plugin launch, and OCR. |
| Budget throttle | [internal/throttle/throttle.go](../../internal/throttle/throttle.go) lines 96–155, 261 | 3-value `Level`. One `set` writer. |
| Plugin instance | [internal/plugin/manager.go](../../internal/plugin/manager.go) lines 34–70 | 5-value `State` plus `BaseURL`, `Err`, `launch`, `inproc`. |
| Plugin launch supervisor | [internal/plugin/launch.go](../../internal/plugin/launch.go) lines 109–265 | Restart loop: spawn, handshake, attach, wait, backoff, breaker. |
| Menu-bar shim | [threads_shim.go](../../threads_shim.go) lines 35–77 | Reconciler: desired "app running", one observe-and-launch step. |
| Streaming segmenter | [internal/streamseg/automaton.go](../../internal/streamseg/automaton.go) lines 55–80; runner [runner.go](../../internal/streamseg/runner.go) lines 76–94 | Explicit `State`. Crash recovery re-seeds from the last sealed span. |
| JSONL resume | [internal/store/jsonl_lines.go](../../internal/store/jsonl_lines.go) lines 62–70, 144–199 | One function returns a `jsonlResumeDecision`. |
| Image description claim | [internal/store/image_describer.go](../../internal/store/image_describer.go) lines 222–241, 342–358 | Row inserted with `error='claiming'`. Process death leaves it. |
| Auto-apply | [internal/upgrade/autoapply.go](../../internal/upgrade/autoapply.go) lines 41–54, 186–305 | In-memory `Phase`. Reported below, not proposed. |
| Background lease | [internal/upgrade/lease.go](../../internal/upgrade/lease.go) lines 39–52 | `held` and `runningBG` plus the lock file. Reported below. |
| Federation peer | [internal/federation/client.go](../../internal/federation/client.go) lines 63–79 | mTLS MCP session per peer. Wire protocol. Reported below. |

## Counts

### Backup attempt

State-bearing fields on `Attempt` ([status.go](../../internal/backup/status.go) lines 25–61): `OK`, `Skipped`, `Unavailable`, `Staged` (4 bools), `Error`, `StagedBecause`, `LastDailySuccess`, `LastSuccess`, plus path and sizes.

Representable flag combinations: 2^4 = **16**.

Combinations the production writers leave, by reading them: **9**.

| # | OK | Skipped | Unavailable | Staged | Writer |
|---|---|---|---|---|---|
| 1 | true | false | false | false | [backup.go](../../internal/backup/backup.go) lines 159–160 |
| 2 | true | false | false | true | same, with the staged overlay at lines 128–132 |
| 3 | false | true | false | false | [backup.go](../../internal/backup/backup.go) line 143 when `checkSpace` returns `ErrInsufficientSpace` ([space.go](../../internal/backup/space.go) lines 57–59); also [internal/tools/backup.go](../../internal/tools/backup.go) lines 230–231 when not staged |
| 4 | false | true | true | true | [backup.go](../../internal/backup/backup.go) lines 128–132: staged and `Unavailable = Skipped` |
| 5 | false | false | false | false | [backup.go](../../internal/backup/backup.go) line 156 (write failure); also line 143 when `checkSpace` returns a non-space error ([space.go](../../internal/backup/space.go) lines 49–51) |
| 6 | false | false | false | true | write or size failure with the staged overlay |
| 7 | false | true | true | false | [destination.go](../../internal/backup/destination.go) line 83; [internal/tools/backup.go](../../internal/tools/backup.go) lines 230–231 when `pl.Staged` |
| 8 | false | false | false | true | size-error path, staged, `Skipped` false so `Unavailable` stays false |
| 9 | false | true | false | false | manual precheck, destination present ([internal/tools/backup.go](../../internal/tools/backup.go) lines 230–231) |

Rows 3 and 9 are the same flag tuple. Rows 5 and the unstaged size error are the same tuple. Distinct tuples from those writers: **7** if rows that share flags are merged, **9** if each writer site is counted. The product that matters for illegal states is the distinct tuples: **7 of 16**. The other 9 include `OK && Skipped`, `OK && Unavailable`, and `Unavailable && !Skipped`. Nothing in `RecordAttempt` ([status.go](../../internal/backup/status.go) lines 97–114) rejects them. `LastDailySuccess` and `LastSuccess` are carried forward across a failed attempt (lines 101–113), so a record can say both "this attempt failed" and "a success happened". That part is deliberate.

Since 🎯T282 each of the 7 tuples has a named `Outcome` (`Attempt.Outcome()` in [status.go](../../internal/backup/status.go)): success, success_staged, insufficient_space, insufficient_space_staged, failed, failed_staged, destination_away. The other 9 classify as `OutcomeIllegal` and `RecordAttempt` refuses them with `ErrIllegalAttempt`, writing nothing. The JSON keys on disk are unchanged.

Worker memory beside the record ([worker.go](../../internal/backup/worker.go) lines 61–72): `lastSuccess` written at lines 340 and 435; `owedSince` written at lines 344, 399, 428, and 431, and cleared at line 251. Five sites for one debt bit.

`Run` (lines 177–209) is the plan from the comment at lines 141–154: schedule, sleep, wait for quiet, snapshot, repeat. `owedSince` and `QuietDeadline` (lines 27–36) were added after lost nights rather than as states of one enum.

Git history, by reading `git log --oneline -- internal/backup` (19 commits on this branch). Subjects that add or repair a lifecycle flag, a lost night, a hang, or a double run:

- `59bcb40` quiet deadline and a destination that stops answering
- `0d0f4b0` bound every backup-dir call; stage while away
- `6ce3683` honour `backup.dir`; defer when absent
- `cfe22b1` any-tag success, not only daily
- `4ed8d0b` one nightly snapshot per window; manual pool
- `c42102f` warn on missing, stale, or failed backups
- `7c02572` retention belongs to taking a backup
- `5185eef` / `06004a1` the worker and the primitive

That is **9** lifecycle-shaped commits in a 19-commit package history. Tests in `status_test.go`, `window_test.go`, `destination_status_test.go`, `staging_test.go`, and `freshness_*_test.go` pin individual flag combinations. There is no test that lists the legal tuples and fails on a new one.

### Plugin instance

Fields ([manager.go](../../internal/plugin/manager.go) lines 51–70): `State` (5 values, lines 37–48), `BaseURL` empty or not, `Err` empty or not, `launch` nil or not, `inproc` nil or not.

Representable: 5 × 2 × 2 × 2 × 2 = **80**.

Combinations the writers leave, by reading the assignments: **10**.

1. `Configured`, empty URL, empty error, both pointers nil — `newInstance` lines 257–263.
2. `Starting`, cleared URL and error, both nil — `startLocked` lines 267–270 before the transport switch.
3. `Starting`, launch set — `startLaunchLocked` line 314, then `startOnce` while the state is still `Starting`.
4. `Ready`, URL set, error empty, neither pointer — connect via `applyAttachLocked` lines 337–341.
5. `Ready`, launch set — launch success, same function.
6. `Ready`, inproc set — in-process success, lines 297–298.
7. `Error`, URL kept, error set — connect failure, lines 277–280. Intentional: the comment says diag should show the URL.
8. `Error`, URL cleared, launch still set — first-launch failure lines 319–320, and `noteLaunchError` lines 366–370.
9. `Error`, both pointers nil — in-process failure lines 292–293, unknown transport lines 302–303.
10. `Stopped`, all cleared — `stopLocked` lines 377–384 and `Close` lines 237–240.

`State` is assigned at **10** sites, all in [manager.go](../../internal/plugin/manager.go): lines 239, 262, 267, 277, 292, 302, 319, 340, 366, 383. No other file writes it.

`startLocked` does not clear `launch` or `inproc` (lines 266–270). The normal restart path calls `stopLocked` first (lines 174–176), which does. A caller that starts without stopping can hold both pointers. `stopLocked` drops `m.mu` around `Stop` (lines 385–390).

Tests, by reading assertions in `internal/plugin/*_test.go`: `StateReady`, `StateStopped`, and `StateError` are asserted. `StateConfigured` and `StateStarting` are never asserted. `TestLaunchRestartsAfterCrash` ([launch_test.go](../../internal/plugin/launch_test.go) lines 253–274) allows `Error` then `Ready` but does not require seeing `Error`. No test enumerates (state, event) pairs. `git log --grep` on `internal/plugin` shows the feature landing (`dbf6f1e`) and no later stuck/crash/deadlock subject.

### Compression backfill

Phase constants: **5** strings ([compress.go](../../internal/store/compress.go) lines 445–450): `disabled`, `throttled`, `running`, `complete`, `idle`. The field is a plain `string` (line 928), not the constants' type. `snapshot` maps `""` to idle (lines 959–961).

Other fields on `backfillState` (lines 923–938): `active map[string]bool`, `started`, `forceDisabled`, `leftover`, `leftoverKnown`, `lastErr`, `yield`. Families, by reading the four compression roots in [deprecated_columns.go](../../internal/store/deprecated_columns.go) lines 25–28: **4** (`messages.text`, `docs.content`, `entries.raw`, `tool_outputs.text`).

`setPhase` sites, all in [compress_auto.go](../../internal/store/compress_auto.go): lines 61, 65, 81, 115, 146, 148. `start` / `finish` ([compress.go](../../internal/store/compress.go) lines 987–1009) do not change `phase`. `forceDisabled` is set at line 198 of `compress_auto.go` and read at line 183; the phase stays whatever it was until the next cycle calls `setPhase`.

So `phase == "complete"` with `active[family] == true` is representable: `CompressBackfill` sets `active` without `setPhase`. `forceDisabled == true` with `phase == "running"` is representable until the next tick.

Tests in [compress_auto_test.go](../../internal/store/compress_auto_test.go): line 64 accepts `complete` or `idle`; line 127 wants `disabled`. `running` and `throttled` have no assertion in that file. No (phase, event) table.

### Circuit breaker

States: **3** ([breaker.go](../../internal/breaker/breaker.go) lines 32–36). Fields beside the enum: `failures`, `openedAt`, `lastErr`, `tripCount` (lines 44–48).

Mutation: `Allow` lines 65–74 (open → half-open), `Record` lines 108–131, `Reset` lines 96–103. `ShouldAttempt` (lines 82–92) does not mutate. A success in `Record` sets `Closed` from any state (lines 111–114), including open. A failure while open increments `failures` and does not refresh `openedAt` (lines 125–130).

(state, event) pairs if the events are `Allow`, `ShouldAttempt`, `Record` success, `Record` failure, and `Reset`: 3 × 5 = **15**.

Asserted in [breaker_test.go](../../internal/breaker/breaker_test.go), by reading the five tests:

1. closed × `Allow` (`TestTripsAfterThreshold`)
2. closed × `Record` failure (same)
3. closed × `Record` success (`TestSuccessResetsFailureRun`)
4. open × `Allow` (`TestSkipsDuringCooldownThenHalfOpens`, both before and after cooldown)
5. half-open × `Record` failure (`TestHalfOpenFailureReopens`)
6. half-open × `Record` success (`TestHalfOpenSuccessCloses`)

**6 of 15.** The other 9: `ShouldAttempt` in all 3 states, `Reset` in all 3, `Allow` while already half-open, `Record` success while open, `Record` failure while open.

OCR health deliberately reports `half_open` while the breaker is still `open` after the cooldown ([ocr_subprocess.go](../../internal/store/ocr_subprocess.go) lines 287–306). That second reading is not proposed for change; the comment says expiry alone is not recovery.

Git: breaker introduced in `b586f0e`; OCR's permanent abort latch replaced by this breaker in `cea2dee`. Two commits, no repeated flag additions.

### Compaction watcher

`tickOutcome` has **7** values ([watcher.go](../../internal/compact/watcher.go) lines 522–539). Watcher fields that also decide behaviour (lines 160–184): `inFlightSession`, `globalCooldownUntil`, `breaker`, plus the durable quarantine the candidate query excludes.

Positive assertions in `internal/compact/*_test.go`, by reading names and outcome strings: `compacted`, `nothing_to_compact`, `budget_exceeded`, `deferred`, rate-limit cooldown (`TestWatcherRateLimitGlobalCooldown`), `failed` (`TestWatcherTickFailedRecordsOutcome`), and `timeout` (`TestWatcherTickTimeoutRecordsOutcome`). **7 of 7** outcomes have a positive test. 🎯T283 added the last two; before that, `failed` appeared only as a count that must stay 0 and `timeout` had no match.

The candidate query is already "what is owed", which is the reconciler shape. The extra controls each have an incident behind them (`8af0592` rate limit, `fb19b82` quarantine, `b586f0e` breaker, `eb386bc` failure ratio). Collapsing them is not proposed.

### Image description claim

Claim is a row with `error='claiming'` ([image_describer.go](../../internal/store/image_describer.go) lines 223–227 and 274–278). A second claim is `INSERT OR IGNORE`, and a row already present is skipped (lines 231–232). `describeBatchAndStore` deletes the claim if description is turned off before the process starts (lines 343–348) and `markBatchError` replaces it when `claude` returns (lines 356–358, 452–455). The comment at lines 239–241 says a killed worker's row can be reclaimed after a grace period and that this is **not implemented**. A daemon killed during `cmd.Run` (line 353) leaves `claiming` forever, and the next pass will not select that image (`NOT EXISTS` at lines 252–254). No test in `image_describer_test.go` or `image_description_control_test.go` inserts `error='claiming'` and expects a later retry.

### Auto-apply (reported, not a target)

`Phase` has **9** values ([autoapply.go](../../internal/upgrade/autoapply.go) lines 44–53). `Tick` for `PhaseQuiescent` (lines 244–298) runs apply, notice, spawn, flip, and drain inside one call, and on apply, spawn, or flip failure returns to `PhaseAvailable` (lines 254–256, 267–270, 279–282). On drain failure it returns the error **without** leaving `PhaseDraining` (lines 287–293). The next `Tick` hits lines 300–302 and returns nil. The phase is in memory only (struct field, line 94), so a process restart starts again at idle, disabled, or notify-only (lines 130–136) and can repeat apply.

[autoapply_test.go](../../internal/upgrade/autoapply_test.go) has 3 tests. `TestOrchestratorFullStateMachine` (lines 57–140) covers the success path only. No test fails the drain.

This lifecycle installs a binary and replaces the process. It is reported here and not proposed for change.

### Lease and federation (reported, not targets)

`Lease` ([lease.go](../../internal/upgrade/lease.go) lines 47–51) is the multi-process protocol for who may run singleton workers: `held`, `runningBG` (clamped to `held` at line 258), the lock file, and the heartbeat. More than one process takes part. Not proposed.

Federation ([client.go](../../internal/federation/client.go) lines 63–79) is an mTLS MCP session per peer (`initOnce`, `initErr`). Wire protocol. Not proposed.

## Targets to file

File the ratchet first. Each later target depends on it. Descriptions for design targets say that the owner decides. Acceptance numbers are the by-reading baselines above; a change moves the cited count in the direction stated, and `make test` is what locks it.

### Ratchet — characterisation of today's transitions

Mechanical. Wire into `make test`.

Acceptance: a test in `make test` records the results this pass read, and fails if they change without an edit to the test:

- breaker: all **15** (state, event) pairs, including the **9** that no test asserts today, with today's `Allow` / `Record` / `Reset` / `ShouldAttempt` results ([breaker.go](../../internal/breaker/breaker.go) lines 65–131);
- backup attempt: the **7** distinct flag tuples the production writers leave, and a failure if a writer emits one of the other **9**;
- the structural counts in this file stay the before-numbers until a later commit changes them on purpose (plugin writers **10**, plugin combinations left **10** of **80**, compress phase strings **5**, compaction outcomes with a positive test **7** of **7**, moved by 🎯T283).

Tolerance: these counts are exact, from reading, so the tolerance is zero. A new legal tuple or a new state is a deliberate commit that updates the test and this record together.

### Candidate: backup attempt outcome — mechanical

Symptom: flag soup. Four bools, seven tuples the writers use, nine the struct can also store, no constructor check.

Acceptance: one named outcome for each of the **7** tuples, derived from the bools. `RecordAttempt` still writes the same JSON keys (`ok`, `skipped`, `unavailable`, `staged`, the carried timestamps). A test fails on a combination outside the seven. The on-disk file and the worker's schedule do not change.

Gives up nothing about durability. The test is the limit: it pins the tuples, not a new recovery rule.

### Candidate: nightly backup worker — design

Owner decision required.

Symptom: execution plan. `Run` ([worker.go](../../internal/backup/worker.go) lines 141–154 and 177–209) assumes the steps complete, and later incidents added `owedSince`, `QuietDeadline`, staging, and a second success timestamp. Nine lifecycle-shaped commits in the package history, listed above.

Acceptance, if the owner wants it: one enum for the nightly attempt (waiting for the window, waiting for quiet, owed to a destination that is away, snapshotting, done for this window). A test kills the process during a snapshot and asserts the next loop converges to one retained snapshot for that window. A test changes the destination's availability between steps and asserts the same.

Trade-off: one loop iteration per step, so a night can take an extra poll (`pollInterval`, default one minute, lines 111–113) after a crash. The loss window is already "the snapshot that was in progress"; the test pins that a rerun does not take a second success in the same window (`lastSuccess` at line 435 is what enforces that today).

### Candidate: plugin instance transitions — mechanical

Symptom: transitions inside handlers. Ten assignment sites, no table. Tests assert 3 of 5 states.

Acceptance: a table of (state, event) → (state, what happens to `BaseURL`, `Err`, `launch`, `inproc`) that reproduces today's 10 combinations, including connect-failure keeping `BaseURL` (lines 277–280) and `noteLaunchError` clearing it (lines 366–370). The table test lives in `make test`. Behaviour of start, stop, and restart stays as those tests already see it.

Gives up nothing. The table is a characterisation, not a new lifecycle.

### Candidate: plugin instance as one sum type and one owner — design

Owner decision required.

Symptom: illegal states representable (10 left by writers, 80 representable) and `stopLocked` dropping the mutex (lines 385–390) so a restart can overlap `Stop`.

Acceptance, if the owner wants it: `Ready` cannot be constructed without a base URL, `Stopped` cannot hold a supervisor, and `launch` and `inproc` cannot both be set. One goroutine owns an instance; `Stop` does not run while another goroutine holds the instance lock. The characterisation table from the mechanical target still passes, except where the owner names a transition that changes.

Trade-off: a migration of the in-memory struct only (it is not persisted). Launch still executes the operator's configured command; this target does not change that.

### Candidate: compression phase — mechanical

Symptom: status string. Five constants stored in a `string`, and `active` / `forceDisabled` move independently.

Acceptance: `phase` has the five constants' type. The published snapshot used by the health check never has `phase == complete` while any family is in `active`, and a test sets `forceDisabled` during `running` and asserts the next published snapshot is `disabled`. `running` and `throttled` each gain one assertion (they have none in [compress_auto_test.go](../../internal/store/compress_auto_test.go)). Cursor and batch behaviour of `CompressBackfill` stay as they are.

Gives up nothing about what gets packed. The invariant test is the limit.

### Candidate: image description claim — design

Owner decision required.

Symptom: execution plan with a hole in recovery. Lines 239–241 say a killed worker's `claiming` row is reclaimed after a grace period, and that the reclaim is not implemented. `INSERT OR IGNORE` (lines 223–232) then skips that image forever. `claude` failing is already handled (`markBatchError`, lines 356–358); only a dead process is stuck.

Acceptance, if the owner wants it: a row left at `error='claiming'` past a named grace is eligible to claim again; a row claimed inside the grace is not described twice. A test inserts `claiming` with an old timestamp, runs one claim pass, and asserts the image is selected. A test with a fresh timestamp asserts it is not.

Trade-off: a crash during a description that actually finished inside `claude` but died before the row was updated will send that image again. The grace is the bound on how soon that repeat happens. Cost is one extra model call per stuck image, not per restart.

### Candidate: compaction tick outcomes — mechanical

Symptom: implicit coverage, not flag soup. The outcome enum already exists. Two of seven values had no positive test.

Acceptance: a test drives `failed` and `timeout` and asserts `LastTickOutcome` and the counter, the way `compacted` is asserted at [watcher_test.go](../../internal/compact/watcher_test.go) lines 633–636. Landed as `TestWatcherTickFailedRecordsOutcome` and `TestWatcherTickTimeoutRecordsOutcome` (🎯T283). The owed-query, quarantine, cooldown, and breaker stay as they are.

## Not proposed

- Boot. Eight phases, `Set` with no predecessor check ([status.go](../../internal/boot/status.go) lines 57–67), called from [main.go](../../main.go), [store.go](../../internal/store/store.go), and [registry.go](../../internal/registry/registry.go). It is a one-shot startup script. The lens does not treat that as a finding. `TestSetAdvancesPhaseAndPreservesSinceWithinPhase`, `TestFail`, and `TestUpgradeOverlay` cover advance, failure, and the overlay.
- Throttle `Level`, startup capabilities, the shim reconciler, the segmenter automaton, JSONL `jsonlResume`, the replica progress file, and the destination answer latch. Each is already one decision function, one enum, or one resumable record.
- Compaction's quarantine, cooldown, and breaker. They are parallel controls, and each was added for a named incident. Folding them into the owed predicate would change who gets retried. Not proposed.
- Auto-apply, the background lease, and federation. Privileged process replacement, a multi-process lock, and an mTLS peer session. Reported above.
- OCR health's synthetic `half_open` while the breaker is still open. The comment at [ocr_subprocess.go](../../internal/store/ocr_subprocess.go) lines 287–289 says that is the diagnostic they want.

## Seen, not examined

Write volume, idle CPU, the hours materialiser, the reviewer tick loop, vault sync, the tool-output backfill cursor, the file-watch backend, and the replay engine. They have loops or cursors. This pass did not count their fields.

## Skipped

No runtime measurement, no `go test`, no daemon query, no bullseye write during the analysis. The ratchet's tolerance is zero because the numbers are counts of source constructs, not timings.

## Filed

Filed from this record on 2026-12-06. The ratchet is first. Every candidate depends on it. Auto-apply, the lease, federation, and the "Not proposed" section have no target.

- 🎯T281 mechanical ratchet. Context names the existing lifecycle targets below.
- 🎯T282 mechanical, backup attempt outcome. Linked to 🎯T199, 🎯T200, 🎯T201, 🎯T234.
- 🎯T286 design, nightly backup worker. Linked to the same backup targets. Description states "Owner decision required (design)".
- 🎯T288 mechanical, plugin instance transitions. Linked to 🎯T102.4, 🎯T102.12, and 🎯T276.
- 🎯T287 design, plugin instance as one sum type and one owner. Depends on 🎯T281 and 🎯T288. Linked to the same plugin targets. Description states "Owner decision required (design)".
- 🎯T284 mechanical, compression phase. Linked to 🎯T181 and 🎯T188.
- 🎯T285 design, image description claim. Linked to 🎯T18 and 🎯T186. Description states "Owner decision required (design)".
- 🎯T283 mechanical, compaction tick outcomes. Linked to 🎯T175.
