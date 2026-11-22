# Ingest invariants, 2026-11-22

Deep read-only analysis of the mnemo transcript ingest path at master
`61357ee`. Question: is every transcript line indexed exactly once, in
order, with the right session and timestamp, across file events, polling,
rotation, truncation, rewrites in place, concurrent writers, daemon
restarts and crashes mid-transaction? And on the query side: can a search
return a line from a session that was removed, or miss one that is
committed?

Status: complete, except the runs listed at the end of section 3, which stopped when the scratch
volume (`/Volumes/Storage`) stopped answering at 10:51 on 2026-11-23.

**Answer in brief.** Not in every case. On the ordinary path (append-only files, events
delivered, one writer at a time) each keyed line is indexed once, in file order, with its own
timestamp, and a crash at any point is safe: rows and cursor commit together (I2). The
guarantees break in five places:

1. *Two writers at startup.* `IngestAll` and the watcher run concurrently, and a resume decision
   taken before the other's commit is not re-validated: lines lost for good with the drift
   fingerprint overwritten (D1), or the cursor moved back and records duplicated (D2).
2. *Symlinked roots.* The walk and the watcher spell paths differently: a symlinked root is never
   walked, and a symlinked parent gives one file two cursors (D3).
3. *State that lives only inside one batch.* Codex header attributes (D5), Cursor timestamps
   (D7, D8), the Omp replay key (D6).
4. *Recovery that needs an event.* The poll recovers growth of known files only; FSEvents' own
   rescan notice is dropped (D12, U1, U10).
5. *Documented gaps.* Same size and mtime (🎯T204), changes past the 64 KiB prefix.

On the query side no session is ever removed, but the default unified search shows an unrelated
message for every compaction hit (D4), the stem backfill can index deleted or noise rows (D9),
and the default `interactive` filter hides sessions run in worktrees (F3).

## 1. What the system is

Read from the code at `61357ee`, not from the design documents.

**Sources.** Six transcript families are read: Claude (`~/.claude/projects/**/<session>.jsonl`), Codex
rollouts (`rollout-<ts>-<uuid>.jsonl`), Grok `updates.jsonl`, Cursor agent transcripts
(`agent-transcripts/<id>/<id>.jsonl`), Cursor `store.db` (SQLite, not an append log) and Oh My Pi
session JSONL. Every JSONL family goes through one line reader, `scanJSONL`
(`internal/store/jsonl_lines.go:255`); each family has its own parser that turns lines into a
`parsedFile` (entries, messages, session metadata, `newOffset`, `snapshot`).

**Record identity.** `entries` has a unique key on `(session_id, uuid)`; inserts are `INSERT OR
IGNORE`. Claude lines carry a native `uuid` (or `messageId`); some Claude record types carry neither
and are *anonymous*. Codex, Grok, Cursor and Omp-without-id records get a synthetic uuid
`<family>-<session>-<byte offset of the line>`; Omp records with a native `id` get
`omp-<session>-<id>`. Re-reading a byte range is therefore idempotent for every keyed record and
not for anonymous ones.

**Persisted cursor.** `ingest_state(path, offset, recorded_size, recorded_mtime, prefix_sha256)`.
`offset` is the byte just past the last consumed complete line; `prefix_sha256` is the SHA-256 of
the first `min(offset, 64 KiB)` bytes it was taken from (for `store.db`, a size/mtime/change
counter/WAL fingerprint string). The cursor is written by `putIngestCursor`
(`jsonl_lines.go:412`) in the same SQLite transaction as the rows. A non-absolute write keeps
`MAX(old, new)`; an *absolute* write (a read restarted from byte 0 after a rotation, rewrite or
truncation) replaces it.

**In-memory state.** `Store.offsets[path]` and `Store.gens[path]` (prefix hash, inode, recorded
size/mtime) mirror the committed cursor. They are loaded from `ingest_state` at `New`
(`store.go:1570`; the inode is not persisted) and republished by `commitIngest`
(`store.go:4416`) under `s.mu` after `Commit` returns, so a later transaction cannot publish
before an earlier one.

**Decision on each read.** `jsonlResume` (`jsonl_lines.go:143`) decides caught-up / resume at
`offset` / restart from 0, using inode (memory only), size versus cursor, the recorded
size+mtime fingerprint, and the prefix hash. `scanJSONL` reads only up to the size seen at open,
leaves an unterminated tail unless it is already a complete JSON object, and after the scan
re-opens the file and returns `errTranscriptReplaced` if it is no longer the same inode, is
shorter, changed mtime at the same size, changed its sampled prefix, or (if it grew) changed the
bytes this scan consumed. `checkJSONLResume` repeats the inode/prefix comparison against the
*committed* generation just before the rows are written.

**Restarted reads.** A restarted read loads every stored record of the session
(`loadTranscriptReplay`, `jsonl_lines.go:552`) as a multiset of canonical content keys and
inserts only the lines not already present; a line whose uuid is taken by a different record gets
a fresh `mnemo-replay:` uuid. The session is tagged `rewritten_at` or `truncated_at`
(`tagSourceStatus`, `sourcetier.go`); that tag is never cleared. Rows are never deleted by ingest
(🎯T68.6).

**Writers (all share one SQLite connection, `SetMaxOpenConns(1)`).**

1. *Startup catch-up* `IngestAll` (`store.go:3833`): walks the configured roots as configured
   (no symlink resolution), calls `jsonlResume` on the walk-time stat, parses files in parallel
   workers, and writes them in one long-running transaction per ~200 ms in `runWriter`
   (`store.go:4439`), each file inside its own `SAVEPOINT ingest_file`. A failed file is rolled
   back to its savepoint and queued for retry.
2. *Watcher* `Watch` (`store.go:4867`): FSEvents (darwin) or fsnotify, roots symlink-resolved,
   event paths canonicalised with `EvalSymlinks`; events are debounced 300 ms per path with at most
   one callback in flight per path and four overall (`debouncer.go`). Claude files go to
   `ingestClaudeOnce` (`store.go:7543`), which writes inside the scan and commits every 200 ms;
   other families go to `ingestParsed` (`jsonl_lines.go:494`): parse first, then one transaction.
3. *Safety poll* every 5 s (`safetyPoll`, `store.go:5092`): drains the retry queue, then asks
   `PollTracker.Candidates` (`fswatch/poll.go`) to probe at most 500 *known* paths (keys of
   `Store.offsets`) in priority order live ∪ recent-event ∪ incomplete, then round-robin; a JSONL
   path is nominated only when `size > offset`.

The watcher and `IngestAll` start together (`registry.go:566-586`) and run concurrently on the
same files for the whole catch-up.

**Query side.** `messages` has an `AFTER INSERT` trigger feeding the external-content FTS5
tables `messages_fts` and `messages_fts_stem`; there is no `UPDATE` or `DELETE` trigger, so every
path that changes or removes a message must issue FTS `delete` commands itself (Cursor blob
refresh, `dedupeDeleteBatch`, `SelfNoiseBackfill`). Rows are removed only by `DedupeEntries`
(`dedupe.go`) and phantom `session_meta` rows by `RepairSessionSources`. `Search`/`SearchExcluding`
(`store.go:5194`) and the cross-corpus `UnifiedSearch` (`search_unified.go`) read through the
read pool.


