# Steady-state lens

Date: 2026-12-09. Lens: `steady-state` version 1. Product kind: daemon
(HTTP MCP server with background workers). The lens applies.

Mode: analysis only. No product code changed. Intake checked the
citations and the two CPU samplers, then filed the targets under Filed.

The running daemon is the pinned binary
`/Users/marcelo/.local/libexec/pinned/mnemo/bin/mnemo`, pid 8051,
`mnemo --version` = 0.119.0, started Wed Dec 9 05:57:48 2026 local
(AEDT, UTC+11). LaunchAgent `com.marcelocantos.mnemo` (`svc status
mnemo`). Code citations are from `abede06`
(`v0.119.0-17-gabede06`), the tree these numbers were read against.
The record commit and the intake commit do not change that code. The
tag `v0.119.0` is `e85dd260`. Commit `c2953e2` ("Cut steady-state
daemon CPU across source_state, segmentation, poll, and rescan",
2026-12-04) is an ancestor of this worktree and is not an ancestor of
`v0.119.0`. The numbers below are the installed binary. Source
citations name that tree unless they say the tag.

The installed process was not stopped, restarted, or signalled.

## Baseline

### Typical load: the installed process

cv job 741, label `mnemo steady-state sample`, exit 0. Script under
this worktree's `.lens/` (not committed). Samples every minute, 31
rows, `ps -o etime,time,rss` plus `ps -M | wc -l`, `lsof -p | wc -l`,
and child count. Both `wc -l` counts include the header line; thread
and fd counts below subtract it. Footprint and idle wakeups at samples
0, 15, and 30: `footprint <pid>` and `top -l 2 -s 30 -pid <pid> -stats
pid,idlew` (the second sample).

| | |
|---|---|
| Window | 2026-12-09T07:07:37Z → 2026-12-09T07:39:21Z |
| Span | 1,904 s (31.7 min) |
| CPU time | 144:27.44 → 149:15.44, delta 288.00 s |
| CPU | 544.5 CPU-seconds/hour, 0.1513 cores |
| After the first 10 min | 196.83 CPU-seconds over 1,255 s, 0.1568 cores (564.6 CPU-seconds/hour) |
| Per-interval cores (30 gaps) | min 0.0538, p50 0.1419, p95 0.290, max 0.3785 |
| Idle wakeups | 22, 22, 22 per second |
| Footprint | 2,980 / 3,041 / 3,022 MB. Lifetime `phys_footprint_peak` 12 GB |
| RSS | 901,360 → 642,544 KB (min = last, max 901,456). Slope −489,358 KB/hour |
| Threads | 45 (raw 46, constant) |
| Open files | 106–112 (raw 107–113) |
| Children | 0 on 1 sample, 1 on 30 samples |

The first `top` sample also printed load average 51.83, 57.08, 62.24
and 47.17% idle CPU. The half hour was not a quiet machine. Loadmon's
14-day mean (below) is 0.164 cores, so 0.151 is the daemon's usual
rate rather than an artifact of that load.

Children captured at the footprint samples were short-lived `gh`:

- `gh run view 46652898823 --repo marcelocantos/go-decimal-proposal --log` (0.09 s of CPU, at the start snapshot)
- `gh run list --repo marcelocantos/mnemo ... --limit 20` (pid 49026, 0.11 s)
- `gh run view 32547874167 --repo marcelocantos/alpaca --log` (pid 51912, 0.06 s)

Loadmon `svc:mnemo` over the 3,600 s window ending when that payload
was saved (process id `00001f73-0000-0000-6b18-532c0007f83d`, pid 8051):
workload `cpu_cores` 0.2485, peak 0.931, `mem_bytes` 3.29 GB,
`written_bytes` 1,441,709,847, `read_bytes` 7,737,467,863,
`processes_total` 437. The reaped children in that payload are `gh`,
each around 4e-5 to 5e-5 cores. Their CPU does not account for the
parent's 0.15 cores. That window is a different hour from the 31-minute
sample.

