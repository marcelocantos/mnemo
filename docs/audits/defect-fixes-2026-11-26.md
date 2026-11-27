# Fixes for the 2026-11-26 mnemo defect hunt

Branch: `filler/fix-hunt-2026-11-26`, based on local master `adcb6ed` plus report commit `fa262b0`.

## Local commits

| Finding | Commit | Change |
|---|---|---|
| 1 | `af2982b` | Compare current bytes before publishing compressed rows; rename the hunt report to its actual date. |
| 2 | `329739d` | Decode restores to a private sibling before replacing a database. |
| 3 | `2cf6f2a` | Verify private backups, choose free canonical names and publish without clobbering. |
| 4 | `8db2206`, `26c49aa` | Retry late sidecars and replace fallback FTS terms transactionally. |
| 5 | `073504d` | Hold singleton ownership through worker drain and cancel on unverifiable ownership. |
| 6 | `c93c016` | Retain staging by snapshot timestamp rather than completion order. |
| 7 | `c1d3cc7` | Compare existing replica bytes before deleting staging. |

All seven fixes have Bullseye targets, committed with their implementation and left active for independent review: 🎯T225–🎯T231. No target was marked achieved. No push, PR, release, installation or installed-daemon operation was performed.

## Isolation and commands

Every test ran through Pueue group `default`, with HOME below this worktree's ignored `bin/hunt-home`. Initial runs, including the single full gate, also put TMPDIR there and set a private MNEMO_HOME. This over-isolation caused unrelated tests to fail: some refuse any destination inside a git checkout, Unix socket paths became too long, and a global MNEMO_HOME defeated tests' own HOME overrides. The final targeted recovery left MNEMO_HOME and TMPDIR unset, so tests used their own HOME fixtures and ordinary OS temporary directories outside the checkout; the command's HOME remained private. Go's existing shared build/module caches were explicitly pinned; `GOWORK=off GOENV=off GOMAXPROCS=2 GOFLAGS=-p=2` bounded Go build/test concurrency. The daemon journey used its own HOME, configuration, database, lease and random free port, with optional provider/upgrade/backup work disabled. The final gate also set `MNEMO_ADDR=127.0.0.1:1` to prevent default CLI clients from reaching the installed daemon.

The initial reproduction command (Pueue **1954**) was:

```sh
go test -tags sqlite_fts5 -count=1 -timeout=5m -v -run TestHunt ./internal/store ./internal/backup ./internal/upgrade
```

All seven findings failed for the reported reasons before any product fixes.

The following commands omit only the common isolation environment described above. Pueue IDs refer to this run. Raw logs for the full gate and recovery tasks (1997, 2003, 2006, 2007) are saved in the ignored `bin/fix-hunt-evidence.json` for local review. Earlier tasks had already left the shared queue before archival; their deciding lines were observed during this session and are recorded below.

## Finding 1: stale compression overwrites a refresh — reproduced and fixed

The packer selected and encoded outside its write transaction, then updated by ID alone. Pueue 1954 returned an `OLDTOKEN` body with FTS `NEWTOKEN=1 OLDTOKEN=0`.

The shared update now requires both an unpacked row and the exact plain value that was encoded (using `json(raw)` for JSONB entries). Another writer's refresh or packed value is left untouched for a subsequent pass. Saved-byte and compressed-row accounting counts only affected rows.

Other sites covered: all registered families — messages, entries, docs and tool outputs — with both plain and packed concurrent replacements. The original test uses the actual sidecar refresh path and checks message body and FTS together. Resume and poison-row tests also pass.

Deciding command (Pueue **1969**):

```sh
go test -tags sqlite_fts5 -count=1 -v -run 'TestHunt.*(Compress|Backfill)' ./internal/store
```

Deciding lines: `--- PASS: TestHuntCompressBackfillDropsRefresh` and `--- PASS: TestHuntBackfillCompareAndSwapEveryFamily` (all eight subcases pass). Resume and poison-row checks passed in 1965.

## Finding 2: failed restore removes an existing database — reproduced and fixed

The destination was truncated before decoding and deleted on failure. Pueue 1954 failed with `failed Decompress removed the database that was already at destPath`.

Restore now decodes to a unique sibling, preserves existing permission bits, syncs and closes the new file, then renames only after decoding succeeds. Failure removes only private scratch.

Other sites covered: corrupt archives, truncated zstd and legacy gzip archives, successful replacement, permission preservation and scratch cleanup.

Deciding command (Pueue **1967**):

```sh
go test -tags sqlite_fts5 -count=1 -v -run 'TestHunt.*(Decompress|Restore)|TestDecompress' ./internal/backup
```

