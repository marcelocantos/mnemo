# Ingest invariants, 2026-11-22

Deep read-only analysis of the mnemo transcript ingest path at master
`61357ee`. Question: is every transcript line indexed exactly once, in
order, with the right session and timestamp, across file events, polling,
rotation, truncation, rewrites in place, concurrent writers, daemon
restarts and crashes mid-transaction? And on the query side: can a search
return a line from a session that was removed, or miss one that is
committed?

Status: in progress. Sections are filled and committed as they are done.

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
| I2 | Rows and the cursor that covers them commit in one transaction; a crash at any point leaves both or neither. | `putIngestCursor` runs in the write transaction; `commitIngest` publishes memory only after `Commit`. | A write outside the transaction. `adoptCursorStoreFingerprint` writes outside one but only adopts a fingerprint. | holds (argument; model `CursorSound` outside D1; subprocess crash test, section 8) |
| I3 | Every line below a committed cursor, in the generation that cursor names (its prefix hash, size and mtime), is stored. | I2, plus `checkJSONLResume` and `snapshot.check` before the cursor is written. | A writer that records the fingerprint of a generation whose lines it never read or compared. | **violated** (D1) |
| I4 | Published memory (`Store.offsets`, `gens`) equals the durable cursor after every commit. | `commitIngest` under `s.mu`, same MAX/absolute rule as the SQL. | Publication rule differing from the SQL rule. Legacy prefix stamped in memory only (documented). | holds (model `MemMirrorsDb`, all configs) |
| I5 | Within one generation the committed cursor never decreases. | `MAX(old, new)` for non-absolute writes. | An absolute (restarted) write of an older parse of the same generation committing after a newer one. | **violated** (D2) |
| I6 | A keyed record (native uuid, synthetic `<family>-<session>-<offset>`, Omp id) is stored at most once per session. | `idx_entries_session_uuid*` + `INSERT OR IGNORE`; replay consumes stored content. | `appendOffsetCollision` assigning a fresh uuid to a record that is already stored; replay keys that differ for the same record because a parser stamped batch-dependent fields into `raw`. | **violated** (D2, D3c, D6) |
| I7 | A record without a uuid is stored at most once. | `ingestClaudeOnce` skips lines at or below the published cursor. Nothing in `writeParsedFile`. | Two readers covering the same byte range: `IngestAll` vs the watcher, or two cursors for one file. | **violated** (D3b; Codex overlap test) |
| I8 | Each physical transcript has exactly one cursor. | Nothing: cursors are keyed by path spelling. | The walk spelling (unresolved) and the watcher spelling (`EvalSymlinks`) differ under a symlinked parent. | **violated** (D3b) |
| I9 | Every complete line of a file under a configured root is eventually indexed when the file only grows. | Watcher events; the safety poll for known paths whose size passed the cursor; `IngestAll` at each start. | A root that is itself a symlink (the walk never descends); an unknown path whose events were all dropped (poll knows only cursor keys); poll starvation by ≥500 hot paths. | **violated** (D3a); dropped-event loss confirmed (section 7 U1); starvation needs ≥500 hot paths |
| I10 | After a rotation, truncation or in-place rewrite, every complete line of the new content is eventually indexed, and the session is tagged. | `jsonlResume` (inode, size, fingerprint, prefix), `snapshot.check`, restart with replay. | Same size and mtime with the same or unknown inode (🎯T204 gap); a change past the 64 KiB prefix window; a truncation or same-size rewrite with no event (poll nominates growth only); the D1 race. | **violated** (D1); gaps confirmed |
| I11 | Within a session, message ids increase in file order for appended lines. | One writer at a time; lines inserted in scan order. | Duplicates (D2, D3) land at the end; a rewrite's new lines land after all old ones (by design, 🎯T68.6). | holds for appends without D2/D3 (argument) |
| I12 | Every line of one file is stored under one session id, whatever the batch boundary. | Parser-specific: Claude stem; Codex filename uuid, overridden by a `session_meta` id seen in the batch; Grok `summary.json` id or directory. | A Codex tail batch that does not contain `session_meta` falls back to the filename id. | violated only when the header id differs from the filename id (Codex test; not seen in real data) |
| I13 | A line's stored timestamp is a function of the line, not of the batch boundary or the ingest time. | Each parser reads the record's own timestamp. | Missing timestamp → `time.Now()` (Claude, Codex, Grok); Cursor assistant lines inherit the previous user line's tag in a full read but the file mtime in a tail read; Cursor `(UTC+10)` offsets are dropped. | **violated** (D7, D8) |
| I14 | Session attributes taken from a header (subagent, model) do not depend on the batch boundary. | Nothing: parsers keep header state per call. | A Codex tail batch without `session_meta` / `turn_context`. | **violated** (D5) |
| I15 | A failed file in a batch rolls back alone and is retried; the others commit. | `SAVEPOINT ingest_file` per file; `queueIngestRetry`. | The self-tool-use cache is cleared for the whole batch (acknowledged in a comment); harmless. | holds (argument; 🎯T208 tests) |

### Query

| # | Invariant | Maintained by | How it can break | Status |
|---|---|---|---|---|
| Q1 | Every search hit names a row that exists, and its displayed title, body and session are that row's. | Per-corpus hydration by rowid. | The message channel of `UnifiedSearch` passes compaction and vault results from `SearchExcluding` on as message ids. | **violated** (D4) |
| Q2 | A committed, non-noise message that matches is returned unless `limit` better hits exist. | FTS triggers on insert; filters inside the FTS query before `LIMIT`. | Stale FTS rowids (rows deleted after a stem batch was read) count towards `LIMIT` when no filter is on, then are dropped. | violated under a race (D9) |
| Q3 | A deleted or noise message is not returned. | Explicit FTS `delete` commands on every update/delete path. | The stem backfill writes rows read before a delete, a noise flip or a text refresh; `DedupeEntries` leaves `tool_outputs` rows of deleted messages. | violated under a race (D9); orphan tool output (D10) |
| Q4 | A session whose source file was removed stays searchable and is tagged `deleted_at`. | Ingest never deletes; `ReconcileSourceState` tags. | — | holds (Codex test re-run, section 8) |


## 3. Models and checks

(pending)

## 4. Confirmed defects

(pending)

## 5. Design findings

(pending)

## 6. Query side

(pending)

## 7. Unconfirmed suspicions

(pending)

## 8. Prior partial work (Codex, 2026-11-21)

(pending)

## 9. Coverage

(pending)