Startup log of this process (2026-12-09T05:57:53+11:00):
`auto-upgrade: armed`, mode `brew_upgrade+restart_via_launchd`;
compaction and CLAUDE.md review disabled; FSEvents, 9 roots, 9
directory watches, cap not hit, 96 open fds at watch start, 529 repos.

### Idle floor: empty home, same binary

cv job 744, label `mnemo steady-state idle`, exit 0. The same pinned
0.119.0 binary, `127.0.0.1:19429`, `--home` a directory under this
worktree. The live store was not opened: `lsof -p 1843` showed only
`.lens/idle-home/.mnemo/mnemo.db` (1,695,744 bytes). The process
exited when the script stopped it. Port 19429 was free afterwards.
Pid 8051 was still the pinned daemon.

A copy of the live store was not used. `mnemo.db` is 57,882,767,360
bytes (53.9 GiB). The worktree volume had 68 GiB available. A second
daemon with the production config would also arm auto-upgrade against
the shared LaunchAgent and write backups to the live destination
(`/Volumes/Storage/mnemo/backups`). The empty home's config sets
`summariser.disabled`, `disable_upgrade_check`, `auto_upgrade.enabled`
false, `backup.disabled`, `pricing.enabled` false,
`streaming_segmentation.enabled` false, `compression.auto_backfill`
false, `cost_reconciliation.enabled` false, `image_embeddings.enabled`
false, and `image_description.disabled`. Its log: sessions 0, messages
0, repos 0, compaction disabled, backup disabled, roots 1, open fds 43.

This is one run. The lens asks for three. Run-to-run spread was not
measured. It is a timer floor on an empty database, not idle-with-corpus.

| | |
|---|---|
| Window | 2026-12-09T07:15:31Z → 2026-12-09T07:47:01Z |
| Span | 1,890 s (31.5 min) |
| CPU time | 0.16 s → 3.56 s, delta 3.40 s |
| CPU | 6.5 CPU-seconds/hour, 0.0018 cores |
| After the first 10 min | 2.40 s over 1,248 s, 0.0019 cores (6.9 CPU-seconds/hour) |
| Per-interval cores (30 gaps) | min 0.00131, p50 0.0017, p95 0.00233, max 0.00233 |
| Noisiest minute | 0.14 CPU-seconds in a 60 s gap |
| Idle wakeups | 0, 0, 0 per second |
| Footprint | 21 / 19 / 19 MB. Peak 21 MB |
| RSS | 43,392 → 38,352 KB (min 36,432, max 45,008). Slope −9,600 KB/hour |
| Threads | 21 (raw 22, constant) |
| Open files | 43 (raw 44, constant) |
| Children | 0 |

Against the installed sample: 0.1513 / 0.0018 ≈ 84× the CPU, 3.0 GB
versus 19 MB footprint, 22 idle wakeups per second versus 0. Projected
10-minute CPU at the mean rate is 1.08 CPU-seconds. Ten minutes at the
noisiest observed minute is 1.40 CPU-seconds.

The 84× is the corpus this binary was given. Both runs used the same
sampler, read back from the lens session that wrote them
(`01a2599d`, the creates of `.lens/sample-installed.sh` and
`.lens/sample-idle.sh`): 31 rows of `ps -o pid,etime,time,rss,vsz`,
CPU as the delta of `ps` TIME, threads from `ps -M | wc -l`, fds from
`lsof -nP -p | wc -l`, children from `pgrep -P`, and at samples 0, 15
and 30 `footprint` plus `top -l 2 -s 30 -stats pid,idlew`. The sleep
between samples is 60 s in both, and both spans include the two
mid-window `top` delays. The spans are 1,904 s and 1,890 s. The
windows overlap from 07:15:31Z to 07:39:21Z, which is the period in
which the installed run's first `top` printed load average 51.83,
57.08, 62.24. The empty-home process was on that machine then and
still accumulated 3.40 CPU-seconds.

