# Write path lens

Date: 2026-12-08. Lens: `write-path` version 2. Product kind: daemon
(HTTP MCP server with a SQLite WAL store). The lens applies.

Mode: analysis only. No product code changed. Targets filed from this
record are listed under Filed.

## Baseline

Unit: one JSONL line, ingested by `Store.ingestFile` (the watcher path)
into a fresh store. Workload, fixed in
[internal/store/writepath_lens_test.go](../../internal/store/writepath_lens_test.go):

| Piece | Count | Source bytes |
|---|---|---|
| Text sessions | 4 × 100 lines | 232,200 |
| Tool sessions | 2 × 20 pairs (80 lines) | 33,300 JSONL + 81,920 sidecar |
| Total | 480 lines | 347,420 |

Each text line is about 580 bytes of distinct tokens. Each tool pair is
one `tool_use` and one persisted-output `tool_result` whose body is a
2,048-byte sidecar under a temporary `.claude/projects/.../tool-results/`
directory. The store is created with `store.New` in a temporary
directory. `MNEMO_HOME` points at that directory. Nothing in the run
opens `~/.mnemo`.

The measurement harness was built with `-tags "sqlite_fts5,writepathlens"`
and is darwin-only. 🎯T289 wires a one-run gate, `TestWritePathLens`,
into `make test` (`go test -tags sqlite_fts5`) on darwin. The rusage
read stays `//go:build darwin`. The three-run report
(`TestWritePathLensReport`) keeps the `writepathlens` tag. Bytes
written are `proc_pid_rusage` `ri_logical_writes`. The gate holds
`ingestCommitInterval` at one hour for the run. See Gate sample.
A calibration write of 1,048,576 bytes in the same process moved that
counter by 1,056,768 and `ri_diskio_byteswritten` by 1,048,576.
Commits are WAL frames whose db-size field is nonzero (one such frame
per commit). Checkpoints during the run are the WAL header sequence;
`Close` truncates the WAL, so the close checkpoint is counted because
the WAL went from 3,057,072 bytes to 0. `PRAGMA synchronous` is 1
(`NORMAL`). Page size is 4,096.

Command (cv job 575, the run recorded here):

```bash
cv -d -pool default -label "mnemo write-path lens" -- \
  env GOWORK=off WRITEPATH_OUT=/tmp/mnemo-writepath-lens.json \
  go test -tags "sqlite_fts5,writepathlens" -count=1 -timeout 25m \
  -run TestWritePathLens -v ./internal/store/
```

Three baseline runs, then one attribution run, then one
`PRAGMA temp_store = MEMORY` probe. Jobs 571 and 572 failed to compile
the harness. Jobs 573 and 574 were earlier harness revisions and are
not the numbers below.

### Issued writes, three runs

| Stage | Run 0 | Run 1 | Run 2 | Mean | Share of mean |
|---|---:|---:|---:|---:|---:|
| open (schema, startup) | 2,408,472 | 2,412,568 | 2,412,568 | 2,411,203 | 5.3% |
| ingest text (400 lines) | 30,067,212 | 30,063,116 | 30,067,212 | 30,065,847 | 66.3% |
| ingest tool (80 lines) | 11,027,732 | 11,015,444 | 11,044,116 | 11,029,097 | 24.3% |
| compress backfill | 32,768 | 32,768 | 32,768 | 32,768 | 0.07% |
| close checkpoint | 1,822,720 | 1,822,720 | 1,826,816 | 1,824,085 | 4.0% |
| Total | 45,358,904 | 45,346,616 | 45,383,480 | 45,363,000 | 100% |

Spread of the total is 36,864 bytes (max − min). Mean issued bytes per
line, open and close included: 45,363,000 / 480 = 94,506.25.
`ri_diskio_byteswritten` was 6,729,728 on every run (14,020 bytes per
line). The final database is 2,543,616 bytes on every run. WAL at close
is 0. Resident amplification against 347,420 source bytes is 7.32×.
Issued-write amplification is 130.6×. Physical-write amplification is
19.4×.

Commits (WAL commit frames), identical on all three runs: open 16,
text 12, tool 4, compress 5, close 0, total 37. That is 0.077 commits
per line, 0.030 per text line, 0.050 per tool line. Text is one ingest
commit, one `SegmentSession` commit, and one decision-watermark commit
per file (3 × 4). Tool files have no text rows, so the decision
watermark does not write (2 × 2). The 200ms ingest commit interval did
not fire: each file is one ingest transaction. WAL frames were 742 on
every run (32 open, 442 text, 259 tool, 9 compress). Checkpoints: 1,
the close `TRUNCATE`. The default auto-checkpoint (1,000 frames) did
not fire. Syncs were not counted with a VFS shim. Under `synchronous =
NORMAL` the lower bound is the checkpoint count, which is 1 per run.

