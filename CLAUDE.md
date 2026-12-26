# mnemo

Searchable memory across all Claude Code session transcripts. mnemo
runs as a single HTTP MCP daemon — clients register it directly via
the streamable-HTTP transport.

## What it does

Indexes JSONL transcript files from `~/.claude/projects/`, maintains
a SQLite FTS5 index, and exposes search/query tools via MCP. Watches
for new transcripts in realtime. Indexes all content block types:
text, tool_use, tool_result, and thinking.

Also ingests OpenAI **Codex CLI** rollout transcripts from
`~/.codex/sessions/` (and `archived_sessions/`) — its OpenAI
Responses-API records are transformed into the same content model and
flow through the same search/session machinery, tagged
`session_meta.source = 'codex'`. See `docs/design/codex-ingest.md`.

Also ingests xAI **Grok CLI** sessions from `~/.grok/sessions/`
(honours `GROK_HOME`) — ACP `updates.jsonl` + `summary.json` are
transformed into the same content model, tagged
`session_meta.source = 'grok'`. See `docs/design/grok-ingest.md`.

Also ingests **Cursor Agent** transcripts from
`~/.cursor/projects/**/agent-transcripts/` (honours `CURSOR_HOME`) —
JSONL role/message streams transformed into the same content model,
tagged `session_meta.source = 'cursor'`. Tool results, cwd, title, and
model come from the sibling Agent CLI `~/.cursor/chats/**/store.db`
(🎯T149.1). Resume is `agent --resume <id>`. See
`docs/design/cursor-ingest.md`.

Also ingests **Oh My Pi** (`omp`) sessions from
`~/.omp/agent/sessions/` (honours `OMP_HOME` and `PI_CODING_AGENT_DIR`,
and indexes `~/.omp/profiles/*/agent/sessions` when those profiles
exist at startup) — session JSONL transformed into the same content
model, tagged `session_meta.source = 'omp'`. Resume is
`omp --resume <id>`. See `docs/design/omp-ingest.md`.

## Build & Run

```bash
make build                        # publishes bin/mnemo by rename; do not go build -o bin/mnemo
bin/mnemo                         # HTTP MCP daemon (default localhost:19419)
bin/mnemo --addr 127.0.0.1:8080   # custom local listen address
bin/mnemo --addr :19419           # deliberate network exposure

```

## Install as MCP server

```bash
brew services start mnemo                                                              # start the daemon (NOT on this Mac — see below)
claude mcp add --scope user --transport http mnemo http://localhost:19419/mcp          # register
```

### One daemon only — do not double-serve

On this Mac, day-to-day MCP is the LaunchAgent
**`com.marcelocantos.mnemo`**, not `brew services`. It runs the
installed release from a fixed, signed copy,
`~/.local/libexec/pinned/mnemo/bin/mnemo` (signed
`com.marcelocantos.mnemo`, team N29CRQ669R), on the default
`localhost:19419`, federation off. Logs still go to
`/opt/homebrew/var/log/mnemo.log`. `launchd/install.sh` installs it;
the plist template is `launchd/com.marcelocantos.mnemo.plist`.