The empty home also turned off backup, auto-upgrade, the upgrade
check, pricing, image description, image embeddings and cost
reconciliation. Those switches sit beside the empty database as
input. The timers that home left on — the config stat, the lease, diag,
the tool-output query, the poll — are inside the 6.5 CPU-seconds/hour.
The installed side is the 53.9 GiB store, 139,511 `ingest_state` rows,
529 repos, 9 FSEvents roots, hours materialising, and mirror `gh`.

Side effect of `--home`: the process created
`/Users/marcelo/.mnemo/crash/crash-20261209-181531-1843.log` (0 bytes).
Crash logs do not follow the home flag. This pass removed that empty
file. Nothing else under `~/.mnemo/crash` was touched.

### Memory over days (Loadmon)

Loadmon workload `svc:mnemo`, 60-second buckets, 20,044 rows, timestamps
1795590780 through 1796800140 (335.9 hours, 2026-11-25 07:13 UTC through
2026-12-09 07:09 UTC). Slopes are least squares of `mem_bytes` after
the first 10 minutes of each segment. A segment ends where the next
sample drops by more than 1 GB (a restart).

CPU over the whole series: mean 0.1638 cores, p50 0.1312, p95 0.3355,
max 4.3704. Local 02:00–06:00 (AEDT): n=3,357, mean 0.1672, p50 0.1160.
Other hours: n=16,687, mean 0.1631, p50 0.1346. The daemon does not
idle down at night. The 14-day mean (590 CPU-seconds/hour) is within
8% of the 31-minute sample (544.5).

| Segment (UTC) | n | Hours | mem_bytes | Slope after 10 min |
|---|---:|---:|---|---:|
| 11-25 07:13 → 11-28 00:19 | 3,903 | 65.1 | 7.31 → 7.03 GB, max 7.77 | −4.4 MB/h |
| 11-28 00:20 → 01:05 | 46 | 0.75 | 0.33 → 11.85 GB | +11,323 MB/h (startup) |
| 11-28 01:06 → 11-30 00:24 | 2,839 | 47.3 | 2.00 → 2.67 GB, max 3.36 | +3.0 MB/h |
| 11-30 00:25 → 01:08 | 44 | 0.72 | 0.43 → 12.19 GB | startup |
| 11-30 01:09 → 12-07 04:44 | 10,191 | 171.6 | 5.97 → 6.71 GB, max 6.83 | +4.7 MB/h |
| 12-07 04:45 → 12-08 18:54 | 2,289 | 38.2 | 5.50 → 6.15 GB, max 6.53 | −0.0 MB/h |
| 12-08 18:58 → 19:13 | 16 | 0.25 | 0.54 → 12.48 GB | startup (matches the 12 GB footprint peak) |
| 12-08 19:14 | 1 | 0 | 9.93 GB | — |
| 12-08 19:15 → 12-09 07:09 | 715 | 11.9 | 2.89 → 3.19 GB, max 3.29 | +10.3 MB/h |

The 7.1-day life at +4.7 MB/h is the leak-check substitute. A dedicated
4-hour soak was not run. Cause (cache, growing corpus, or a leak) was
not separated. Plateau height differs across lives of the same version
era (about 3 GB, about 6–7 GB) and that difference was not explained.
The current life's 32-minute footprint was flat (spread 61 MB) while
RSS fell; the +10.3 MB/h is the 12-hour Loadmon series after the
startup spike, which is too short to call a leak. Startup climbs to
about 12 GB and then settles. That climb is warmup.

`written_bytes` on this series behaves as a per-bucket counter. Sum
694 GB over 335.9 h is 2.07 GB/hour, and the mean minute is 34.6 MB,
because the maximum minute is 31,557 MB. The median minute is 5.72 MB
(343 MB/hour). The median is the typical rate. Per-line ingest cost is
the write-path lens, not this series.

### Disk bytes per ingested line