Text WAL growth is 1,821,040 bytes (442 frames × 4,096, plus 442 × 24
header bytes), 4,553 bytes per text line, 7.84× the 580.5-byte line.
Tool WAL growth is 1,067,080 bytes, 13,339 bytes per tool line, 9.26×
the 1,440 bytes of JSONL plus sidecar per tool line.

Compression backfill writes 32,768 bytes because ingest already stores
rows packed (`text_z` / `raw_z`). The workload is under
`dictAutoTrainMinRow` (2,000), so no dictionary is trained.

### Where the issued bytes go

`PRAGMA temp_store = MEMORY` on the writer, one run, same workload:
total issued bytes fell to 7,151,640. Text ingest fell from a mean of
30,065,847 to 1,818,624. Tool ingest fell from 11,029,097 to 1,064,960.
WAL frames stayed 742, commits stayed 37, and the WAL file sizes at
each stage matched the baseline. The bytes that disappeared are
38,211,360, which is 84.2% of the 45,363,000 mean. Those writes do not
remain as database, WAL, or shm growth (shm stays 32,768 until close).
They are SQLite's on-disk statement journals: each insert journals the
pages it dirties, then deletes the journal. The kernel flushed little
of that on this short run. Baseline `ri_diskio_byteswritten` is
6,729,728; the memory-temp probe's is 6,250,496. The difference is
479,232 physical bytes. The issued-write number is still the one the
lens asks to lock, because a longer run or a busy disk will flush
journals that this run unlinked in time.

The durable ingest WAL, measured on a separate run that checkpointed
the schema away and set `wal_autocheckpoint = 0`, is 701 frames,
2,871,296 page bytes, 0 unmapped. That matches the baseline text-plus-tool
WAL growth once frame headers are added (2,888,120). Page owners after
the following checkpoint, via the `sqlite3` `dbstat` table:

| Group | Page bytes | Share |
|---|---:|---:|
| entries secondary indexes | 655,360 | 22.8% |
| messages secondary indexes | 344,064 | 12.0% |
| messages_fts (unicode61) | 311,296 | 10.8% |
| topic_segments and its FTS | 303,104 | 10.6% |
| messages_fts_stem (porter) | 286,720 | 10.0% |
| entries heap | 241,664 | 8.4% |
| messages heap | 159,744 | 5.6% |
| sqlite internal / stem progress | 151,552 | 5.3% |
| tool_outputs_fts_stem | 102,400 | 3.6% |
| tool_outputs_fts | 102,400 | 3.6% |
| session_summary | 73,728 | 2.6% |
| tool_outputs heap and indexes | 49,152 | 1.7% |
| ingest_state, session_meta, scan cursors | 90,112 | 3.1% |

`idx_entries_assistant_usage` and `idx_entries_assistant_usage_m` are
65,536 bytes each. The same pairing shows on `idx_entries_assistant_tokens`
(32,768 and 32,768) and `idx_entries_addenda` (32,768 and 40,960).
Schema policy holds sqlift at `AllowNone`, so dropping either side is
a destructive migration.

`session_summary` is updated from `messages_ai` on every message. Its
WAL share is 2.6%. Inside one transaction the hot page is written once
at commit, which is why the per-message aggregate is a small fraction
of the WAL.

## Gate sample

The quiet band from the three runs above (issued bytes
45,309,752–45,420,344, one spread of 36,864 past the min and the max)
does not hold on a loaded machine, and neither do the WAL counts while
the 200ms ingest commit interval is left on. A file that takes longer
than 200ms commits mid-file, and the hot pages are written again.

Ten runs with the interval left on, cv job 613, 2026-12-08, load
average 30–41 on 16 cores:

| Run | Load (1m) | Issued bytes | WAL commit frames | WAL frames |
|---:|---:|---:|---:|---:|
| 1 | 30.06 | 44,968,572 | 41 | 859 |
| 2 | 30.65 | 44,698,380 | 41 | 789 |
| 3 | 40.51 | 45,054,588 | 40 | 903 |
| 4 | 41.11 | 45,375,288 | 37 | 742 |
| 5 | 41.02 | 45,551,416 | 38 | 742 |
| 6 | 38.78 | 45,387,576 | 37 | 742 |
| 7 | 38.40 | 45,403,960 | 37 | 742 |
| 8 | 36.84 | 45,457,208 | 37 | 742 |
| 9 | 36.84 | 45,444,920 | 38 | 742 |
| 10 | 35.41 | 44,796,684 | 38 | 789 |