Why: macOS keys a privacy grant to a program's real path plus its
signature, and the Cellar path contains the version, so every
`brew upgrade` made mnemo a new program and raised the removable-volume
dialog again. An unanswered one blocks every new file open on
`/Volumes/Storage`, where the backups go. The agent runs
`daemon-pin exec mnemo bin/mnemo com.marcelocantos.mnemo`; `daemon-pin`
(`~/.local/bin`, owner's tool) clones the keg there, signs it, and
re-copies only when the installed version or the binary changes.

```bash
svc status mnemo              # state, pid (launchctl print gui/$(id -u)/com.marcelocantos.mnemo)
svc restart mnemo             # = launchctl kickstart -k gui/$(id -u)/com.marcelocantos.mnemo
ps -o comm= -p "$(svc pid mnemo)"   # must be the pinned path, not /opt/homebrew/...
```

**Never** run `brew services start|restart mnemo` here: it loads
`sh.brew.mnemo` beside the agent and two daemons share one database.
**Never** run `bin/mnemo` (or any tree-built binary) on `:19419`.

| Goal | Do this |
|------|---------|
| Normal agent / MCP work | The LaunchAgent keeps it running — leave it alone |
| After `brew upgrade mnemo` (incl. `/release`) | `svc restart mnemo`; the start re-pins the new version |
| Re-install the agent | `launchd/install.sh` (stops brew services mnemo, waits for :19419 to free, bootstraps) |
| Test unreleased tree code | keep the agent on `:19419`; `bin/mnemo --addr :19429` |
| Sanity check | `lsof -nP -iTCP:19419 -sTCP:LISTEN` — exactly **one** mnemo, pinned path; `brew services list` shows mnemo `none` |

Auto-upgrade (`auto_upgrade.enabled` is true here): 0.118.0 did not
recognise the pinned path as a Homebrew install, so it logged
`auto-upgrade: armed ... mode=notify_only` and never ran
`brew upgrade` or `brew services restart`. From 0.119.0 a pinned copy
counts as Homebrew, and the restart is chosen by
`internal/service` (🎯T236): Homebrew's job → `brew services restart`;
supervisord or the operator's own LaunchAgent → exit, and KeepAlive
restarts it through `daemon-pin`; nothing recognised on macOS → keep
serving and log it.

After installing, add the following to your global `~/.claude/CLAUDE.md`
so agents know when to use mnemo:

```markdown
## Session context via mnemo

The `mnemo` MCP server indexes all Claude Code session transcripts.
When you need context about recent work — what repos have been
active, what was discussed, what decisions were made — use
`mnemo_status` or `mnemo_search` rather than guessing or asking the
user. Good moments to reach for mnemo:
- The user references prior work ("that thing we discussed", "the
  approach from last session", "continue where I left off")
- You need to understand the broader context of a project before
  making architectural decisions
- `/waw` or `/cv` needs recent activity data
- The user asks what's been happening across repos
```

## MCP Tools

- `mnemo_search` — Full-text search spanning the index (🎯T144). Covers messages plus tool_output, segment, decision, doc, target, commit, pr and memory corpora by default; plan/config/skill/audit on request via `kinds`. Message hits keep context (default 3 before/after), repo and session_type filters, and carry the enclosing topic span. Cross-corpus ranking is by **calibrated quantile** — a BM25 score maps to its position in its own corpus's distribution, because BM25 is not comparable between indexes (avgdl is per-index). Each hit reports `ranking`: `calibrated`, or `fusion` when a corpus has no fresh distribution, with `degraded` naming which and why. Cost is one FTS query per corpus in scope (9 by default).
- `mnemo_sessions` — List sessions by recency, type, project, repo, work type
- `mnemo_read_session` — Read messages from a specific session (supports prefix IDs)
- `mnemo_session_structure` — Entry, role, content-block and tool counts for a session.
- `mnemo_locate_uuid` — Locate an entry by full or prefix UUID with surrounding context.
- `mnemo_usage` — Token usage analytics: aggregated input/output/cache tokens with costs. Filters by repo, model, date range. Groups by day, model, repo, session, or 5-hour billing block. Costs come from a fetched rate card matched on the **exact** model identifier — no prefix matching, no fallback (🎯T135). Two disclosure fields matter as much as the totals: `unpriced_models` (counted but not costed, because the card has no entry — normal for a newly released model, which is exactly the spend you want to see) and `uncounted` (volume EXCLUDED from every total, per source, with the reason: a record with no message id cannot be deduplicated, and deduplication is worth 1.95x-2.83x).
- `mnemo_query` — SQL SELECT/WITH or sqldeep nested syntax (FROM ... SELECT { }) against the transcript database. Call `mnemo_query(describe=true)`, or read the `mnemo://schema` resource, for the table/column catalogue — it is generated from the live database, so unlike the old inline listing it cannot drift (🎯T156). Read entries through `entries_v`, message text through `messages_v`, doc content through `docs_v`.
- `mnemo_recent_activity` — Per-repo summary of recent session activity (counts, recency, work types, topics)
- `mnemo_status` — Rich status report: repos → sessions → truncated conversation excerpts with drill-down offsets, PLUS a transcript-ingest freshness diagnostics block (🎯T75): now_utc + freshest-indexed lag, per-stream divergence, per-project-dir coverage (files behind, pending bytes, forensic examples), and a repo-specific section when filtered. First-line check for "is the index stale/behind for this repo?" Also `diagnostics.watch` (🎯T142): tree-watch backend, open FDs, roots, poll counters — first-line check for "will mnemo exhaust vnodes again?"
- `mnemo_repos` — List repos with paths, session counts, last activity. Supports globs.
- `mnemo_stats` — Index statistics
- `mnemo_hours` — Attended hours and agent hours per project and day (🎯T202). Attended time puts every human input from every thread on one timeline (parallel threads count once); agent time is the union of minutes in which a project's sessions produced output, with the unattended part reported apart. Human input in T3 Code sessions comes from T3's own store (`createdBy = user` and `creationSource` web/mobile — `createdBy` alone also marks imported notifications); elsewhere from Claude transcript provenance; plus AskUserQuestion answers. Answers only from the `hours_*` tables a minute-interval worker materialises; `degraded` names an unreadable T3 store and any T3-driven prompts left uncounted. `hours.t3_store` in config overrides `~/.t3/userdata/statev2.sqlite`. CLI: `mnemo hours`. Design: `docs/design/hours.md`.
- `mnemo_compacted_session` — Return the compacted view of a session: its compaction summaries (the dense, durable layer) plus the addenda tail (substantive messages past the latest compaction cursor, computed live). The token-volume retrieval form (🎯T72) — use instead of `mnemo_read_session` when you want the distilled view rather than the raw transcript.
- `mnemo_rework_history` — Return prior rework attempts for a bullseye target, ordered most-recent first. Sourced from compaction spans where the target appeared in targets_active or targets_progressed. Returns session_id, timestamp, repo, progress note, prose summary, and open threads. Feed output as `mnemo_history` to `bullseye_rework` to avoid repeating prior failed approaches.
## Configuration (file-only, 🎯T156)

Configuration lives in `~/.mnemo/config.json` and the **file is the only
writer** — there is no config tool and no CLI write path. The daemon
watches the file and adopts changes in place; `mnemo --help-config`
prints the schema, generated from the `Config` struct's JSON tags so it
cannot drift, split into keys adopted live and keys needing a restart
(`linked_instances`). A config-schema ratchet fails the build when a
field has no description or a description names no field.

The MCP tool this replaced cost ~944 tokens of every session's context
for 12 calls across 4 sessions, and its write path made the daemon a
second writer of the file.

### Consolidated tools (🎯T143)

Four op-dispatched entry points replace 24 narrow tools. Each takes a
required `op`; an unknown op answers with the valid list, and a
parameter belonging to a different op is **rejected rather than
ignored**, so a wrong guess fails loudly.

- `mnemo_vault` — Vault operations. `op=status|sync|gc|migration_doc|bridge_list|recluster|themes_inspect|themes_pin|themes_split|themes_merge`. Requires `vault_path`. `themes_split`/`themes_merge` remain stubs that record a `theme_overrides` row without applying live, and the description says so.
- `mnemo_thread` — Thread navigation. `op=list|show|new|archive|go`. Same data as the daemon's `/api/thread/*` endpoints, which the menubar app uses.
- `mnemo_ops` — Operational surface. `op=doctor|compactor|divergence|backup_status|backup_now|restore|budget|agent_trees|compress_status|compress_train|compress_gc|dedupe_entries`. `op=restore` returns compacted summaries for a session and its chain. It requires `session_id` and it does not write. `op=dedupe_entries` is the destructive one, and it changes rows only when `apply=true`. Note that `mnemo_status` and `mnemo_stats` are deliberately **not** folded in: they carry real traffic, and for a tool agents already find, a name beats an op.

**Removed in 🎯T143.1** (no consumer in four months): `mnemo_plans`,
`mnemo_ci`, `mnemo_define`, `mnemo_evaluate`, `mnemo_list_templates`,
`mnemo_images`, `mnemo_get_memory`, `mnemo_tool_result`,
`mnemo_source_drift`, `mnemo_todos`, `mnemo_todo_add`,
`mnemo_todo_set`. The image, plan and CI **indexes remain** and stay
reachable through `mnemo_query`; only the todo index went with its
tools, because nothing else read it. Adding a tool now means adding a
line to the ledger in `internal/tools/surface.go` — a ratchet test
fails on any drift in either direction.

## Code Structure

Transcript exclusions are separate from vault ignores. Configure ordered
gitignore-style patterns in `transcript_exclusions`, for example
`["~/think/knowledge/youtube/*", "!~/think/knowledge/youtube/keep"]`.
Patterns match a transcript path or session cwd; `*` stays within a path
component, `**` crosses components, and a trailing slash means the whole
tree. The last matching rule wins. Cwd rules also match Claude's encoded
project-directory spelling; that encoding is lossy, so prefer a raw-cwd
re-inclusion when a hyphenated name collides. The matcher reads current
config for each new ingest attempt. It does not exclude synopsis Markdown.

```
mnemo/
├── main.go                 # Entry point: HTTP MCP daemon
├── internal/
│   ├── store/              # SQLite FTS5 index, ingest, search
│   │   ├── store.go        # Database operations
│   │   └── iface.go        # Backend interface
│   ├── compact/            # Background /clear-span compactor
│   └── tools/
│       ├── tools.go        # MCP tool definitions and handlers
│       └── mcp.go          # Adapter that registers tools on the MCP server
```

## Testing

```bash
GOWORK=off go test -tags "sqlite_fts5" ./...
```

## Text compression (🎯T151)

`internal/store/deprecated_columns.go` is the read and GC registry.
It names each unsafe legacy column and its replacement; compression
roots determine both the supported GC families and the read ratchet.
Generated entries fields determine the packer's materialisation list.
The ratchet is limited to SQL literals and its documented SQL-shape
heuristics; it cannot check dynamically assembled or user-supplied SQL.
Persisted tool output is also a GC family (`tool_outputs.text`), including
index-only status accounting and lossless `mnemo_text(text, text_z)` reads.

`messages.text` and `docs.content` are stored per-row zstd-compressed in
`text_z` / `content_z`, with the legacy column holding `''` for those
rows. Read them through `mnemo_text(col, col_z)` or the `messages_v` /
`docs_v` views — never the bare column, which a ratchet test
(`compress_readers_test.go`) enforces over every SQL literal in the
tree. `entries.raw` likewise lives in `raw_z` with `raw NULL` (🎯T152);
its sixteen generated columns are NULL for those rows and their
materialised twins (`uuid_m`, `model_m`, …) are the source of truth —
read entries through the `entries_v` view, which serves the original
column names and decoded `raw`. **Except for aggregates and filters on a
materialised field**: `entries_v` serves `COALESCE(x_m, x)`, which is not
sargable, so those queries SCAN and must read `entries.<field>_m` on the
base table to reach `idx_entries_*_m` (🎯T179). Nine further `*_m`
columns (`message_id_m`, `request_id_m`, `cache_write_5m_m`,
`cache_write_1h_m`, the attribution and spawn fields) have no generated
counterpart at all — the `entries_materialise` trigger fills them from
`raw` — alongside `plain_len` / `z_len` on messages, docs and entries. A boot-time pass fills the twins for
historical rows before `compress_gc family=entries` is allowed. The daemon
enqueues that packer itself when it finds a backlog (🎯T162); `compress_gc`
is no longer the only path. Doctor reports `compress.backfill` from the
worker's own published state — phase (running/complete/throttled/disabled)
and the leftover row count from its last cycle — and does no database work
itself; byte figures, and bytes repacked versus reclaimed, are in
`mnemo_ops op=compress_status`. VACUUM stays manual. Outstanding is
leftover membership (`z IS NULL` plus stored `plain_len` ≥ 64), never
live `SUM(length(blob))`. Dictionaries are trained
from the corpus and versioned in
`compression_dicts`; each frame names its dictionary, so a retrain never
invalidates history. Open `mnemo.db` with `store.SQLiteDriverName` (the
triggers call `mnemo_text`). The packer yields to foreground work
(🎯T168): rows are encoded outside the write transaction, the pause
between batches scales with what the batch cost, and a PASSIVE WAL
checkpoint runs every 64 MiB. The maintenance worker attempts PASSIVE on
every tick as well (🎯T172); only TRUNCATE waits for a write lull, since
PASSIVE blocks neither readers nor writers. `db.wal` treats WAL SIZE as
normal — SQLite grows and reuses the buffer — and escalates to fail only
when checkpoints have copied nothing for 45 minutes while still being
attempted, which means a reader is pinning the log rather than the daemon
being busy. A row that fails a
constraint is skipped rather than stranding the family, with the reason
recorded on the cursor (🎯T169). Ops: `mnemo_ops op=compress_status |
compress_train | compress_gc`. Design: `docs/design/text-compression.md`.

## Persisted tool output (🎯T192)

Claude Code keeps a tool result over ~2 KB on disk (a sidecar under the
session's `tool-results/` directory) and writes a `<persisted-output>`
preview into the transcript. The preview is what `messages.text` holds
and all it will ever hold: `mnemo_read_session` and the compactor read
that column. The body lives in `tool_outputs` (one row per preview
message, `UNIQUE(message_id)`, `text`/`text_z` read through
`mnemo_text`) and is indexed by `tool_outputs_fts` as the `tool_output`
search corpus. Resolution order at ingest, on both the bulk and realtime
paths: the sidecar named by `toolUseResult.persistedOutputPath` (or the
preview's "Full output saved to:" line) when it is a text file under a
`.claude/projects/**/tool-results/` directory, else the string leaves of
`toolUseResult` (metadata keys excluded), else nothing — recorded as
`source = 'none'` so the row is not re-examined. Bodies are capped at
4 MiB. A startup phase (`tool-output-backfill`, behind the schema and
the codec) fills the table for previews written before the table
existed, reading each entry's stored line from `entries_v.raw`;
idempotent, batched, yielding. Proof query: `SELECT source, COUNT(*)
FROM tool_outputs GROUP BY source`.

## Duplicate entries (🎯T170)

Packing a row NULLs `raw`, so its generated `uuid` goes NULL and the row
leaves `idx_entries_session_uuid` (partial, `WHERE uuid IS NOT NULL`).
An insert that did not bind `uuid_m` then conflicted with neither index
and landed a duplicate, and the `entries_materialise` AFTER INSERT
trigger that would have set `uuid_m` was swallowed by the statement's own
`OR IGNORE`. `writerState` now picks its statements by **schema shape**
(`modernInsertShape`, a cached `pragma_table_info` probe over **every**
column the modern INSERT binds — `uuid_m` alone is not enough, since a
0.96-shaped schema has it but lacks `message_id_m` and
`messages.plain_len`), not codec readiness. Rows already
written are cleared by `mnemo_ops op=dedupe_entries apply=true` or
`mnemo dedupe-entries --apply`; both are idempotent and dry-run by
default, and neither reclaims disk without a VACUUM.

## File snapshots

`internal/filesnap` keeps the bytes of files agents change, in a store of
its own at `file_snapshots.dir`, off until the config names `roots`
(🎯T299, `docs/design/file-snapshots.md`). The worker follows new rows in
the index; it must never be called from ingest. The registry starts it
with `r.mu` held, so nothing on that path may take the lock. Do not widen
what is read: roots are an allowlist, git decides what is ignored, and
`policy.go` refuses credential files. A scan must never write inside a
user's repository, the git index included.

## Backups

One daily snapshot is retained (`backup.keep_dailies`, default 1,
shared with pre-migration snapshots), written as multithreaded-zstd
`.db.zst` and verified by decompression before the previous one is
retired. Manual snapshots (`op=backup_now`) are a separate pool
(`backup.keep_manual`, default 2): the nightly run never deletes one,
only a newer manual snapshot does. The worker takes one snapshot per
nightly window; the start of the last daily success is persisted as
`last_daily_success` in `.last-attempt.json`, so a restart inside the
window does not run it again, while a failure inside the window is still
retried in what remains of it. The `backup.recent` health check reads
`last_success` (any tag: daily, manual `backup_now`, pre-migration)
rather than looking for a snapshot file, so an offloaded nightly
snapshot does not look like a missing backup and following the
warning's `backup_now` remediation actually clears it.
`last_daily_success` stays daily-only for the worker window. The worker waits up to `backup.QuietDeadline` (an hour) for 15 quiet
minutes and then snapshots anyway: a session that writes on a beat
shorter than the quiet period lost the 24 Nov 2026 night (🎯T223). `backup.Decompress` reads both `.db.zst` and
`.db.gz`, so restoring never needs the zstd CLI.

`backup.dir` is resolved once, by the registry, into
`Store.BackupDir()`; the worker, `op=backup_now`, `op=backup_status`
and the `backup.disk` / `backup.recent` checks all read that, and the
pre-migration backup (which runs inside `store.New`, before the
registry) resolves the same value from the config beside the database.
Do not rebuild the path from `DBPath()` (🎯T199). The status file does
**not** follow `backup.dir`: it lives in `backup.DefaultDir(dbPath)`
(`~/.mnemo/backups`), passed down as `BackupArgs.StatusDir` /
`Config.StatusDir`, so it is readable and writable while a custom
destination is away. An unreachable destination is
`backup.ErrDestinationUnavailable`. When `backup.dir` is already the
default directory beside the database, that is a skip with
`Attempt.Unavailable` and the snapshot is not written anywhere else.
When `backup.dir` is a different directory, `backup.Place` writes it
to `backup.staging_dir` (default `~/.mnemo/backups/staging`, on the
database's volume) and records a success with `Attempt.Staged`. The
worker does not exit on an unavailable destination; a daily skip sets
`owedSince`, restored
from the status file on restart, and the snapshot is taken when the
destination returns unless a snapshot of any tag has succeeded since.

Retention is not optional per call site: take snapshots through
`backup.CreateAndRetain`, which snapshots *and* prunes. A ratchet
(`retention_ratchet_test.go`) fails the build on a caller that reaches
for `Backup`/`BackupWith` instead, because two of the three original
call sites pruned nothing and at keep=1 that doubles the directory on
every run. The one exemption (the migration path, which needs the
destination up front) prunes explicitly and is held to it by a test.

Housekeeping runs independently of a successful backup — at startup and
each worker cycle — and the scratch sweep runs even when backups are
disabled. `backup.Usage` separates retained bytes from total bytes on
disk; `mnemo_ops op=backup_status` prints both, and the `backup.disk`
health check warns when the unaccounted portion exceeds 1 GiB or the
snapshot count exceeds `keep`. Design:
`docs/design/backup-compression.md`.

**A destination that does not answer (🎯T200).** Every file-system call
on a backup directory goes through `answer` (`internal/backup/answer.go`):
it runs on its own goroutine, and after `AnswerTimeout` (5s; 60s per
data chunk) the caller gets `ErrDestinationUnavailable` naming the
stuck call and carries on. While that call is still in the kernel the
directory is marked as not answering and every further call on it is
refused at once, so a polled health check cannot strand a thread per
poll. Listing helpers gather `DirEntry.Info` inside the bounded call.
The startup orphan sweep runs on its own goroutine, never on the store
bring-up path: v0.117.0 ran it synchronously against a `backup.dir`
whose `open()` macOS held, and the store never came up. Regression
oracle: `TestStartupSurvivesHangingBackupDir` (darwin) interposes libc
`open()` with a dylib so the directory really blocks, and fails against
v0.117.0. A stall is logged once when it starts and once when the stuck call
returns, and `backup.recent` warns once a call has been stuck for
`backup.HungWarnAfter` (10 min), staged or not: the cause seen so far
is an unanswered macOS privacy prompt, often for another app, and the
warning says to look for it (🎯T224).

**Staging and replication (🎯T201).** With a custom `backup.dir`, a
snapshot taken while it does not answer is written to
`backup.staging_dir` (default `~/.mnemo/backups/staging`) and recorded
as `staged` (`Attempt.Staged`, a success), not skipped. `backup.Place`
picks the directory; `backup.RetainPlaced` keeps one staged snapshot per
tag. `backup.Replicator` (started by the registry whenever staging is
configured, even with backups disabled) polls every minute and copies
staged snapshots to the destination under `<name>.part` in 64 MiB
chunks, fsyncing each and appending its SHA-256 to
`<staged>.progress.json`; a later pass re-verifies the last chunk and
resumes after it. Finished copies are read back and compared chunk by
chunk, renamed into place, and only then is the staged copy deleted.
A staged snapshot that retention would discard on arrival is deleted
uncopied. `backup.recent` and `backup_status` report three states:
nothing staged, staged and waiting (healthy), staged longer than
`StagedMaxAge` (7 days, warns). The replicator runs in-process, not as a
helper with its own signing identity; the reason is recorded in
`replicate.go`. Design: `docs/design/backup-staging.md`.

## Schema policy

The schema of `~/.mnemo/mnemo.db` is an append-only contract.

**Allowed**: new tables, new columns (nullable, or `NOT NULL` with a
`DEFAULT`), new indexes, new views, modified trigger bodies (if
sqlift can express the modification without a destructive op).
Trigger and generated-column *expressions* may evolve, but their
effect must remain reproducible by older binaries reading the data.

**Forbidden**: dropped columns, dropped tables, type changes, added
`NOT NULL` / `UNIQUE` / `CHECK` constraints on existing columns,
*relaxed* constraints on existing columns (`NOT NULL` → nullable
is implemented via SQLite's 12-step rebuild and is also disallowed),
column reorders, anything that would make an older binary crash or
lose data when reading the new DB.

**Migration runner**: schema upgrades are mediated by **sqlift v0.14+**.
The previous wipe-and-reingest path (schema-version mismatch →
delete `mnemo.db` and reindex from `~/.claude/projects/`) is gone:
some users' source JSONL has been pruned by Claude Code, so a wipe
is permanent data loss.

sqlift v0.14 has four independent gates:

- `AllowRebuild` — permits SQLite's 12-step rebuild (column type
  changes, dropping CHECK/FK constraints, reordering columns).
- `AllowDestructive` — permits drops (`DROP TABLE`, `DROP COLUMN`,
  fully removing a trigger/view/index).
- `AllowLoosen` — permits rebuilds whose *only* changes are strict
  constraint relaxations (`NOT NULL` → nullable, drop CHECK/FK).
- `AllowDataDependent` — permits changes whose success depends on
  existing data (nullable → NOT NULL, new NOT NULL column without
  DEFAULT, new FK/CHECK on an existing table).

mnemo invokes sqlift with `sqlift.ApplyOptions{}` (= `AllowNone`),
**always**. All four gates stay off — no globally, no per-migration,
no exceptions. This is the strictest setting sqlift offers.

What `AllowNone` allows, and is sufficient for every forward
evolution we realistically need:

- `CREATE TABLE`
- `ALTER TABLE ADD COLUMN` (nullable, or `NOT NULL` with `DEFAULT`)
- `CREATE INDEX` / `CREATE VIEW` / `CREATE TRIGGER`
- **Modifying a trigger body** — sqlift emits `DROP+CREATE` but the
  `DROP` is classified non-destructive when the same-named trigger
  appears in the desired schema (`dist/sqlift.cpp:1424`).

Anything that needs a flag — including the cleaner-looking `NOT NULL`
→ nullable on `messages.text` — must be redesigned. Encode the new
shape in a *new* nullable column with a sentinel value or a flag
column, not by modifying the existing one.

**Deprecating data — three-phase strategy.**

The append-only rule does not mean "data can never be removed". It
means data removal is decoupled from schema change.

1. **Phase 1 (additive release).** Add new columns/views to support
   the new shape. Stop *writing* the deprecated content. Create a
   new view (with a *new name* — do not rename existing tables) that
   exposes reads consistently across both old and new rows. Modify
   triggers as needed. The deprecated columns stay in the schema
   with their existing data intact.
2. **Phase 2 (soak).** Wait several releases / a defined period.
   The new code path proves itself in production.
3. **Phase 3 (GC, not a migration).** Once trusted, an in-product
   garbage-collection pass nullifies the deprecated columns on
   existing rows after verifying the new source has equivalent
   content. This is **product code, not a schema migration** —
   sqlift has no hook for application-side verification. The GC is
   user-triggered or scheduled, customisable in scope, and
   idempotent. The columns themselves are still not dropped.

## External API egress

mnemo is conservative about outbound calls to hosted APIs. The
ingest path is fully local (filesystem only); only a few features
talk to external services, and each is gated independently.

### Provider-token path audit (2026-11-25)

| Built-in path | Owner control that stops new calls |
|---|---|
| Compaction (`internal/compact/claudia.go`) | `summariser.disabled: true` |
| CLAUDE.md summary reviewer (same caller, registry worker) | `summariser.disabled: true` |
| Streaming spans (`internal/streamseg/claudia.go`) | `streaming_segmentation.enabled: false` |
| Image descriptions (`internal/store/image_describer.go`) | `image_description.disabled: true` |
| Vault LLM labels (`internal/cluster/anthropic_label.go`) | `vault_clustering.label.engine: "bigram"` |
| Voyage embeddings (`internal/cluster/voyage.go`) | `vault_clustering.engine: "heuristic"` |
| Operator plugin processes/scripts | Their `plugins[].enabled: false` |

Image description reads the switch before backfill claims, per-image
claims and each provider invocation. An unreadable config stops new calls;
an invocation already running may finish. A claim interrupted by the
switch is released for later processing. `/health` and `mnemo_ops
op=doctor` report deliberate disablement through `images.describer`.
The zero value preserves automatic descriptions when Claude is installed.
To stop that behavior without restarting, write:

```json
{ "image_description": { "disabled": true } }
```

These controls have different defaults: compaction/review and image
description preserve their historical enabled defaults; streaming and
hosted vault features require opt-in. A credential alone does not enable
the latter. Plugin internals are operator code, controlled at plugin level.

**Anthropic Admin API (cost reconciliation, 🎯T63).** Disabled by
default. The reconciler — which fetches authoritative daily costs
from the Admin API to populate `reconciled_costs` — only starts when
**both** of these hold:

1. `cost_reconciliation.enabled: true` is set in `~/.mnemo/config.json`.
2. `ANTHROPIC_ADMIN_API_KEY` is present in the daemon's environment.

The key alone is not sufficient. A user who keeps the key around for
other tooling will **not** trigger any mnemo Admin API call until
they explicitly opt in via config. The estimated-cost path (derived
from transcript tokens by the ingest layer) is always on and
requires zero external calls — the default `mnemo_usage` view runs
purely off local data.

This default exists for users operating in environments where
unsolicited outbound calls to hosted APIs require security-team
review. Opt-in must be deliberate; defaults are silent.

**GitHub API.** Used by the PR/issue/CI backfill workers, and driven by
**agent-session discovery** (🎯T117). mnemo is a session tracking tool,
not a code management tool: it collects data for the repos its sessions
were connected to, and never goes looking for repos on its own. A
checkout mnemo has not seen a session in is never contacted, however
plausibly it is laid out. (This retires 🎯T17, which additionally walked
the workspace so an untouched project could be polled — on a real
machine that meant 70 of 147 repos were contacted purely because a
directory existed.) No org-scope fan-out; no secret material required
(relies on the local `gh` auth).

Within that set, a repo is only fetched when it is genuinely a GitHub
checkout: identity comes from its configured `origin` remote, never
from its path (🎯T116). A never-pushed `git init` scaffold, a backup
copy, or a checkout whose remote points somewhere other than GitHub
produces no outbound call. Git worktrees and prefix-named local clones
(`foo.experiment` beside `foo`) resolve to the repo they actually
belong to, so a session in a worktree collects for its parent repo,
once, under the right name.

The same session-driven bound applies to the local `commits` stream.
File discovery for docs, todos, plans and targets is separate and
still walks git repos, synthesis roots, and session cwds.

**Model rate card (pricing, 🎯T135).** Disabled by default. Costing
model calls needs per-model prices, and those are the one input that
cannot be derived from transcripts mnemo already holds. They are fetched
as a single HTTP GET of a public, community-maintained rate file
(~1.6 MB, ~2,983 models), cached at `~/.mnemo/pricing.json` with a dated
snapshot archived under `~/.mnemo/pricing/`.

Nothing is fetched until you opt in:

```json
{ "pricing": { "enabled": true } }
```

The flag is read per attempt, so it takes effect — in both directions —
without a daemon restart. `source_url` overrides the upstream for an
air-gapped mirror or a site-pinned copy; `refresh_hours` sets the
interval (default 24).

With it off, token counts remain exact and **every model reports as
unpriced**. That is deliberate rather than a degradation: a cost computed
from no rate card would be `$0.00`, and zero is the one answer
indistinguishable from "you spent nothing". The budget health check and the
`budget.projection` health check both say "unpriced" rather than showing
a figure.

The dated archive is what makes pricing **contemporaneous**: a record is
priced with the card that was in force when it was written, so a price
revision cannot propagate backwards into a settled period. Applying
today's card to last January's tokens is an error in the *opposite*
direction from staleness — a prochronism — and an invisible one, since
prices are stable after release and a blanket recompute is usually
approximately right.

**Federation (🎯T15 / linked instances).** Outbound calls to peer
mnemo daemons are gated on `linked_instances` being non-empty in
config. Absent → zero federation calls.

**PyPI + HuggingFace Hub (image embeddings, 🎯T20).** Disabled by
default. The CLIP image embedder shells out to `uv run --script
tools/embed-clip/embed.py`; that subprocess resolves the script's
Python dependencies (`sentence-transformers`, `torch`, `pillow`) from
PyPI and, on first use, downloads the `clip-ViT-B-32` model weights
(~340 MB) from the HuggingFace Hub, unauthenticated. In practice the
caches land around 1.6 GB (uv) plus ~580 MB (HuggingFace).

Nothing is fetched until you opt in (🎯T121):

```json
{ "image_embeddings": { "enabled": true } }
```

Same posture, and the same reasoning, as `cost_reconciliation`: having
`uv` installed is not consent to download a couple of gigabytes from
two package hosts. With the section absent — or the config unreadable —
no embedding subprocess is spawned at all, so there is no PyPI
resolution and no weight download regardless of what is installed. The
flag is read per attempt, so toggling it takes effect without a daemon
restart.

Two further preconditions apply once enabled: `uv` must be on the
daemon's PATH, and `tools/embed-clip/embed.py` must resolve — it ships
**only in the source tree**, never in a release archive or the Homebrew
bottle. A packaged install therefore cannot make this call even when
opted in.

Only embedding-backed image search (`semantic` / `similar`) depends on
this. Image extraction, OCR, AI descriptions and FTS are unaffected.
Note that 🎯T143.1 removed the `mnemo_images` tool — the pipeline and
its tables remain, and are reached through `mnemo_query`
(`images`, `image_ocr` / `image_ocr_fts`, `image_descriptions`).
Whether the embedder ran or was skipped, and why, is reported by the
`images.embedder` check in `mnemo_ops` (op=doctor) / `GET /health`; per-image
outcomes are in the `image_embedding_attempts` table.

**Vault clustering (🎯T64.8).** Two independent egress surfaces, each
off by default — a two-key matrix:

1. **Embeddings** — Voyage AI (`POST /v1/embeddings`). Requires
   `vault_clustering.engine: "embeddings"` **and** `VOYAGE_API_KEY`
   (or `VOYAGEAI_API_KEY`). Key alone is not enough; engine alone with
   no key falls back to the local heuristic engine.
2. **LLM labels** — Anthropic Messages API (Haiku). Requires
   `vault_clustering.label.engine: "llm"` **and** `ANTHROPIC_API_KEY`.
   Key alone leaves bigram labels.

Default (`engine: "heuristic"`, `label.engine: "bigram"`) is fully
offline. Vectors cache in `cluster_embeddings` keyed by
`(doc_kind, entity_id, content_hash, provider, model, model_version)`.

The append-only schema policy and the opt-in egress posture compose:
restoring an older backup never silently triggers a backfill of
data from external APIs that the user did not authorise.

## Budgeting and cost control

Three pieces, in dependency order.

**🎯T135 measures.** Deduplicated per-record token counts, priced from a
fetched rate card by exact model match, with cache writes split by TTL
tier (73% of volume is the long tier, which prices higher) and
long-context rates applied **per request** rather than per aggregate
(applying the 200k threshold to a daily total roughly doubles the bill).
Sources with no dedup key — Codex and Grok today — are quarantined and
reported separately rather than summed into a figure that claims to be
deduplicated. Validated against ccusage as a build-tagged regression
oracle: `go test -tags "sqlite_fts5 ccusage" ./internal/store/`.

**🎯T136 controls, partially.** Once a budget's soft limit is breached,
mnemo throttles the agents it invokes itself — compactor, segmenter,
reviewer, image description — and nothing else. Work started from Claude
Code, and the sub-agent fan-outs it spawns, passes through nothing mnemo
can gate. That asymmetry is the premise, not a limitation: observation is
universal, control is partial, and the user closes the gap. `GET /health`
reports `governed_usd` beside the total so a rising headline alongside an
active throttle does not read as a broken throttle.

Throttling is post hoc and soft (a delay between runs, never a refusal),
ordered by time-insensitivity rather than cost (backfill first), with the
streaming segmenter **paused** rather than slowed — a drip costs ~45k
input tokens regardless of payload, so half-rate pays nearly the same
money for spans too late to be fresh. State is durable across restarts,
recovery needs a 10-point margin, and the governor **refuses to act** when
the number is untrustworthy.

**🎯T137 attributes.** Agent trees, costed as a whole, because a fan-out
of forty modest agents is invisible to a per-session ranking.

Config:

```json
{
  "pricing": { "enabled": true },
  "budget": {
    "monthly_cap_usd": 500,
    "timezone": "Australia/Sydney",
    "warn_at_pct": 100
  },
  "dedup_key": "message_request"
}
```

`dedup_key` is configurable because its validity is environment-dependent:
against a provider's own API `message_request` is right, but behind a
gateway (Bedrock+Portkey has been reported to diverge) a proxy may retry,
coalesce or reissue identifiers. Validate it by reconciling against the
billing source for each serving path. An unrecognised value resolves to
the default rather than being honoured — a typo that quietly disabled
deduplication would inflate every figure ~2x with nothing on screen to
suggest it.

Full specification: `docs/design/token-cost-specification.md`.

## Convergence

Targets live in `bullseye.yaml` at the repo root, managed by the
bullseye MCP server (`bullseye_list`, `bullseye_put`,
`bullseye_retire`, etc.). This matches the global convention.

Targets are indexed from `docs/targets.md` across all repos and are
searchable via `mnemo_search(kinds: "target")`. That index does **not**
read `bullseye.yaml`, so mnemo's own targets are invisible to it — use
`bullseye_list(cwd)` directly until the indexer is taught to read it.

## Gates

profile: mnemo
override:
  - pr-workflow: skip
  - ci-green: skip

**PR-free flow.** There is no GitHub Actions CI and no PR step: commits
go straight to `master` once the local gates pass. The `mnemo` gate
profile (`~/.claude/gates/mnemo.yaml`, merged over `base.yaml`) keeps
its **`windows-vm-validated`** gate; the `pr-workflow` and `ci-green`
gates from `base.yaml` are skipped above because there is no PR and no
CI to be green.

Local gates, both required before pushing to `master`:

1. **`make bullseye`** on macOS (gofmt, vet, build, `go test ./...`).
   This is the darwin/arm64 test run; nothing else runs it.
2. **`scripts/win-validate.sh` → PASS** on the Parallels VM
   (`ssh hms-vm`, Win11 ARM64). It validates the *pushed* commit, so
   push the commit to a scratch branch first (or validate after the
   push and fix forward immediately). It builds mnemo + sqldeep with
   the clang/ARM64 CGO toolchain and runs `go test -tags sqlite_fts5
   ./...` (~1-2 min). One-time VM provisioning: Go, MSYS2 CLANGARM64
   toolchain (`clang`/`llvm-ar`), and `mingw-w64-clang-aarch64-sqlite3`.
   The VM is shared: check that no other `go`/win-validate job is
   running before starting one, and leave it running if another job
   still needs it.

Optional, not gates: `make e2e` (daemon-subprocess suite behind
`MNEMO_E2E=1`; run before releases or after touching the daemon
lifecycle/transport) and `make test-scale` (Tier 3, snapshot-gated).

Linux is not a supported platform: only darwin/arm64 and
windows/{amd64,arm64} are built, tested and released.

## Homebrew

The formula in `marcelocantos/homebrew-tap` is published by
[tapper](https://github.com/marcelocantos/tapper) from the release host, not by CI.
`make release` runs it (via `scripts/release-tap.sh`) once the release assets
have uploaded; to re-publish by hand, run `make release-tap TAG=vX.Y.Z` (or
`tapper push --version vX.Y.Z`). Config lives in `tapper.yaml` (darwin/arm64
only); the tap token is read from the macOS keychain, so no Actions secret is
needed. Docker must be running.

## Delivery

Direct push to `master` after the local gates above pass (no PR, no
CI). Releases are cut locally from the macOS/arm64 release host with
`make release VERSION=x.y.z` after the "Release prep: vX.Y.Z" commit
lands; see `docs/releasing.md`.