Cited from [write-path.md](write-path.md), measured 2026-12-08, cv job
575, three runs, not re-measured here. Unit: one JSONL line through
`Store.ingestFile`, 480 lines. Mean issued bytes 45,363,000 (94,506.25
per line, open and close included). Spread of the total 36,864 bytes.
`ri_diskio_byteswritten` 6,729,728 on every run (14,020 per line).
Final database 2,543,616 bytes. 84.2% of issued bytes were SQLite
statement journals (`PRAGMA temp_store = MEMORY` probe). Gate:
`TestWritePathLens` in `make test` on darwin (🎯T289).

### What the timers read

Intervals below are HEAD unless marked as the tag. The share of the
0.151 cores was not attributed per timer. A debugger was not attached.

| Timer | Interval | What it reads | On this machine |
|---|---|---|---|
| `source_state` | tag: 1 min ([stream_reconciler.go](../../internal/store/stream_reconciler.go) at `v0.119.0` line 174). HEAD: 15 min (lines 174–179) | `readIngestCursors` loads every `ingest_state` row ([sourcetier.go](../../internal/store/sourcetier.go) lines 71–73). Tag then stats paths. HEAD skips non-transcripts and terminal `deleted_at` before `os.Stat` | Live log, this process: p50 gap 60.0 s, count 4–8 (n=749). Sample window 18:07–18:40+11: 34 lines, gap p50 60.0 s, count 4–7, no timeout. This life: 16 pass-timeout warnings, 10 of them in the 06:00 hour |
| `mirror` | 1 min (line 163). Per-repo periods are 5 / 15 / 30 min and fresh cursors are skipped ([mirrors.go](../../internal/store/mirrors.go)) | `gh` for CI and GitHub; local `git` for commits | Sample window count 2–22. This life: 247 pass-timeout warnings, spread across every hour (about 10–29 per hour) plus the successful lines. `gh` CPU is hundredths of a second per spawn |
| `safetyPoll` | 5 s ([store.go](../../internal/store/store.go) line 5266) | Under `s.mu`, copies the `.jsonl` and Cursor `store.db` subset of `s.offsets` into a new map (lines 5286–5296), then stats at most 500 paths. Uses `cachedLiveSessions` (line 7213); does not run `lsof` | `ingest_state` has 139,511 rows (`sqlite3` `mode=ro`, `COUNT(*)`). The jsonl subset size was not counted. HEAD caches the sorted ring ([poll.go](../../internal/store/fswatch/poll.go) lines 144–154). `v0.119.0` has no `ringMapLen` |
| Hours | 1 min ([registry.go](../../internal/registry/registry.go) line 1102) | A pass with nothing new is two indexed probes and one read-only open of T3's store ([hours.go](../../internal/store/hours.go) lines 250–253). During the sample it was materialising. Cost not timed | Running |
| Config watch | 2 s ([main.go](../../main.go) line 1993) | Stat of the config file. Documented | Running. Present in the empty home, inside the 0.0018 cores |
| Lease heartbeat | 500 ms ([lease.go](../../internal/upgrade/lease.go) line 21). The 1 s loop at [main.go](../../main.go) line 1012 retries acquire only while the lease is not held | Lock file under the process home ([lease.go](../../internal/upgrade/lease.go) line 84). `--home` gives the empty process its own file | Held on both processes, each on its own home. Empty-home idle wakeups were 0, so the 500 ms heartbeat is inside that floor |
| Connection sweeper | 1 min, stale 10 min (registry.go lines 896–902) | `daemon_connections` | Default on. Cost not timed |
| Diag scheduler | fast 3 min, full 1 h ([scheduler.go](../../internal/diag/scheduler.go) lines 17–18) | Health SQL | Empty home logged `ingest.roots` and, from 18:27, `ingest.backfill` failed, because the empty root never completes a backfill. That cost is inside the 0.0018 cores |
| Tool-output retry | 1 min ([tooloutputs.go](../../internal/store/tooloutputs.go) line 315). Each tick runs `toolOutputCandidatesSQL` (lines 324–334) even when the batch is empty | An FTS candidate query even when idle | No "tool output backfill complete" lines in the current daemon log. That line is logged only when a pass stored rows (lines 367–371), so a quiet tick is silent. Share of the 0.151 cores not measured. The empty home includes the query |
| WAL maintenance | 5 min | SQLite checkpoint | Running |
| `PRAGMA optimize` | 6 h (registry.go line 790) | SQLite | Not in the 32-minute window |
| Compress backfill poll | 2 min | Packer backlog | Live config `compression.auto_backfill` false |
| Auto-apply | 1 min ([main.go](../../main.go) line 1739) | Upgrade state | Armed on the live daemon (`auto-upgrade: armed`). Default is off. Empty home set `enabled` false |
| Upgrade detector | 1 h tick ([main.go](../../main.go) line 1715). The 6 h minimum between checks is `MinInterval` at line 1042 | `gh` | Empty home set `disable_upgrade_check` |
| Menu-bar shim | 30 s ticker ([threads_shim.go](../../threads_shim.go) lines 18 and 60). `pgrep -x Mnemo` is line 124, and only after an app path resolves | Process table | `Mnemo.app` is not installed. `run` returns at line 53 and the ticker never starts |
| Edge route | 500 ms (main.go line 618) | Edge mode only | This process is the main daemon |
| Compactor, reviewer, streaming segmenter | — | — | Not started. Log: compaction disabled. Config: `streaming_segmentation.enabled` false |
| Backup worker | poll 1 min, then sleeps until the nightly window | Backup destination | Live `backup.dir` is the Storage volume. Empty home disabled backup |
| Vault sync | 5 min when a vault is configured (registry.go line 1247) | Vault tree | Whether a vault is configured was not confirmed |