Commit frames spanned 37–41 and WAL frames 742–903. Issued bytes
spanned 44,698,380–45,551,416, and that span mixes journal noise with
the extra frames. Those runs are not the gate sample. They are why the
gate holds the interval off: the recorded write set is one ingest
transaction per file (the interval did not fire in job 575). Production
keeps 200ms. The kill-mid-file test still uses it.

Ten runs with the interval held at one hour, cv job 615, same day,
load average 19.9–24.1 on 16 cores. WAL commit frames were 37 and WAL
frames were 742 on every run. Stage frame counts were 32, 442, 259, 9,
and 0. Issued bytes:

| Run | Load (1m) | Issued bytes |
|---:|---:|---:|
| 1 | 21.95 | 45,293,368 |
| 2 | 22.71 | 45,432,632 |
| 3 | 21.54 | 45,440,824 |
| 4 | 21.54 | 45,367,096 |
| 5 | 20.13 | 45,395,768 |
| 6 | 20.13 | 45,334,328 |
| 7 | 20.04 | 45,346,616 |
| 8 | 20.04 | 45,350,712 |
| 9 | 19.88 | 45,371,192 |
| 10 | 19.88 | 45,449,016 |

Sorted, the sample is 45,293,368 to 45,449,016. The range is 155,648
bytes (38 pages). Adjacent gaps are multiples of the 4,096-byte page,
and the largest gap is 36,864 (45,395,768 to 45,432,632), the same
width as the quiet three-run spread. The WAL did not move, so this
spread is statement-journal and checkpoint logical writes.

The gate asserts issued bytes in 45,256,504–45,485,880. That is the
sample min and max plus a margin of 36,864 on each side. The margin is
that largest observed step, not a width chosen to cover a miss: the
ten runs already sit inside the min and the max, and the load above is
the machine's ordinary loaded state. A later run may move by one more
step of that size. A move larger than that is a different write cost.
One extra 4,096-byte write on each of the 480 lines is 1,966,080 bytes,
which is outside this band. The band is 229,376 bytes wide, 0.51% of
the sample max. It is tight enough to keep. It is not a substitute for
the WAL counts: those are exact.

`TestWritePathLens` asserts WAL commit frames = 37 and WAL frames =
742, both directions, and issued bytes inside the band above.

## Ranked candidates

1. **Statement journals, 84.2% of issued bytes.** Every indexed insert
   is its own statement, so SQLite writes before-images of the dirty
   pages and deletes them at the end of the statement. The commit
   boundary is already per file (plus one segment commit and, for text,
   one decision watermark). Two moves: `PRAGMA temp_store = MEMORY` on
   the writer, which removed the bytes in the probe, and fewer
   statements inside the existing transaction, which the lens calls
   mechanical when the commit does not move. `temp_store = MEMORY` also
   keeps sort spills in RAM, so a large query can fail instead of
   spilling. That is an owner decision. Fewer statements keep the same
   commit and the same committed durability; a failed statement would
   roll back the whole batch inside the transaction rather than one
   row. Trade-off to pin: kill the process mid-file and assert the
   committed prefix is intact and the open transaction is absent.