Deciding lines: `--- PASS: TestHuntDecompressFailureDeletesExistingDatabase` and `--- PASS: TestHuntRestoreFailuresPreserveBytes`, including both archive formats.

## Finding 3: backup publication replaces/deletes a stored snapshot — reproduced and fixed

The compressor renamed over the stored snapshot before verification; verification failure then removed that path. Both reproductions failed in 1954: `the first snapshot is gone` and `failed verify destroyed the snapshot already at dest`.

Compression and verification now operate on a unique private file. Canonical names are checked centrally for every BackupWith caller, including pre-migration retries. Final publication uses an exclusive hard link, which refuses an existing destination even if another process wins after name selection. Cleanup owns only private scratch.

Other sites covered: direct backups, pre-migration names, CreateAndRetain same-second runs, a competing publication during verification, compressor interruption, corruption and size verification.

Deciding command (Pueue **1974**):

```sh
go test -tags sqlite_fts5 -count=1 -v -run 'TestHunt.*(Backup|Snapshot)|TestBackup|TestInterrupted|TestVerification|Test.*SameSecond' ./internal/backup
```

Deciding lines: `--- PASS: TestHuntSamePathBackupReplacesThenVerifyFailureDeletes`, `--- PASS: TestHuntVerifyFailureDeletesPreviousSnapshot` and `--- PASS: TestHuntBackupPublicationDoesNotClobberARacingSnapshot`.

## Finding 4: late sidecar bodies stay permanently missing — reproduced and fixed

INSERT OR IGNORE plus a candidate query excluding every existing output row permanently cached both missing bodies and short fallbacks. Pueue 1954 reported `late=tool_use_result/19 none=none/0 hits=0`.

Backfill now revisits unresolved previews; a readable sidecar upgrades the existing row at the same ID. The writer deletes old terms and inserts the replacement into both external-content FTS indexes in the same transaction. Existing sidecars cannot be downgraded. The final follow-up reads the old body explicitly through mnemo_text and binds it into the FTS delete, keeping the compressed-column read guard intact. A one-minute watcher retry catches sidecars arriving after an otherwise idle transcript.

Other sites covered: none and tool_use_result fallbacks, bulk and realtime ingest, older-schema backfill, unchanged previews/row IDs, both FTS indexes, disappearance after successful indexing, and the actual filesystem watcher retry.

Deciding command (Pueue **1983**):

```sh
go test -tags sqlite_fts5 -count=1 -timeout=3m -v -run 'TestHuntSidecar|TestToolOutput|TestPersisted|TestResolveToolOutput' ./internal/store
```

Deciding lines: `--- PASS: TestHuntSidecarArrivingLaterIsNeverIndexed` and `--- PASS: TestHuntSidecarRetryThroughWatcher`; existing ingest, backfill and guard tests pass too.

## Finding 5: lease loss leaves singleton workers running — reproduced and fixed

A heartbeat could clear Held without clearing RunningBackground or stopping workers. Pueue 1954 reported `held=false runningBG=true thiefHeld=true`.

A stable sibling `.lock` file now carries an OS lock (flock on Unix; LockFileEx on Windows), preventing a paused live process from being displaced by TTL alone. Process death releases the lock. The existing heartbeat format stays unchanged.

Unverifiable ownership (another holder, missing/malformed heartbeat, read/write failure) clears local flags and cancels the daemon outside the lease mutex. Cancellation takes the ordinary bounded shutdown path, including store-owned worker pools. A racing late start cannot restore RunningBackground. Normal shutdown and upgrade affinity handoff retain ownership until worker/store drain finishes; the heartbeat loop exits after loss.

Other sites covered: acquire and heartbeat loss, write failure, process-death recovery, clean handoff, and the shipped daemon's actual MCP/persistence/shutdown path. The old simulated-crash test now closes the OS handle, as a real crash does.

Deciding command (Pueue **1993**):

```sh
MNEMO_E2E=1 go test -tags sqlite_fts5 -count=1 -timeout=3m -v -run 'TestHunt.*(Lease|Holder)|TestLease|TestDaemonDrainsAfterLeaseLoss' ./internal/upgrade ./internal/e2e
```

Deciding lines: `--- PASS: TestLeaseLockSurvivesTTLUntilProcessExit`, `--- PASS: TestHuntLeaseLossCancelsWorkers`, `--- PASS: TestHuntLeaseHeartbeatWriteFailureCancelsWorkers` and `--- PASS: TestDaemonDrainsAfterLeaseLoss`. The journey proves clean process exit and preservation of the replacement holder's lease.

Pueue **1994** successfully cross-compiled the lease package/tests for Windows ARM64:

```sh
GOOS=windows GOARCH=arm64 CGO_ENABLED=0 go test -c -o bin/hunt-lease-windows.test.exe ./internal/upgrade
```