`pathsStated` ([poll.go](../../internal/store/fswatch/poll.go) line 218)
increments on every stat and is never evicted. It is small beside a
3 GB footprint. Not proposed.

FSEvents "rescanned after dropped events": 15,376 lines in the current
daemon log (the file starts 2026-11-16), 1,805 of them in this process
life. CPU share not measured. `c2953e2` skips an unchanged Cursor
`store.db` on that rescan. That commit is not in the running binary.

## Findings

Ranked by what was measured. No per-timer CPU percentage is claimed.

1. **The running daemon is one release behind the steady-state cuts
   already on master.** Measured: source_state still reconciles about
   once a minute (p50 gap 60 s, count 4–8) on a table of 139,511
   cursors, and 16 of those passes exceeded the 45 s budget in this
   process life. `v0.119.0` sorts the poll ring on every 5 s tick;
   HEAD rebuilds it when the map size changes, the cycle wraps, or 5
   minutes pass. The whole live-versus-empty gap is 84× CPU and 22
   idle wakeups per second versus 0. How much of that gap these two
   cuts close was not re-measured: the commit is the change, and it is
   not installed. Release is the owner's call. Do not re-implement
   `c2953e2`.

2. **A poll tick still allocates a map of every transcript path.**
   HEAD and the tag. [store.go](../../internal/store/store.go) lines
   5286–5296 run on every 5 s tick, under `s.mu`, and copy the jsonl
   and Cursor-store subset of the offset map. The stat budget stays
   500 paths ([poll.go](../../internal/store/fswatch/poll.go) line 15).
   Share of the 0.151 cores was not measured, so this ranks below the
   install gap. Mechanical if the 500-path budget stays: the tick can
   walk the existing map instead of allocating another one. Trade-off:
   the copy is what lets the stat happen without holding `s.mu`. The
   replacement has to keep that lock hold short.

3. **The longest life climbed 4.7 MB/h for 7.1 days.** Loadmon, after
   the first 10 minutes, from 5.97 GB to 6.71 GB (max 6.83). Other long
   lives were +3.0, about 0, and −4.4 MB/h. The 32-minute footprint
   sample was flat. Cause not identified. Design: a bound needs a
   named owner (a cache, the corpus, or a leak), and an empty-home
   soak cannot reproduce a slope that depends on the 54 GB store.

## Targets to file