2. **Entries secondary indexes, 22.8% of ingest WAL pages.** The insert
   maintains the legacy generated-column indexes and the `*_m` twins.
   Queries that need a sargable plan read the `*_m` columns
   (`entries_v`'s `COALESCE` is not sargable). The legacy half of the
   three paired indexes above is 131,072 bytes, 4.6% of the ingest WAL.
   The rest of the 22.8% is indexes that still serve a query
   (session, timestamp, project, `uuid_m`, type). Dropping any of them
   needs a schema-policy exception. Owner decision. The journal bytes
   in candidate 1 are the before-images of these pages and the FTS
   pages; this probe did not split the journal by index.

3. **Two message FTS indexes, 20.8% of ingest WAL pages.**
   `messages_ai` fills `messages_fts` and `messages_ai_stem` fills
   `messages_fts_stem` with the same text. Tool outputs do the same:
   7.2% combined. Dropping the porter index changes stemming. Owner
   decision. Trade-off: search recall on inflected words, pinned by the
   existing stem search tests.

4. **Segmentation on the ingest path, 10.6% of ingest WAL pages, for
   12 segment rows.** `ingestFile` calls `SegmentSession` before it
   returns, one transaction per file. Moving that off the file's ingest
   commit widens the time before a segment is searchable. Owner
   decision.

`session_summary`'s per-message update is 2.6% of the WAL. Below the
cut. Compress-on-insert already avoids a second full rewrite of the
same rows (the backfill stage is 0.07%).

## Targets to file

Ratchet first. The others depend on it. The ids are under Filed.

1. **Ratchet.** `TestWritePathLens` drives this 480-line workload
   through `ingestFile` into a temporary store. It holds
   `ingestCommitInterval` at one hour so the 200ms interval cannot
   split a file under load, and asserts WAL commit frames = 37 and WAL
   frames = 742 (both directions) and `ri_logical_writes` in
   45,256,504–45,485,880 (cv job 615 sample min and max plus one
   36,864-byte step). Wired into `make test` (`go test -tags
   sqlite_fts5 ./...`) and so into `make bullseye`. The darwin rusage
   read needs a darwin build. The recovery half kills the process
   mid-file, restarts, and asserts no duplicate rows and no committed
   line missing. The loss window is the current commit: one file, plus
   the segment and decision commits that follow it.

2. **Statement journals.** Owner decision required. Cut the 38,211,360
   issued bytes that `temp_store = MEMORY` removed, without moving the
   commit. Acceptance: the ratchet's issued-byte number falls by that
   probe's delta, and WAL frames stay 742. Depends on the ratchet.

3. **Entries index pairs.** Owner decision required. Schema policy
   forbids `DROP INDEX` under sqlift `AllowNone`. Acceptance, if the
   owner allows the drop: the legacy half of
   `idx_entries_assistant_usage`, `idx_entries_assistant_tokens`, and
   `idx_entries_addenda` no longer appears in the WAL attribution, and
   the usage queries still plan on the `_m` indexes. Depends on the
   ratchet.

4. **Dual message FTS.** Owner decision required. Acceptance: one of
   `messages_fts` and `messages_fts_stem` is absent from the WAL
   attribution (311,296 or 286,720 page bytes on this workload) and the
   stem-search tests that the owner keeps still pass. Depends on the
   ratchet.

5. **Segment write on the ingest path.** Owner decision required.
   Acceptance: the ingest WAL attribution no longer contains the
   303,104 bytes of `topic_segments` and its FTS, and a segment is
   still produced for the file before the reader that needs it.
   Depends on the ratchet.

## Left out

The harness does not run the daemon. Left out of the write traffic:
the watch loop itself, the hours materialiser, backup snapshots,
compaction summaries, image description, and docs, memory, and skill
ingest. The store is empty at start, so this is not the page-split
cost of a multi-gigabyte index. No kill-and-recover run. No per-day
growth sample. A 30-minute live load was not run; the dispatch asked
for a fixed synthetic workload.

## Seen, not examined

Steady-state cost of the running daemon (the steady-state lens).
Backup snapshot size. The hours rollup. Chatty logs were not a
visible share of this process's writes: the harness does not run the
daemon's log file.

## Filed

Filed from this record on 2026-12-08. The ratchet is first. Every candidate depends on it. No existing target covers statement journals or `temp_store`. Index, FTS, segmentation and ingest-batch contracts are linked on the targets below.

- 🎯T289 mechanical ratchet. Context names 🎯T49, 🎯T179, 🎯T70.1, 🎯T146, 🎯T197, 🎯T208, 🎯T215, 🎯T221, 🎯T64.10 and 🎯T64.11.
- 🎯T290 design, statement journals. Depends on 🎯T289. Linked to 🎯T208, 🎯T215 and 🎯T221. Description states "Owner decision required (design)". Trade-off: durability window (`temp_store = MEMORY` can fail a large query instead of spilling; fewer statements roll the whole file batch back).
- 🎯T292 design, entries index pairs. Depends on 🎯T289. Linked to 🎯T49, 🎯T70.1, 🎯T146 and 🎯T179. Description states "Owner decision required (design)". Trade-off: index coverage lost.
- 🎯T291 design, dual message FTS. Depends on 🎯T289. Linked to 🎯T197. Description states "Owner decision required (design)". Trade-off: FTS coverage lost.
- 🎯T293 design, segment write on the ingest path. Depends on 🎯T289. Linked to 🎯T64.10 and 🎯T64.11. Description states "Owner decision required (design)". Trade-off: durability window (a segment is searchable later than the file's lines).