## Finding 6: staging retention deletes a newer snapshot — reproduced and fixed

Retention treated the last completed write as newest. Pueue 1954 reported `RetainPlaced of the older snapshot removed the newer one`.

Retention now keeps the newest same-tag member of the timestamp-sorted inventory, even if an older writer completes last. Other tags are preserved, and superseded progress records are removed.

Deciding command (Pueue **1975**):

```sh
go test -tags sqlite_fts5 -count=1 -v -run 'TestHunt.*(Retain|Retention|Replicator)|TestReplicat|TestStaging|TestRetain' ./internal/backup
```

Deciding lines: `--- PASS: TestHuntRetainPlacedDeletesNewerSameTag` and `--- PASS: TestHuntRetentionKeepsNewestPerTag`. Existing staging and replication tests also pass.

## Finding 7: equal-sized destination corruption deletes the good staged copy — reproduced and fixed

The duplicate path trusted only filename and size. Pueue 1954 reported `destination differs from the staged snapshot (staged deleted=true)`.

Existing equal-sized destinations are now compared chunk by chunk with the staged source using bounded destination I/O. Identical bytes retire staging without recopying. A mismatch takes the ordinary verified partial-copy/rename path; an I/O error or cancellation retains staging.

Other sites covered: first, middle and final chunk corruption, identical copies, ordinary replication, interrupted-copy resume, mismatched-partial restart and destination retention.

Deciding command (Pueue **1985**):

```sh
go test -tags sqlite_fts5 -count=1 -v -run 'TestHuntReplicator|TestReplicat' ./internal/backup
```

Deciding lines: `--- PASS: TestHuntReplicatorSameSizeDropsDifferentBytes` and `--- PASS: TestHuntReplicatorChecksEveryExistingChunk` (all four subcases pass).

## Final repository gate

The required `make bullseye` was run **once**, through Pueue group `default`, task **1997**, on code commit `073504d`. It returned exit 2: `✓ fmt`, `✓ vet` and `✓ build` passed; tests failed.

One failure concerned this change: the read ratchet interpreted the FTS INSERT target column named text as a bare read in the same SQL literal as its decoded source SELECT. Commit `26c49aa` separates the decoded source read and binds the FTS delete values. The guard was not relaxed.

Other failures were caused by the test environment described above: snapshot and replay live-tree refusals, ancestor-ledger discovery, overlong Unix socket paths and fixture HOME overrides. Targeted diagnosis **2003** reproduced these causes. The snapshot/replay/targets/proxy/cursor/whatsup failures all disappear with ordinary temporary directories and no global MNEMO_HOME override. The filesystem watcher test also passed after those environment changes.

Pueue **2006** reran **every named test that failed in 1997**, plus the late-sidecar and watcher regressions, with `-count=1`; all six selected packages passed. Deciding lines include:

```text
--- PASS: TestCompressedColumnsAreReadThroughMnemoText
--- PASS: TestHuntSidecarArrivingLaterIsNeverIndexed
--- PASS: TestHuntSidecarRetryThroughWatcher
--- PASS: TestSnapshot_FallbackCopy
--- PASS: TestProxyUnixBackend
--- PASS: TestLastWriterWins
--- PASS: TestLoadFromCWD_NoFile
--- PASS: TestWatcherCreateAndAppend
```

The full suite was not rerun, respecting the once-only instruction. **There is no green full-gate claim for the final tree.** The final sidecar package vet check passed in Pueue **2007**.

## Undone work and verification limits

No assigned finding was left undone. The report's unconfirmed suspicions were not promoted to fixes; in particular, this does not decide restoring onto a destination with existing WAL/SHM siblings.

The installed daemon, port 19419, real HOME state and live database were not used. No real provider or remote service was called. No Windows runtime, external-volume fault injection or scale/snapshot suite was run. Only the lease package was cross-compiled for Windows.

Exclusive backup publication requires hard-link support on the destination filesystem. Unsupported filesystems fail safely and retain existing snapshots; no overwriting fallback is used. This run verified the local filesystem only.

Older binaries do not obey the new OS lock. If one rewrites a new holder's heartbeat, the new holder detects it on heartbeat and drains; this is not instantaneous fencing against legacy processes.

Journey exceptions for findings 1–4 and 6–7 are explicit: deterministic real SQLite/FTS, codec, filesystem and watcher tests directly decide the byte-preservation/index/retention contracts; a remote provider would add no evidence. Finding 5 includes an isolated whole-daemon journey with the real local backend.

Some intermediate attempts failed from Pueue argument quoting or test fixture setup (missing timestamp/import, a retry interval shorter than debounce, and an initially nested test HOME). They were corrected and were not counted as product evidence or successful verification.
