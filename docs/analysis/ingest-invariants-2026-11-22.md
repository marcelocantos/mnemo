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

(pending)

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