Ratchet first. The others depend on it. The ids are under Filed.

1. **Ratchet. Mechanical.** A darwin soak starts the built binary with
   a temporary home, no clients, summariser off, upgrade check off,
   auto-upgrade off, backups off, for 10 minutes, and asserts CPU
   seconds ≤ 1.40, idle wakeups = 0, and end footprint ≤ 21 MB. Those
   three numbers are this pass's empty-home run: the noisiest minute
   was 0.14 CPU-seconds, ten of those minutes is 1.40, every wakeup
   sample was 0, and the footprint peak was 21 MB. One run, so
   run-to-run spread is unmeasured. That one run sat inside the loaded
   overlap above, so the ceiling is one loaded run, not a ten-run band.
   A later run above 1.40 widens the lock; that overshoot is not a
   regression until a second run exists. Wire it into `make test`
   (`go test -tags sqlite_fts5 ./...`, [Makefile](../../Makefile) lines
   56–57), which `make bullseye` runs (lines 18–33), the same way
   `TestWritePathLens` is wired. `go test`'s default timeout is 10
   minutes per package, and package main already has other tests, so
   the soak needs a timeout longer than the 10 minutes it measures.
   The cost is about 10 minutes on every darwin gate run. The 4-hour
   slope stays a detached cv job, not `make test`. The live 0.151
   cores are the corpus, measured with the same sampler.

2. **Installed daemon includes `c2953e2`. Owner decision (release).**
   Desired state: the daemon that is running reconciles `source_state`
   at most once per 15 minutes, skips non-transcripts and terminal
   `deleted_at` before `os.Stat`, and does not sort the full offset
   ring on every poll tick. The code is already on master. Depends on
   the ratchet only for the before/after number once a build that
   contains the commit is running. Do not file a second implementation
   target.

3. **Poll tick does not allocate a path map. Mechanical.** Desired
   state: one `safetyPoll` tick does not `make` a map whose size
   follows `ingest_state`. The 500-path stat budget stays. Acceptance
   is the ratchet's CPU and wakeup numbers not rising, plus a test
   that a tick with a large offset map completes without that
   allocation. Share of today's 0.151 cores is unmeasured, so the
   ratchet is the guard and not a promised delta. Depends on the
   ratchet.

4. **Footprint slope after the first hour. Design.** Desired state: a
   process life longer than a day climbs no faster than 4.7 MB/h, the
   steepest long life in the Loadmon series above, or the cause of
   that climb is named. The fit's residual was not computed, so 4.7 is
   the point estimate. Measurement is one detached cv job of the master
   build, at least 4 hours, on a copy of the data, beside the installed
   daemon (another port, the live store left untouched). Not `make
   test` and not the empty home. A copy was not taken in this pass.
   Depends on the ratchet for the idle floor; the slope itself is this
   separate job.

## Unmeasured

- Three idle runs, and any idle run against a copy of the corpus.
- A dedicated 4-hour soak. Loadmon's 14 days stands in for it.
- CPU share of each timer, including source_state, safetyPoll, hours,
  the tool-output query, diag, and the FSEvents rescan.
- Whether the 4–8 source_state tags per minute are the same sessions
  changing class or a rotating set. The log count is rows written;
  an unchanged class does not write.
- Size of the jsonl subset that `safetyPoll` copies.
- Vault configured or not.
- Run-to-run spread of the empty-home floor.

## Seen, not examined

Write-path amplification and the statement-journal bytes: see
[write-path.md](write-path.md). State-machine shape: see
[state-machines.md](state-machines.md).

Mirror `gh` polls and their 45 s timeouts are the product's remote
poll (no push from GitHub). Child CPU in the sample was under 0.2 s
per spawn. Not a steady-state finding. The config stat every 2 s is
the documented watch. The 500 ms lease heartbeat is inside a process
whose idle wakeups measured 0. Warmup to a 12 GB footprint peak, then
a plateau, is not the finding; the 7-day climb is.

## Filed