## 2. Invariants

Each is a sentence a test or the model checks. "Line" means a complete
JSONL line (newline-terminated, or a complete JSON object at EOF). A
*generation* is one inode with one content history in which bytes below
any committed cursor never change; a rotation, truncation or in-place
rewrite starts a new one. Status key: **holds (argument)**, **holds (model,
bound)**, **violated** (with the defect number in section 4), **gap**
(documented limitation, confirmed), **unknown**.

### Ingest

| # | Invariant | Maintained by | How it can break | Status |
|---|---|---|---|---|
| I1 | A committed offset is 0, or the byte just past a newline, or the end of a complete JSON object at EOF. | `scanJSONL` stops before an unterminated tail (`jsonl_lines.go:294`); `legacyJSONLBoundary` repairs old cursors. | A legacy cursor inside a line (repaired), a proper prefix of a JSON object that is itself valid JSON (impossible: braces must close). | holds (argument; 🎯T203 tests) |
| I2 | Rows and the cursor that covers them commit in one transaction; a crash at any point leaves both or neither. | `putIngestCursor` runs in the write transaction; `commitIngest` publishes memory only after `Commit`. | A write outside the transaction. `adoptCursorStoreFingerprint` writes outside one but only adopts a fingerprint. | holds (argument; Codex subprocess crash test re-run, section 8; the model's crash/restart steps reached no counterexample of their own) |
| I3 | Every line below a committed cursor, in the generation that cursor names (its prefix hash, size and mtime), is stored. | I2, plus `checkJSONLResume` and `snapshot.check` before the cursor is written. | A writer that records the fingerprint of a generation whose lines it never read or compared. | **violated** (D1) |
| I4 | Published memory (`Store.offsets`, `gens`) equals the durable cursor after every commit. | `commitIngest` under `s.mu`, same MAX/absolute rule as the SQL. | Publication rule differing from the SQL rule. Legacy prefix stamped in memory only (documented). | holds (argument; no `MemMirrorsDb` counterexample in any explored state, no complete run; section 3) |
| I5 | Within one generation the committed cursor never decreases. | `MAX(old, new)` for non-absolute writes. | An absolute (restarted) write of an older parse of the same generation committing after a newer one. | **violated** (D2) |
| I6 | A keyed record (native uuid, synthetic `<family>-<session>-<offset>`, Omp id) is stored at most once per session. | `idx_entries_session_uuid*` + `INSERT OR IGNORE`; replay consumes stored content. | `appendOffsetCollision` assigning a fresh uuid to a record that is already stored; replay keys that differ for the same record because a parser stamped batch-dependent fields into `raw`. | **violated** (D2, D3c, D6) |
| I7 | A record without a uuid is stored at most once. | `ingestClaudeOnce` skips lines at or below the published cursor. Nothing in `writeParsedFile`. | Two readers covering the same byte range: `IngestAll` vs the watcher, or two cursors for one file. | **violated** (D3b; Codex overlap test) |
| I8 | Each physical transcript has exactly one cursor. | Nothing: cursors are keyed by path spelling. | The walk spelling (unresolved) and the watcher spelling (`EvalSymlinks`) differ under a symlinked parent. | **violated** (D3b) |
| I9 | Every complete line of a file under a configured root is eventually indexed when the file only grows. | Watcher events; the safety poll for known paths whose size passed the cursor; `IngestAll` at each start. | A root that is itself a symlink (the walk never descends); an unknown path whose events were all dropped (poll knows only cursor keys); poll starvation by ≥500 hot paths. | **violated** (D3a, D12); dropped-event loss: mechanism confirmed, frequency unknown (U1); starvation needs ≥500 hot paths (U2); Windows new-month directories (U10) |
| I10 | After a rotation, truncation or in-place rewrite, every complete line of the new content is eventually indexed, and the session is tagged. | `jsonlResume` (inode, size, fingerprint, prefix), `snapshot.check`, restart with replay. | Same size and mtime with the same or unknown inode (🎯T204 gap); a change past the 64 KiB prefix window; a truncation or same-size rewrite with no event (poll nominates growth only); the D1 race. | **violated** (D1); gaps confirmed |
| I11 | Within a session, message ids increase in file order for appended lines. | One writer at a time; lines inserted in scan order. | Duplicates (D2, D3) land at the end; a rewrite's new lines land after all old ones (by design, 🎯T68.6). | holds for appends without D2/D3 (argument) |
| I12 | Every line of one file is stored under one session id, whatever the batch boundary. | Parser-specific: Claude stem; Codex filename uuid, overridden by a `session_meta` id seen in the batch; Grok `summary.json` id or directory. | A Codex tail batch that does not contain `session_meta` falls back to the filename id. | violated only when the header id differs from the filename id (Codex test; no evidence that real rollouts differ; U3) |
| I13 | A line's stored timestamp is a function of the line, not of the batch boundary or the ingest time. | Each parser reads the record's own timestamp. | Missing timestamp → `time.Now()` (Claude, Codex, Grok); Cursor assistant lines inherit the previous user line's tag in a full read but the file mtime in a tail read; Cursor `(UTC+10)` offsets are dropped. | **violated** (D7, D8) |
| I14 | Session attributes taken from a header (subagent, model) do not depend on the batch boundary. | Nothing: parsers keep header state per call. | A Codex tail batch without `session_meta` / `turn_context`. | **violated** (D5) |
| I15 | A failed file in a batch rolls back alone and is retried; the others commit. | `SAVEPOINT ingest_file` per file; `queueIngestRetry`. | The self-tool-use cache is cleared for the whole batch (acknowledged in a comment); harmless. | holds (argument; 🎯T208 tests) |

### Query

| # | Invariant | Maintained by | How it can break | Status |
|---|---|---|---|---|
| Q1 | Every search hit names a row that exists, and its displayed title, body and session are that row's. | Per-corpus hydration by rowid. | The message channel of `UnifiedSearch` passes compaction and vault results from `SearchExcluding` on as message ids. | **violated** (D4) |
| Q2 | A committed, non-noise message that matches is returned unless `limit` better hits exist. | FTS triggers on insert; filters inside the FTS query before `LIMIT`. | Stale FTS rowids (rows deleted after a stem batch was read) count towards `LIMIT` when no filter is on, then are dropped. | violated under a race (D9) |
| Q3 | A deleted or noise message is not returned. | Explicit FTS `delete` commands on every update/delete path. | The stem backfill writes rows read before a delete or a noise flip; `DedupeEntries` leaves `tool_outputs` rows of deleted messages. | violated under a race (D9); orphan tool output (D10) |
| Q4 | A session whose source file was removed stays searchable and is tagged `deleted_at`. | Ingest never deletes; `ReconcileSourceState` tags. | — | holds (Codex test re-run, section 8) |


## 3. Models and checks

### The model

`ingest-invariants-2026-11-22/model/MnemoIngest.tla` models one transcript path end to end. A
line is one unit and an offset is a line count; a record id (rid) is a line's content identity,
so the same rid in two generations is the same record. The file can be appended to, renamed over
(a copy of the same records, the same plus one, or the same with its first record replaced),
truncated in place, or rewritten in place at the same size (optionally keeping mtime: the 🎯T204
gap). Actors:

| Model | Code |
|---|---|
| `Decide(a)` = `Resume(k)` | `jsonlResume` (`jsonl_lines.go:143`), including inode stamping |
| `Parse(a)` snapshot (inode, size, mtime, content) | `scanJSONL` bounded by the size at open |
| `Write(a)`, one atomic step | the writer transaction on the single connection: `checkJSONLResume`, replay (`loadTranscriptReplay`/`next`/`allocate`), `INSERT OR IGNORE` on the family's key, `appendOffsetCollision`, `tagSourceStatus`, `putIngestCursor` with `snapshot.check`, `Commit`, `commitIngest` publication |
| `W1` (and `W2` with `Alias`) | `Watch` → debouncer (one callback per key in flight, a dirty bit re-runs once) → `ingestFile`. The Claude family parses inside the transaction and skips lines at or below the cursor read after BEGIN (`ingestClaudeOnce`); other families parse, then write (`ingestParsedOnce`); a replaced file is retried once from 0, then queued |
| `Poll(k)` | `safetyPoll`/`PollTracker`: known keys only, nominated on retry or `size > cursor` |
| `B` | `IngestAll`: walk-time decision, worker parse, batch write (`writeParsedFile`); a failed write queues a retry |
| `Crash`, `Restart` | process death; `New` reloads `ingest_state` (no inode); `IngestAll` runs again |

Record keys follow the family: `Family = "claude"` keys by native uuid (or none, for rids in
`Anon`), `Family = "offset"` keys by line position (Codex/Grok/Cursor/Omp without id). `Alias =
TRUE` gives the file two keys (walk spelling `P2` for `IngestAll` and the poll, resolved spelling
`P1` for the watcher). `Fixes` switches on candidate fixes, so each finding can be patched out to
look past it:

- `"stale"`: after taking the connection, a non-restarted read is re-anchored at the published
  cursor (start ≤ cursor, file not shorter than it, inode and prefix equal, no start-0 shortcut;
  lines at or below it skipped by every writer; the collision test uses the re-anchored start).
- `"regress"`: a restarted write uses `MAX` when the stored generation is still the file (the
  file's first `min(stored offset, window)` lines equal the stored prefix), as
  `fixes/fix-d2-regress.patch`.
- `"collide"`: `appendOffsetCollision` first skips a record whose content is already stored.

Properties: `NoDuplicate` (I6/I7), `CursorSound` (I3), `MemMirrorsDb` (I4), `NoLossWhenQuiet`
(I9/I10: when no actor, event, retry or poll nomination is pending, every line of the file is
stored), and the action property `CursorMonotonic` (I5: while the stored and the new cursor both
belong to the file's current generation, tracked by a ghost epoch, the cursor never decreases;
rounds 1-2 and the first round-3 run used an earlier form that compared any two cursors of the
same epoch).

Bounds: 3 records, 3 file mutations (2 with `Alias`), 1 crash, prefix window 9 lines (larger than
any file, so the 64 KiB gap is off) except `PrefixWindow`. No symmetry: rids carry positions.
Checked with TLC 2026.02.28, `-workers 2`, BFS. `model/gen_cfgs.py` writes the configurations;
`model/trace_diff.py` prints a counterexample as per-step changes. Abstractions to keep in mind:
partial lines are not modelled (🎯T203 is covered by tests), the Claude watcher's mid-stream
commits are folded into one commit, and one file and one session are modelled.

### Results

TLC stops at the first violation, so each finding was patched out in the model (`Fixes`) to look
past it. Traces are in `results/tlc-round*/`, printed as per-step changes.

*Round 1* (first model): `Claude` and `Offset` gave D1 forms 1 and 2 (9 and 10 steps); patching
only the start-0 shortcut (`ClaudeZ`, `OffsetZ`, configurations since superseded) gave D1 form 3
(15 and 16 steps). Re-reading the model then showed `SnapOK` compared prefixes of different
lengths when the file had grown, which wrongly failed any stale write after growth and so hid D2.
The four traces involve no growth between a failing actor's parse and its write, so they are
traces of the corrected model too; forms 1 and 2 are reproduced in Go.

*Round 2* (corrected `SnapOK`; rotation can also replace the first record; inode stamped only for
a cursor above 0; `IngestAll` re-parses at once from 0 when the file got shorter, as the worker
does):

| Config | Result | Distinct states | Depth | Time |
|---|---|---|---|---|
| `Claude` | CursorSound violated (D1) | 20,583 | trace 9 | 13 s |
| `Offset` | CursorSound violated (D1) | 38,906 | trace 10 | 16 s |
| `ClaudeS` ("stale") | CursorMonotonic violated (D2, `IngestAll` stale) | 236,510 | trace 14 | 1 min 9 s |
| `OffsetS` ("stale") | CursorMonotonic violated (D2, watcher retry stale) | 172,986 | trace 13 | 40 s |

The first version of the `"regress"` fix (stored prefix compared with the *snapshot*) still failed
`CursorMonotonic` in every configuration that used it: the condition is false exactly when the
stale snapshot is the shorter one. That fix was corrected (section 4, D2) and the remaining
configurations re-run as round 3.

*Round 3* (the corrected `"regress"` fix, then `CursorMonotonic` refined to compare only cursors
of the file's current generation): `ClaudeSR` found one more stale-write trace, a restarted parse
of an empty file landing after the file had been rewritten (section 4, D2;
`results/tlc-round3/ClaudeSR.trace.txt`, copied by hand because the raw output stayed on the
volume). With
the other fixes that write is harmless (the next read indexes the new record), so the property was
refined rather than another fix added.

*Not completed.* The re-run of every configuration under the refined property (`ClaudeS`,
`OffsetS`, `ClaudeSR`, `OffsetSR`, `OffsetSRC`, `ClaudeAnonSR`, `OffsetAlias`, `ClaudeAnonAlias`,
`DropEvents`, `KeepMtime`, `PrefixWindow`) was queued behind other sessions' jobs and then
cancelled when the scratch volume holding TLC and its state stopped answering. So no
configuration with all fixes applied has been checked to completion: the model shows each defect
and that each fix removes the counterexample TLC found first, not that the fixes together are
sufficient. `MemMirrorsDb` and `NoDuplicate` were never the first violation in any run (no
counterexample found within the explored states), which is weaker than a complete run.


## 4. Confirmed defects

Most severe first. Each title is the desired state. "Repro" names the test
under `docs/analysis/ingest-invariants-2026-11-22/` and its observed output
(saved in `results/`); every repro asserts the desired state and fails on
`61357ee`. Tests from the Codex run are marked *(Codex)*: kept after
re-running them (section 8).

The "smallest fix" for D1, D2, D3, D4 and D6 is also written as a diff under `fixes/` (never
applied to the tree; `run.go -patch` overlays it on sandbox copies). Their validation run, against
these reproductions and the existing ingest tests, was stopped by the volume outage: they are
unvalidated sketches.

### D4. A unified-search hit shows the row it names — high

*Why high:* on the default MCP search path (`mnemo_search` → `UnifiedSearchOpts`, message corpus
in the default set), every hit that comes from a compaction summary is displayed with the body,
role, session and timestamp of an unrelated message, and a vault hit is displayed empty. Content
from one session is presented as another session's. Compactions are produced continuously, and
their ids (1…N) always collide with existing message ids.

*Mechanism.* `SearchExcluding` appends compaction results with `MessageID` set to the compaction
id (`store.go:5275`) and vault results with `MessageID = -docID` (`store.go:5329`). The message
channel of `UnifiedSearchOpts` turns every result into `scored{id: int64(m.MessageID)}`
(`search_unified.go:236`), and `hydrateHits` looks the id up in `messages` by rowid
(`search_unified.go:446-505`), so Title/Body/Meta/TS come from message *N* while the nested
`Message` still says compaction. `enrichWithSegments` attaches message *N*'s topic span too. The
MCP renderer prints Title, Meta and Body (`internal/tools/search_unified.go:88-107`).

*Repro.* `codex-2026-11-21/query_test.go.txt` `TestAnalysisQueryCompactionIdentity` *(Codex)*:
`hit={Kind:message ID:1 Title:user Body:unrelated private material Meta:unrelated-session …}`,
`nested={SessionID:compacted-session Role:compaction Text:uniqueneedle conclusion}`.

*Smallest fix.* In the message channel, skip results whose `Role` is `compaction` or `vault`
(`search_unified.go:234`), and give compactions their own corpus kind so they are hydrated from
`compactions`. Cost: one corpus entry and a hydrate SQL; the `SearchExcluding` path is unchanged.

### D3. Every configured root is walked and keyed by one canonical spelling — medium

*Why medium:* configuration-dependent (a symlinked `~/.claude`, `~/.codex`, `projects` directory
or `extra_project_dirs` entry, as dotfile managers such as stow create), but systematic for an
affected user: catch-up loss, double reads, duplicate rows.

*Mechanism.* `projectDirs()` returns the configured paths as given (`store.go:577`), and
`IngestAll` walks them with `filepath.Walk` (`store.go:3885`, and the same pattern for the other
four families). The watcher resolves roots with `EvalSymlinks` (`fswatch/watch.go`,
`normalizeRoots`) and canonicalises every event path (`store.go:4953`). Cursors are keyed by the
path string.

- *(a) Root is a symlink.* `filepath.Walk` `lstat`s the root, sees a symlink, and does not descend:
  the startup catch-up indexes nothing under that root. Files are picked up only when written
  again. Repro `TestIngestAnalysisSymlinkRootStartupWalk`: `indexed 0 records, want 1`.
- *(b) A parent is a symlink.* The walk keys the cursor by the link spelling, the watcher by the
  resolved one: one file, two cursors, each read independently; the watcher's key starts at 0, so
  the whole file is read again and every record without a uuid is stored twice. Repro
  `TestIngestAnalysisSymlinkParentTwoCursors` (real `IngestAll` + real `Watch` on FSEvents):
  `one transcript has 2 cursors`, `anonymous summary record stored 2 times`.
- *(c)* With (b), once a session carries `rewritten_at`, each append is stored twice for
  offset-keyed families (the second key's read starts at its own cursor; `appendOffsetCollision`
  treats the record the first key stored as a new line). Repro
  `TestIngestAnalysisSymlinkParentDuplicatesCodexAppends`: `append stored 2 times`.

An existing test already meets (b) and tolerates it: `TestSafetyPollRecoversSilentAppend`
(`watch_ingest_test.go:158`, "Offsets may use a non-EvalSymlinks spelling").

*Smallest fix.* Resolve each root once with `EvalSymlinks` where roots are set (`SetCodexRoots`,
`New`, `SetExtraProjectDirs`, …) and walk the resolved root, so every key has the watcher's spelling.

### D5. A Codex tail batch keeps the session's header attributes — medium

*Why medium:* on the normal watcher path. Every tail batch that starts after the turn's
`turn_context` line stores its entries (including the synthetic `[codex tokens]` usage entries)
with no model, so Codex usage cannot be attributed to a model for those turns. A batch that holds
only the `session_meta` header (the watcher reads 300 ms after the first write) loses the subagent
flag for the whole session, which is then classified `interactive` and enters the default search;
how often a subagent's header and first message are split across batches was not measured.

*Mechanism.* `parseCodexFile` keeps `isSubagent`, `currentModel` and the header id in locals of one
call (`codex.go:154-160`); a batch that does not contain `session_meta`/`turn_context` sets
`project = codexProject(cwd)` instead of `subagents` (`codex.go:336`) and stamps no model. The
first batch that inserts a message fixes `session_summary.session_type` (schema trigger
`messages_ai`). The same applies to the session id when the header id differs from the file name
(U3). `parseOmpFile` has the same shape by reading: `project` and the stamped model come from the
`session` and `model_change` records only when they are in the batch (`omp.go:155-181`).

*Repro* *(Codex)* `providers_test.go.txt`: `TestAnalysisCodexHeaderOnlyBatchRetainsSubagent`
(`header source=subagent; indexed session_type=interactive`), `TestAnalysisCodexTailKeepsModel`
(`tail stored model="" … full parse model="synthetic-model"`).

*Smallest fix.* Persist the header state per session (it already reaches `session_meta`: read
`source`/`project`/model back from `session_meta` when a batch has no header), or parse the first
line of the file on a tail read.

### D1. A resume decision is re-validated against what other writers committed since — medium-low

*Why medium-low:* the loss is permanent, silent and conceals itself (the cursor adopts the new
file's fingerprint, so neither a later read, the startup walk nor `SourceDrift` will look again),
but it needs `IngestAll` and the watcher on the same transcript during startup catch-up and a
rewrite or truncation inside that window. The producers mostly append; a sync client that
replaces files (a synced `~/.claude`) would make it common.

*Mechanism.* A reader decides its offset from the published cursor (`jsonlResume`) before it holds
the writer connection; another writer can commit in between. Three forms, all found by TLC and
mapped to code:

1. *Watcher, Claude, from byte 0* (TLC `Claude.cfg`, 9 steps). The file is unknown, so the
   watcher's decision is "offset 0". `IngestAll` commits first; the file is then rewritten in
   place. `ingestClaudeOnce` reads `alreadyIndexed` after BEGIN (`store.go:7597`) and skips every
   line at or below it *before* any generation check (`store.go:7717`); the final
   `checkJSONLResume` returns at once because the read started at 0 (`jsonl_lines.go:337`).
   `putIngestCursor` then stores the rewritten file's prefix hash, size and mtime
   (`jsonl_lines.go:440-452`, `excluded.offset >= offset` with equal offsets).
2. *Batch writer, offset-keyed family, from byte 0* (TLC `Offset.cfg`, 10 steps). `IngestAll`'s
   walk queued the unknown file from 0; the watcher indexes it; it is rewritten in place; the
   worker parses the rewritten file and `writeParsedFile` writes it as a first read. Every
   synthetic uuid `codex-<session>-<offset>` is already held by the old record at that offset, so
   `INSERT OR IGNORE` drops the new record (`store.go:4593`), `appendOffsetCollision` does not fire
   because the cursor is not at the read's start (`jsonl_lines.go:689-694`), and the fingerprint is
   replaced.
3. *A decision older than a restarted generation* (TLC `ClaudeZ`/`OffsetZ` runs, which patch only
   the start-0 shortcut, 15-16 steps). The watcher decided "resume at O"; the file was truncated
   and `IngestAll` committed the truncated generation's shorter cursor; the file regrew. The
   prefix comparison in `checkJSONLResume` covers only `min(published offset, 64 KiB)` bytes, so
   it passes, and the read starts at O, above the published cursor: the regrown bytes below O are
   never read. The offset-keyed variant drops a regrown line whose synthetic key matches an old
   line because the read started below the cursor.

*Repro.* `repro/ingest_test.go.txt` `TestIngestAnalysisZeroOffsetWatchSkipsRewriteClaude` (real
`ingestFile` parked on the writer connection; output: `rewritten record indexed 0 times … recorded_mtime
now equals the file's: true … SourceDrift (rewritten=0)`) and
`TestIngestAnalysisZeroOffsetBatchDropsRewriteCodex` (`rewritten Codex record indexed 0 times`).
Form 1 also reproduces through the unmodified entry points, `IngestAll()` and the watcher's
`ingestFile`, with only the `openTranscript` test seam used to order them:
`TestIngestAnalysisZeroOffsetRealIngestAllClaude` (`rewritten record indexed 0 times through
IngestAll + watcher … drift rewritten=0`, `results/repro-real-ingestall-v2.txt`). Form 3 is shown
by the TLC traces only.

*Smallest fix.* After taking the writer connection, re-anchor every non-restarted read at the
published cursor: require `snapshot.start <= offsets[path]` and `size >= offsets[path]`, compare
inode and the prefix of `min(offsets[path], 64 KiB)` with no shortcut for start 0, and skip lines
at or below `offsets[path]` in `writeParsedFile` as `ingestClaudeOnce` already does; compare
`appendOffsetCollision`'s cursor with the re-anchored start. A failed check should make the
caller decide again (a new error that `ingestParsed`/`ingestFile` and the batch writer's retry
queue treat as "re-run `jsonlResume`"); returning `errTranscriptReplaced` also works but restarts
from 0 and tags the session `rewritten_at` when nothing was rewritten. This is the model's
`"stale"` fix: with it, the first counterexample TLC finds is no longer a `CursorSound` one but
D2 (section 3, round 2). `fixes/fix-d1-stale-decision.patch` is the re-validation half, via
`errTranscriptReplaced`; its run against the reproductions and the existing ingest tests was
stopped by the volume outage, so it is unvalidated.

### D2. A stale restarted batch never moves the cursor back, and a re-read never duplicates a stored record — medium-low

*Why medium-low:* creates permanent, searchable duplicate messages that `DedupeEntries` cannot remove
(the copy carries a fresh `mnemo-replay:` uuid, so it is not in a `(session_id, uuid)` group), for
Codex, Grok, Cursor and Omp records without a native id. Needs a transcript whose first 64 KiB changed (or that
shrank) while the daemon was down, and an append during the catch-up.

*Mechanism* (repro below; section 3 gives the TLC runs). `IngestAll`'s walk and the watcher both
decide "restarted" for a replaced file. The worker parses the replacement; the producer appends;
the watcher reads the whole replacement and commits an absolute cursor at the new end. The batch
writer then writes its older parse, also absolute (`writeParsedFile` passes `pf.restarted`,
`store.go:4735`; `putIngestCursor` replaces the offset, `jsonl_lines.go:440`; `commitIngest`
publishes it, `store.go:4424`). The cursor moves back over records already stored. The next read
starts at the regressed cursor; each record's synthetic uuid is taken, and because the cursor
equals the read's start and the session carries `rewritten_at`, `appendOffsetCollision`
(`jsonl_lines.go:678`) calls `allocate`, which checks only uuid occupancy, not content
(`jsonl_lines.go:647`), and the record is stored again.

The stale absolute writer need not be `IngestAll`: TLC (`OffsetS`, 13 steps,
`results/tlc-round2/OffsetS.trace.txt`) finds the same regression when the watcher's own
`ingestParsed` retry from 0 (after a rotation made its first write fail) parses the replacement,
`IngestAll` commits a longer read, and the watcher's retry then commits absolute. For the Claude
family (`ClaudeS`, 14 steps) the cursor regresses but no message is duplicated (native uuids); the
re-read costs time and duplicates only records without a uuid. A stale restarted parse of an *empty* file
is never rejected: `snapshot.check` has no prefix to compare and returns early
(`jsonl_lines.go:377`), so it can reset the cursor to 0 after the file has grown and been rewritten
(round 3 found this with the other fixes applied, where the next read then indexes the new record
correctly; without the `"collide"` fix the re-read from 0 of a tagged offset-keyed session stores
again every line whose offset key is already taken, by the mechanism the repro shows).

*Repro.* `TestIngestAnalysisStaleRestartedBatchRegressesCursor`: `cursor moved back from 496 to 328
for the same generation`, `appended record stored 2 times, want 1`. It calls the functions `IngestAll`
uses, in the trace's order. A version through the unmodified `IngestAll()`
(`TestIngestAnalysisStaleRestartedRealIngestAll`) did not reach the interleaving under this
machine's load: `runWriter` committed before the watcher had parked on the connection, and the
test reports that (`results/repro-real-ingestall-v2.txt`); its corrected orchestration was not
run before the volume outage.

*Smallest fix.* Two lines of defence, either suffices for the duplicate: (a) an absolute write
uses `MAX` when the stored generation is still the file: the file is the snapshot's inode, at least
as long as the stored offset, and its first `min(stored offset, 64 KiB)` bytes hash to the stored
prefix (model fix `"regress"`; `fixes/fix-d2-regress.patch`). A first version compared the stored
prefix with the *snapshot* and required the stored offset to fit inside it; TLC showed that
condition is false in exactly the D2 case, because the stale snapshot is the shorter one. (b) In
the collision path, consult `appendReplay.counts[key]` and skip a record whose content is already
stored (model fix `"collide"`; `fixes/fix-d2-collide.patch`).

### D12. A dropped-events notice from FSEvents leads to a rescan — medium-low

*Why medium-low:* only matters after an event overflow, but that is exactly when it is needed: a
transcript created during the overflow is not indexed until the daemon restarts or the file is
written again (the safety poll knows only paths that already have a cursor).

*Mechanism.* `loop` maps `MustScanSubDirs` to `OpWrite` for the directory path
(`fswatch/watch_darwin.go:75-80`) and then filters it through `Interest`, which accepts only
transcript file names (`watch_darwin.go:83`, `filter.go`). Even if it got through, `Store.Watch`
acts only on `.jsonl`/`store.db` paths.

*Repro.* `repro/fswatch_rescan_test.go.txt`: `MustScanSubDirs … was not delivered; only 1 file
event(s) were`.

*Smallest fix.* Deliver the directory event, and in `Store.Watch` walk that directory and enqueue
its transcripts (bounded, debounced).

### D7. A Cursor record's timestamp does not depend on where the batch starts — low-medium

*Mechanism.* `parseCursorFile` gives an untimed line the last user line's `<timestamp>` seen *in
this batch*, starting from the file's mtime (`cursor.go:149-182`). A tail batch starting at an
assistant line stamps it with the file's current mtime. Same pattern in `parseOmpFile`
(`omp.go:148`).

*Repro* *(Codex)* `TestAnalysisCursorTimestampIndependentOfBatch`: `full=2026-04-01T10:00:00Z
tail=2026-04-01T12:00:00Z`.

*Smallest fix.* Read back the session's last stored timestamp (or the previous line's) when a batch
does not start at 0.

### D8. A Cursor `(UTC+10)` timestamp keeps its offset — low-medium

*Mechanism.* `cursorParseTimestamp` strips the parenthesised zone and parses the rest as UTC
(`cursor.go:443-449`): every such time is off by the zone offset.

*Repro* *(Codex)* `TestAnalysisCursorUTCOffsetPreserved`: `got=2026-04-01T20:00:00Z
want=2026-04-01T10:00:00Z`.

*Smallest fix.* Parse the `(UTC±h[:mm])` suffix into a fixed zone before `time.Parse` with
`time.ParseInLocation`.

### D6. A rotated Omp transcript does not duplicate records first read without model context — low

*Mechanism.* `enrichOmpRaw` stamps the batch's model into `raw` (`omp.go:410`); `replayRecord`
drops stamped models for Grok, Cursor and Codex but not Omp (`jsonl_lines.go:612`), so a replay key
differs from the stored one for a record first read in a tail batch, and the record is stored again
under a `mnemo-replay:` uuid.

*Repro* *(Codex)* `TestAnalysisOmpReplayDoesNotDuplicateAfterModelContext`: `before=1 after inode
replacement=2`.

*Smallest fix.* Add `"omp"` to the `dropStampedModel` sources in `replayRecord`.

### D9. The stemmed index holds only rows that exist and are not noise — low

*Why low:* a race inside the one-time 🎯T197 backfill. `stem-backfill` and `self-noise-backfill`
are sibling startup phases (`store.go:1690-1735`) that run together on an upgrade boot, and a
user-run `DedupeEntries` can overlap it too.

*Mechanism.* `readStemBatch` reads rows on the read pool; `writeStemBatch` later inserts those
values in a separate write transaction, checking only that the stem docsize row is absent
(`stem.go:521-601`). A row deleted or flipped to noise in between is written as it was: a deleted
row's posting counts towards `LIMIT` when no session filter is on and is then dropped (a committed
match is missed), and a noise row becomes searchable. (A Cursor blob refresh in the same window is
safe: `refreshSidecarMessage` inserts the stem row itself, so the backfill's docsize probe then
skips it.)

*Repro* *(Codex)* `query_test.go.txt`: `TestAnalysisQueryStemDeletedCandidateHidesCommittedRow`
(`committed_matching_rows=1 … stem_hits=2 limit_one_search_hits=0`), `TestAnalysisQueryStemNoiseRace`
(`noise=1 legacy_hits=0 stem_hits=1 search_hits=1`). Both drive the real functions in the racing
order.

*Smallest fix.* Insert from the content table inside the write transaction:
`INSERT INTO messages_fts_stem(rowid, …) SELECT id, … FROM messages_v WHERE id = ? AND is_noise = 0`.

### D10. Removing a duplicate message removes its persisted tool output — low

*Mechanism.* `dedupeDeleteBatch` deletes messages and entries and their FTS rows but not
`tool_outputs` (`dedupe.go:160-210`); the orphan stays in `tool_outputs_fts` and is returned by the
`tool_output` corpus with `msg:<deleted id>`.

*Repro* *(Codex)* `TestAnalysisQueryDedupeToolOutput`.

*Smallest fix.* `DELETE FROM tool_outputs WHERE message_id IN (SELECT id FROM messages WHERE entry_id = ?)`
before the message delete (the `tool_outputs_ad` triggers maintain both FTS tables).


## 5. Design findings

Not defects on their own; each is the condition several defects grew from, or a cost.

**F1. Two write paths keep different invariants (most important).** `ingestClaudeOnce`
(`store.go:7543`) writes inside its scan, commits every 200 ms, and re-anchors at the cursor it
reads after BEGIN; `writeParsedFile` (`store.go:4537`, used by `IngestAll` for every family and by
the watcher for five of six families) parses first, writes later, does not re-anchor, and relies on
`appendOffsetCollision`. D1 forms 2-3 and D2 live in that difference, and the Codex overlap test
(anonymous record stored twice) is the same gap. *Change:* one write routine that takes the
connection, re-reads the published cursor and generation, re-anchors or restarts, and only then
inserts; `ingestClaudeOnce` keeps its chunked commits by feeding it chunks. *Cost:* a refactor of
~250 lines in one package; the existing 🎯T203-T209 tests cover the behaviour it must keep.

**F2. Record identity is derived from byte offsets for four families (important).** Codex, Grok,
Cursor and Omp-without-id records are keyed `<family>-<session>-<offset>`, so identity is a
property of the file's layout, not of the record. Every rewrite therefore needs the replay
multiset, a collision heuristic keyed to a sticky status tag (F4), and per-family exceptions for
fields the parser stamps (D6). *Change:* key new synthetic records by content: SHA-256 of the raw
line plus its occurrence index in the session. Replay then reduces to `INSERT OR IGNORE`, and
`appendOffsetCollision` can go. *Cost:* new keys for new rows only (old rows keep theirs; the
append-only schema is untouched); a migration of the replay code; tests for repeated identical
lines.

**F3. Default search hides sessions run in worktrees (important for this owner).**
`session_summary.session_type` is set by the first message's `project` (`project LIKE
'%worktrees%'` → `worktree`, schema trigger `messages_ai`), and every search defaults to
`interactive`. A Claude session started in `~/.t3/worktrees/<repo>/<branch>` has a project
directory containing `worktrees`, so its messages are absent from default results; the same work
through Codex (project = repo name) is present. Repro
`TestIngestAnalysisWorktreeSessionsHiddenByDefault`: `default hits=0 all hits=1`. The behaviour is
documented in the tool schema, so this is a design finding, but on this machine most Claude
sessions run in T3 worktrees. *Change:* classify from `session_meta` (a cwd inside a linked git
worktree) for every family, and default to all session types except `subagent`/`ephemeral`.
*Cost:* a trigger body change (allowed by the schema policy) and a reclassification pass.

**F4. An informational tag is control state.** `source_status` (`rewritten_at`, `truncated_at`)
is documented as informational, never cleared, and also written asynchronously by
`ReconcileSourceState`; yet `appendOffsetCollision` changes insert behaviour for the rest of the
session's life when it is set. *Change:* decide collisions from the ingest generation (stored
prefix hash versus the snapshot's), not from the tag. *Cost:* small, once F1 exists.

**F5. Cursors are keyed by path spelling, and only the watcher canonicalises.** The root cause of
D3. *Change:* canonicalise roots once where they are set, and assert in a test that `IngestAll`
and `Watch` produce the same key under a symlinked parent. *Cost:* small.

**F6. The safety poll recovers growth only.** It probes known keys and nominates `size > cursor`
(`store.go:5151`); a truncation, a same-size rewrite or a new file with no event waits for the next
start, and D12 drops FSEvents' own rescan request. The probe already pays a `stat`; comparing the
recorded size+mtime fingerprint would cover truncations and rewrites at no extra cost. Cold-path
latency is `known keys / 500` ticks (100,000 keys: about 17 minutes), and every tick sorts all keys
(`fswatch/poll.go:152-164`).

**F7. Tests that cannot see concurrency, and one that tolerates a defect.** No test runs
`IngestAll` and the watcher on one file; the resume tests drive one reader at a time (the T209
fix `b8c2f5b` closed one stale-writer case in `ingestClaudeOnce` with a synthetic interleaving,
not the batch path). `TestHitsResolveToTheirOwnRows` checks message, doc and commit hits but no
compaction or vault result, which is where the message channel mixes id spaces (D4).
`TestSafetyPollRecoversSilentAppend` accepts "some path stated" because the offsets use a
different spelling (`watch_ingest_test.go:158`): it meets D3b and passes. On macOS every
`t.TempDir()` is under `/var` → `/private/var`, so every Watch-based test runs with two cursor
spellings. *Change:* the parking technique of `TestIngestAnalysisZeroOffsetWatchSkipsRewriteClaude`
(hold the writer connection, wait for the other reader to park on it) turns each TLC trace into a
regression test.

**F8. Errors turned into success on the write path.** The `session_meta` upsert result is
discarded in both write paths (`store.go:4680`, `store.go:7781`), `session_chains` inserts are
`_, _ =` (`store.go:4698`, `4712`), a tool-output insert failure is logged and the offset still
advances (`store.go:4654`), `RowsAffected` errors are ignored in the Claude path (`store.go:7646`),
and `backfillSessionMeta` ignores `Begin`/`Prepare`/`Exec` errors (`store.go:7210`). Because a
consumed byte range is never re-read, a lost metadata write is permanent. *Change:* return them,
as 🎯T208 did for row inserts.

**F9. The batch writer holds the only writer connection while it waits on its channel.**
`runWriter` begins the next transaction immediately after each commit and commits only when a
parsed file arrives after 200 ms (`store.go:4439-4520`); during a slow parse the watcher cannot
write at all. Liveness only. *Change:* commit when the channel is empty, or begin lazily.


## 6. Query side

**Can a search return a line from a session that was removed?** Sessions are never removed: a
deleted source is tagged `deleted_at` and stays searchable by design (Q4, re-run Codex test). The
only row deletions are `DedupeEntries` and phantom `session_meta` rows. What a search can return
that it should not:

- a line from an *unrelated* session, displayed as a compaction hit (D4): the real defect on this
  side;
- the persisted tool output of a message `DedupeEntries` deleted (D10);
- a message flipped to noise during the stem backfill (D9).

**Can it miss a committed line?** Yes:

- the stemmed index can hold postings for rows deleted after the backfill read them; with no
  session filter, those count towards `LIMIT` and are then dropped (D9);
- a raw hit covered by a matched compaction span is suppressed in favour of the summary
  (`store.go:5288`), and through `UnifiedSearch` that summary is displayed as an unrelated message
  (D4): the reader sees neither;
- by default, every Claude session run in a directory containing `worktrees` (F3);
- the inverse of D5: a Codex subagent session misclassified `interactive` *adds* noise to the
  default results.

The FTS filters themselves (`filterClause`, `ftsquery.go:156`) run before `LIMIT` and inside the
query, so a filtered search does not drop rows after the fact (🎯T196 holds), and stale rowids
are excluded whenever a filter is on.


## 7. Unconfirmed suspicions

- **U1. A new transcript whose every event is dropped is not indexed until restart.** The poll
  knows only paths with a cursor (re-run Codex test `TestAnalysisPollMissesRewritesAndUnknown`:
  10 polls, 0 nominations for an unknown file and for same-size and shorter rewrites). The
  mechanism is confirmed; how often FSEvents or the 256-slot channel (`watch_darwin.go:90`)
  actually drops events was not measured.
- **U2. Poll starvation.** With ≥500 paths in the hot set (live ∪ recent ∪ incomplete), the
  round-robin never reaches a cold path (Codex probe `codex-2026-11-21/poll_probe.go.txt`, re-run
  below). Needs ≥500 open sessions, recent events or permanently partial files; not realistic now.
- **U3. A Codex header id that differs from the file name splits the session** (Codex test
  `TestAnalysisCodexHeaderIDStableOnTail`). No evidence that real rollouts differ.
- **U4. A Cursor tool result present in both the JSONL transcript and `store.db` is stored twice**
  (Codex test `TestAnalysisCursorStoreDuplicateJSONLResult`). `docs/design/cursor-ingest.md:109`
  measured zero `tool_result` records in agent-transcript JSONL, so this needs a future format.
- **U5. Two Codex rollouts carrying the same `session_meta` id would collide on offset keys** and
  drop lines whose start offsets coincide. Not tested; Codex resume appends to the same file as far
  as I know.
- **U6. A crash between a Claude mid-stream commit and the final commit leaves `session_meta`
  unwritten** (it is upserted only in the final commit, `store.go:7781`); a later read takes the
  topic from a later message. By reading only.
- **U7. A producer that dies mid-line and a second writer that appends** produce one invalid line
  that loses both records. Inherent to JSONL; by reading only.
- **U9. Two daemons can ingest at once.** The background lease (`internal/upgrade/lease.go`)
  has a 2 s TTL and a 500 ms heartbeat; a holder stalled for more than 2 s while a second backend
  runs loses it, and nothing stops the loser's `Watch` or `IngestAll` (`startWorkers` checks
  `Held()` only when starting, `registry.go:557`). Acquisition is read, write, re-read, so two
  processes that both see an expired lease can each re-read their own write and both start
  workers before the next heartbeat. Each process keeps its own `Store.offsets`, so I4 fails
  across processes and every stale-decision race of D1/D2 applies. By reading; the stall needs a
  second backend (an upgrade handoff) and a 2 s pause, which this machine's load (one-minute load
  above 190 during this run) makes less unlikely than it sounds.
- **U10. On Windows, a directory created together with its parent gets no watch.** The fsnotify
  backend adds a watch for a directory when it sees that directory's `Create`
  (`fswatch/watch_other.go:118-140`), not for subdirectories that already exist by then. Codex
  creates `sessions/<YYYY>/<MM>/<DD>/` in one call, so on the first day of a month (and of a year)
  the day directory is never watched; its rollouts get no events, the poll knows no cursor for
  them, and they wait for the next start. Also: a file created in a new directory before the watch
  is added loses its `Create` (later writes are seen). By reading; Windows was not run here.
- **U8. A stale `store.db` parse can move its fingerprint back** (absolute writes for every
  `store.db`, `store.go:4735`); the next poll re-reads, so it should self-heal. Not tested.


## 8. Prior partial work (Codex, 2026-11-21)

The 16 files in `analysis-partials-2026-11-21/mnemo-filler_analysis-2026-11-21/` were read in full.
The three Go test files and the poll probe are copied unchanged under
`ingest-invariants-2026-11-22/codex-2026-11-21/` and were re-run against `61357ee` with this
directory's `run.go` (results: `results/codex-2026-11-21-rerun.txt`). Their convention differs
from mine: the `core` and `query` tests are *witness* tests (PASS = the defect reproduced), the
`providers` tests assert the desired state (FAIL = defect present).

| Codex test | Result on 61357ee | Kept? |
|---|---|---|
| `TestAnalysisPollMissesRewritesAndUnknown` | reproduced | kept → U1, F6 |
| `TestAnalysisRewritePastPrefix` | reproduced | kept: the documented 64 KiB gap (`jsonl_lines.go:22`) |
| `TestAnalysisOverlappingBatchDuplicatesAnonymous` | reproduced | kept → I7, F1 (realistic only for uuid-less record types such as `summary`; user/assistant records carry uuids) |
| `TestAnalysisReplayChangesOrder` | reproduced | kept → I11, by design (🎯T68.6) |
| `TestAnalysisCrashAtomicity` (subprocess `os.Exit` before/after `Commit`) | holds | kept → I2 |
| `TestAnalysisQueryStemDeletedCandidateHidesCommittedRow` | reproduced | kept → D9 |
| `TestAnalysisQueryCompactionIdentity` | reproduced | kept → D4 |
| `TestAnalysisQuerySourceRemoval` | holds | kept → Q4 |
| `TestAnalysisQueryStemNoiseRace` | reproduced | kept → D9 (phases checked: `stem-backfill` and `self-noise-backfill` are siblings) |
| `TestAnalysisQueryDedupeToolOutput` | reproduced | kept → D10 |
| `TestAnalysisCursorTimestampIndependentOfBatch` | defect present | kept → D7 |
| `TestAnalysisCursorUTCOffsetPreserved` | defect present | kept → D8 |
| `TestAnalysisCodexTailKeepsModel` | defect present | kept → D5 |
| `TestAnalysisCodexHeaderIDStableOnTail` | defect present | kept as U3 (inputs not seen in practice) |
| `TestAnalysisOmpReplayDoesNotDuplicateAfterModelContext` | defect present | kept → D6 |
| `TestAnalysisCursorStoreDuplicateJSONLResult` | defect present | kept as U4 (inputs not seen in practice) |
| `TestAnalysisCodexHeaderOnlyBatchRetainsSubagent` | defect present | kept → D5 |
| `poll_probe.go` | see U2 | kept → U2 |

Redone, not kept: the TLA+ files (`Ingest.tla`, `PollRecovery.tla`, `PollStarvation.tla` and
their configs). `Ingest.tla` models one immutable append-only file with a two-actor lock and
checks only that the cursor equals the committed prefix; it has no rotation, truncation, rewrite,
resume decision or replay, so it cannot reach D1 or D2. `PollStarvation.tla` assumes its
conclusion (`coldSeen` is set only when `ReserveColdSlot` is TRUE), and `PollRecovery.tla` encodes
the poll's growth-only rule as a guard and then checks it. `MnemoIngest.tla` replaces all three.
The two `run.go` runners are replaced by `ingest-invariants-2026-11-22/run.go`, which also points
every agent home and `TMPDIR` into the sandbox.


## 9. Coverage

**Read in full:** `internal/store/jsonl_lines.go`, `debouncer.go`, `dedupe.go`, `sourcerepair.go`,
`sourcetier.go`, `fileid_unix.go`, `fileid_other.go`, `fswatch/poll.go`, `fswatch/watch.go`,
`fswatch/watch_darwin.go`, `internal/upgrade/lease.go`; in `store.go`: `openDB`, the cursor load
and startup phases in `New`, `IngestAll`, `newWriterState`, `insertEntry`, `refreshSidecarEntry`,
`refreshSidecarMessage`, `insertMessage`, `commitIngest`, `runWriter`, `writeParsedFile`,
`parseFile`, `Watch`, `queueIngestRetry`, `safetyPoll`, `ingestJSONLPath`, `SearchExcluding`,
`ingestFile`, `ingestClaudeOnce`, `backfillSessionMeta`; the parse functions of `codex.go`,
`grok.go`, `cursor.go` (with its timestamp parser), `cursor_store.go` (fingerprint, caught-up,
adoption, parse head), `omp.go` (uuid); `search_unified.go` (channels, hydration, segments);
`ftsquery.go`; `stem.go` batch read/write; `schema.sql` (`ingest_state`, FTS tables, all
`messages`/`tool_outputs` triggers); `registry.go:startWorkers`; the lease wiring in `main.go`;
`internal/tools/search_unified.go`; `caller_session.go`; `AGENTS.md`/`CLAUDE.md` (the project's
`CLAUDE.md`), `~/.claude/go.md`, `~/.claude/tlaplus.md`, the mnemo section of
`defect-hunts-2026-11-20.md`, `docs/audits/mutation-audit-2026-11-20.md` (skimmed for what the
T209 tests cover), all 16 Codex partial files.

**Also read in full later:** `fswatch/watch_other.go`, `selfnoise.go`, the e2e transcript journey
(`internal/e2e/e2e_test.go`), `TestHitsResolveToTheirOwnRows`, `parseOmpFile`.

**Skimmed:** `compactions.go` and
`segments_compaction.go` (id spaces), `fswatch/filter.go`, `docs/design/grok-ingest.md`,
`docs/design/cursor-ingest.md`, the existing resume, watch and partial-line tests.

**Not reached:** the packer (`compress.go`, `compress_auto.go`) and its interplay with ingest
(`raw_z`/`uuid_m`, 🎯T170 is covered by its own tests), `tooloutputs.go` backfill, segmentation
(`segments*.go`, `streamseg`), images, mirrors, vault, federation, hours, the Cursor blob-refresh
path beyond its FTS maintenance, the compactor, the e2e suite,
`omp.go` beyond its uuid and timestamp. Windows was not run (only darwin/arm64 here); the inode is
unknown there, so every inode-based check in section 2 falls back to the prefix hash.

**Runs:** all test runs used `run.go` (private `GOCACHE`, `HOME`, `TMPDIR`, agent homes and
`MNEMO_HOME` under `scratch-root`; `GOPROXY=off`; `GOMAXPROCS=2`; `-p=1`) through Pueue. No
installed service, live database, real transcript or MCP tool was touched. No product code or
existing test was changed. The scratch directory
(`/Volumes/Storage/worktrees/mnemo-ingest-analysis-2026-11-22`: private build cache, TLC state,
raw outputs) could not be removed because that volume stopped answering; everything the report
cites was copied into `ingest-invariants-2026-11-22/results/` first, except the cancelled runs.