Filed targets: 🎯T294, 🎯T295, 🎯T296, 🎯T297.

Filed from this record on 2026-12-09. The ratchet is first. Every other target depends on it. 🎯T189 stays the open request that source_state stop statting every remaining transcript; 🎯T295 does not re-implement c2953e2.

- 🎯T294 mechanical ratchet. Empty-home 10-minute soak in make test. One loaded run, not a ten-run band.
- 🎯T295 owner. The running daemon includes c2953e2. Ships through /release; this filing does not release. Depends on 🎯T294 for the before/after number. Linked to 🎯T189.
- 🎯T296 mechanical. A safetyPoll tick does not allocate the per-5 s path map. Depends on 🎯T294. The 500-path stat budget stays.
- 🎯T297 design. The unexplained +4.7 MB/h footprint slope. Description states "Owner decision required (design)". Measurement is one detached cv job of the master build, on a copy of the data, beside the installed daemon. Depends on 🎯T294.

## 2026-12-27 follow-up on v0.124.0

The previous daemon (v0.123.0, PID 60100) used 1,088.95 CPU seconds
in 4,530 seconds, or 24.0% of one core. This window included a status
request. A five-second sample showed zstd decoding and a longer sample
caught tool output backfill. There were no outstanding transcript bytes.
The v0.124.0 fix restricts the normal minute timer to unresolved tool
outputs and keeps a repair path for missed inserts.

### Startup work

PID 26867 started at 20:11:16 AEDT. Transcript ingest completed after
51 seconds (122,648 sessions, 7,386,594 messages). Document ingest
finished at 20:16:51 (44,189 files, 43,813 skipped unchanged, 39 indexed).
Two five-minute windows, cv 11461 and 11471, averaged 82.03% and 93.89%
of one core. Both included startup work. The shared health endpoint
timed out at five seconds with the process in Darwin background mode
and replied in 9 ms after normal priority was restored. Throttle batch
work independently of request handling.

**🎯T312.** At 20:27 the predicate in `dirtySegmentSessionIDs` matched
122,655 sessions. Already 61,581 scan timestamps had advanced since
launch. Of 103,314 scan records, 100,110 had a sealed boundary of zero.
`SegmentSession` stores the last sealed boundary in
`segmented_through_id`. This cannot also establish that an unsealed
tail is unchanged. Sessions yielding no spans return before that write.

**🎯T313.** At 20:28 a read-only count grouped by the four columns of
the occurrence uniqueness constraint found 1,234,705 inline occurrences
across 774 keys, each with a null message ID. All 774 keys were repeated.
All 7,614 path occurrences were distinct. SQLite treats NULLs as distinct
for uniqueness, so `INSERT OR IGNORE` alone cannot make inline replay
idempotent. These totals span multiple runs. The query does not attribute
all duplicates to this launch. The new insert guard prevents further
replay of the same key. No data repair was attempted.

Segmentation finished at 20:35:19. The WAL reached 12,290 MiB with a
checkpoint blocked by a reader and fell to 64 MiB by 20:39. The image
pass finished at 20:41:33 after 29 minutes 26 seconds (19,567 entries,
17,825 messages). Both times are from cv 11489.

### Periodic work

The first five minutes after both passes used 81.56 CPU seconds (27.18%).
An overlapping series of 300 one-second readings (cv 11536) used 65.96
CPU seconds. Of those, 29.44 fell in seconds 19 through 25 of each minute.
The 20:47 sample showed source-state reconciliation, safety polling and
mirror discovery. Their overlapping work prevents per-worker attribution.

**🎯T314.** There were 145,197 ingest cursors. The log recorded completed
source-state updates at 20:18:23 and 20:20:24, despite a declared
15-minute interval. The dispatcher checked only whether a pass was
running. With a real transcript, the second minute tick already repeated
the stat. The fixed dispatcher checks the interval under the reservation
lock. The test verifies the first and sixteenth ticks, including that a
different stream runs on every tick. 🎯T189 still covers the cost of a
single scan.
