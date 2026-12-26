# mnemo — Agent Guide

mnemo is an MCP server that provides searchable memory across coding-agent
session transcripts. It maintains a realtime FTS5 index in SQLite and
ingests:

- **Claude Code** — `~/.claude/projects/**/*.jsonl` (`source=claude`)
- **Codex CLI** — `~/.codex/sessions/**/rollout-*.jsonl` and
  `archived_sessions/` (`source=codex`; see `docs/design/codex-ingest.md`)
- **Grok CLI** — `~/.grok/sessions/**/updates.jsonl` plus sibling
  `summary.json` (`source=grok`; honour `GROK_HOME`; see
  `docs/design/grok-ingest.md`)
- **Cursor Agent** — `~/.cursor/projects/**/agent-transcripts/<id>/<id>.jsonl`
  plus Agent CLI `~/.cursor/chats/**/store.db` for tool_result / cwd /
  title / model fidelity (🎯T149.1) (`source=cursor`; honour
  `CURSOR_HOME`; see `docs/design/cursor-ingest.md`). Resume:
  `agent --resume <id>`.
- **Oh My Pi (omp)** — `~/.omp/agent/sessions/<encoded-cwd>/<timestamp>_<id>.jsonl`
  (`source=omp`; honour `OMP_HOME` and `PI_CODING_AGENT_DIR`; profiles
  under `~/.omp/profiles/*/agent/sessions` are indexed when present at
  startup; see `docs/design/omp-ingest.md`). Resume: `omp --resume <id>`.

Filter or inspect provenance via `session_meta.source` (`mnemo_query`).

**Transcript file replay** (🎯T150 / 🎯T150.10) is a forensics recovery
tool: rebuild files from the transcripts into an empty quarantine directory
and judge each one. Read `manifest.tsv` first. Only `complete` and
`complete-text` are the file as it stood; compare every other file before
using it. Only a whole image followed by exact edits earns those two. Expect mostly `partial` where agents run many shell commands.

```bash
mnemo replay-files --session <id> --dry-run
mnemo replay-files --session <id>
mnemo replay-files --since 2026-12-23T08:45:00Z --path /abs/file   # one file
mnemo replay-files --since 2026-12-23T08:45:00Z --until 2026-12-24T08:12:00Z \
    --seed-from / --seed-time 2026-12-23T08:45:00Z    # replay onto a restored backup
# Op-timeline engine, no verdicts: git seeds, --no-seed, --repo, --source
mnemo replay-files --legacy --session <id> --seed-from HEAD
mnemo replay-files --legacy --session <id> --no-seed
mnemo replay-files --legacy --since 2026-08-01T00:00:00Z --until 2026-08-26T00:00:00Z --source cursor
```

Design: `docs/design/transcript-file-replay.md`. Never writes into a live
git checkout unless `--allow-live-tree` is set.

**File snapshots** (🎯T299) keep the bytes of files agents change, whoever
wrote them: a script, a formatter, git. Off until the config names roots:

```json
{"file_snapshots": {"roots": ["~/work"], "dir": "/Volumes/Other/mnemo/file-snapshots"}}
```

Put `dir` on another volume than the files, and create its parent folder
yourself. `replay-files` then uses the snapshots by itself; its `snapshot`
verdict means the exact bytes, as of the time shown. If the config and
the index were lost too, name the store:

```bash
mnemo file-snapshots                       # what is held, and since when
mnemo replay-files --since 2026-12-23T00:00:00Z --snapshots /Volumes/Other/mnemo/file-snapshots
```

Files git ignores, credential files and private keys are never kept.
`mnemo ops doctor` reports the store under `files.snapshots`. Design:
`docs/design/file-snapshots.md`.

## Full setup (all steps required)

Installation is not complete until all four steps succeed. Do not stop
after `brew install` — the server must be running and registered as an
MCP server for mnemo to be usable.

### 1. Install the binary

```bash
brew install marcelocantos/tap/mnemo
```

Or build from source (requires Go and CGo for SQLite):

```bash
GOWORK=off go build -tags "sqlite_fts5" -o bin/mnemo .
```

### 2. Start the server as a background service

**macOS (Homebrew)**:

```bash
brew services start mnemo
```

This starts mnemo on `localhost:19419` via IPv4 and IPv6 loopback listeners
and keeps it running across reboots. Logs go to `$(brew --prefix)/var/log/mnemo.log`.

The Homebrew formula's service block sets `PATH` to
`$(brew --prefix)/bin:~/.claude/local:/usr/bin:/bin:/usr/sbin:/sbin`.
The compactor shells out to the configured summariser CLI. With
`summariser.provider` unset, that is `grok` when the binary resolves,
otherwise `claude`. A machine with neither binary logs
`compact: claude subprocess spawn failed — executable not found in PATH`
(the log line still says "claude"). If you run mnemo via a different
mechanism (custom launchctl plist, manual invocation), put the chosen
binary on the service PATH: `grok`, or `claude` under
`$(brew --prefix)/bin` or `~/.claude/local`.

> **Note for service deployments**: launchd and supervisord both start
> processes with a minimal `PATH` (`/usr/bin:/bin:/usr/sbin:/sbin`).
> Add `~/.claude/local` (Anthropic's official install path),
> `/opt/homebrew/bin` or other prefixes as needed for your setup.

**Manual** (any platform):

```bash
mnemo                         # listen on localhost:19419 (IPv4 + IPv6 loopback)
mnemo --addr 127.0.0.1:8080   # custom local port
mnemo --addr :19419           # deliberate network exposure
```

`mnemo` with no command runs the HTTP daemon. `mnemo <command>`
(see `mnemo --help`) does not listen. If the daemon's port is already
taken — most often because `brew services` already has it up — it
names the holding process and exits 1:

```
mnemo: port 19419 held by pid 12345 (mnemo 0.118.0, lease host:12345); refusing to start: listen tcp 127.0.0.1:19419: bind: address already in use
```

A holder that is not mnemo is called an unrelated process. When the
holder cannot be identified (no `lsof` or `netstat`, or the lookup
exceeds a short timeout) the line is only the bind error. That is a
running server, not a broken one. Check `brew services list` before
concluding anything is wrong.

### 3. Register as an MCP server

**Claude Code** (global install to `~/.claude.json`):

```bash
claude mcp add --scope user --transport http mnemo http://localhost:19419/mcp
```

**Grok Build** (writes `~/.grok/config.toml`):

```bash
grok mcp add --transport http mnemo http://localhost:19419/mcp
```

**Generic MCP client** JSON config:

```json
{
  "mcpServers": {
    "mnemo": {
      "type": "http",
      "url": "http://localhost:19419/mcp"
    }
  }
}
```

### 4. Restart your agent session

The MCP tools only become available after restarting the session. This
is not optional — tools registered mid-session are not picked up.

## Verifying the setup

**Before restarting** (to confirm the server is listening):

```bash
lsof -iTCP:19419 -sTCP:LISTEN
```

This should show the mnemo process listening on `127.0.0.1:19419` and/or
`[::1]:19419`, not `*:19419`. If nothing is shown, the server isn't running —
check `brew services list` and `$(brew --prefix)/var/log/mnemo.log`.

Do **not** use `curl` to probe `/mcp` — MCP endpoints only respond to
POST requests with a JSON-RPC body. A plain GET or empty POST returns
nothing meaningful, which agents misread as "server not ready".

**After restarting** (to confirm the MCP integration works):

Call `mnemo_stats`. It should return session and message counts. If it
fails with a connection error, the server may not be running.

## Upgrading mnemo

If the user asks you to upgrade mnemo:

```bash
brew upgrade marcelocantos/tap/mnemo
brew services restart mnemo          # REQUIRED — see below
```

If mnemo runs under its own LaunchAgent rather than `brew services`
(`launchctl print gui/$(id -u)/sh.brew.mnemo` finds nothing, but some
other `*.mnemo.plist` in `~/Library/LaunchAgents` does — for example
`com.marcelocantos.mnemo`, installed by `launchd/install.sh`), restart
that job instead: `launchctl kickstart -k gui/$(id -u)/<label>`. Never
`brew services start` or `restart` mnemo there: it loads Homebrew's job
beside the running one, and two daemons on one database is the failure
to avoid.

On **Windows**, there is no brew path: download the installer from
https://github.com/marcelocantos/mnemo/releases/latest and run it. It
stops the service, replaces the binary and restarts it.

Three things that trip agents up here:

1. **`brew upgrade` alone does nothing visible.** It replaces the
   binary on disk while the old daemon keeps running. Without the
   restart you will report a successful upgrade that did not take
   effect. Confirm with `mnemo --version`, or the `upgrade.available`
   check in `mnemo_ops` (op=doctor), which compares running against latest.
2. **Do not re-register the MCP server.** The registration is a stable
   URL; `register-mcp` is for first-time setup only. A running agent
   session reconnects on its own.
3. **The first start afterwards can take many minutes, and that is
   normal.** If the release changes the schema, mnemo takes a full
   pre-migration backup before applying it — a couple of minutes on a
   20 GB index, most of it the `VACUUM INTO` rather than the
   compression (🎯T159). The daemon serves on the old schema throughout and
   logs `schema upgrade deferred to background`; `mnemo_ops` (op=doctor)'s
   `schema.upgrade` check says the same. **Do not restart it to "fix"
   this** — let the migration finish. Tools keep working meanwhile.

`auto_upgrade` in `~/.mnemo/config.json` opts into applying releases
automatically during a quiet window, but only for Homebrew non-Windows
installs; anything else stays notify-only.

## MCP Tools

### mnemo_search

Full-text search across session transcripts. Uses SQLite FTS5 syntax
(words, "quoted phrases", OR, NOT). Defaults to interactive sessions
only; pass `session_type: "all"` to include subagents and worktrees.

Key parameters:
- `query` (required) — FTS5 search query
- `repo` — scope to a specific repo. Flexible matching: bare name
  ("mnemo"), org/repo ("marcelocantos/mnemo"), or path fragments.
- `context_before` / `context_after` — number of surrounding messages
  to include with each hit (default 3 each, like `grep -C`)
- `context_filter` — `"substantive"` (default) returns only non-noise
  user/assistant messages as context. `"all"` includes tool calls,
  system messages, etc.
- `limit` — max results (default 20)
- `kinds` — corpora to search. Default covers messages plus
  tool_output, segment, decision, doc, target, commit, pr and memory.
  Pass `plan` / `config` / `skill` / `audit` to include those too. A
  `tool_output` hit is the full body of a tool result Claude Code
  persisted to disk; its title names the preview message (`msg:<id>`)
  for follow-up with `mnemo_read_session`.

Each result includes a `message_id` for follow-up queries.

### mnemo_sessions

List sessions sorted by recency. Filter by `project`, `repo`
(org/name substring), or `work_type` (development, feature, bugfix,
refactor, chore, docs, test, ci, release, review, branch-work).
Defaults to interactive sessions with at least 6 substantive messages.
Live sessions (with an active Claude Code process) are annotated with
`[LIVE pid=NNNNN]` in the output.

### mnemo_read_session

Read messages from a specific session. Accepts a full session ID or a
prefix. Supports `role` filtering ("user"/"assistant"), `offset`, and
`limit` for pagination.

### mnemo_recent_activity

Per-repo summary of recent session activity. Returns structured JSON
with session count, message count, last activity time, work types, and
key topics for each repo. Configurable recency window (default 7 days).

Use this for quick overviews of where active work is happening.

### mnemo_status

Rich status report: repos → sessions → conversation excerpts with
drill-down offsets. User messages in full, assistant messages truncated
(default 200 chars). Each message carries its database `id` — use
`mnemo_read_session` with `offset` to retrieve the full text.

Use this when you need context about recent work: the user references
prior discussions, you need project history before making decisions, or
you want to know what's been happening across repos. Don't dump the
output to the user — use it to inform your own understanding.

It is also the **first-line ingest-freshness health check** (🎯T75). The
top-level `diagnostics` block answers "is the index stale, where, and by
how much?" before you grep `~/.claude/projects` or run ad-hoc SQL:
- `freshness` — `now_utc`, freshest indexed timestamp, and lag.
- `divergence` — per-stream gap, including `transcript_index` pending
  bytes/files.
- `transcript_sources` — one row per configured project dir: total
  files, files never ingested, files behind, pending bytes, newest
  on-disk mtime, and forensic examples of the largest behind files
  (path, session_id, size, offset, pending bytes, and `state`:
  `new` / `append_behind` / `truncated` / `rewritten`).
- `repo_diagnostic` (only when `repo` is supplied) — the Claude project
  dirs that map to the repo, latest indexed vs latest on-disk mtime, and
  an explicit note when no source maps to the filter or when on-disk
  transcripts are newer than the index.

So when fresh transcript content for a repo seems missing, call
`mnemo_status repo=<name>` first.

Parameters:
- `days` — recency window (default 7)
- `repo` — filter by repo name or path fragment
- `max_sessions` — per repo (default 3)
- `max_excerpts` — per session (default 20, most recent kept)
- `truncate_len` — assistant message truncation (default 200 chars)

### mnemo_query

Run a read-only SQL query against the database. Accepts plain SQL
(SELECT/WITH) or sqldeep nested syntax for hierarchical JSON output.

**Do not hand-maintain a schema list — ask for it.** Call
`mnemo_query(describe=true)`, or read the `mnemo://schema` resource, for
the table and column catalogue. It is generated from the live database,
so unlike the inline listing that used to sit here it cannot drift
(🎯T156). It paginates: pass `page` for more.

**Read text through the views, never the bare column.** `messages.text`,
`docs.content` and `entries.raw` are stored zstd-compressed per row
(🎯T151, 🎯T152) in `text_z` / `content_z` / `raw_z`, and the legacy
column holds `''` (or NULL for `entries.raw`) for those rows. A query
against the base table returns empty strings and looks like a data
problem rather than a reading error. Use:

| Instead of | Read from |
|---|---|
| `messages` | `messages_v` |
| `docs` | `docs_v` |
| `entries` | `entries_v` |

or call `mnemo_text(col, col_z)` explicitly. A ratchet test enforces
this over every SQL literal in the tree.

**One carve-out, and it matters for speed.** `entries_v` serves
`COALESCE(x_m, x)`, which SQLite cannot answer from an index — a filter
or aggregate through the view SCANs every row. So a query that
**aggregates or filters on a materialised field** must read the base
table's `*_m` column instead:

```sql
-- scans 5.7M rows
SELECT COUNT(*) FROM entries_v WHERE model = 'claude-opus-5';
-- covering index
SELECT COUNT(*) FROM entries   WHERE model_m = 'claude-opus-5';
```

Text is unaffected: read `raw`, message text and doc content through the
views as above. The rule is only about the materialised scalar fields
(`uuid_m`, `model_m`, `input_tokens_m`, …) that carry an index. This is
what made `/health` and the dashboard token APIs take 18-95s before
v0.97.0 (🎯T179).

The daemon packs historical plain rows itself (🎯T162) whenever it
finds a backlog — `compression.auto_backfill` defaults on. Doctor
reports `compress.backfill` (phase plus leftover row count, read from the
worker's published state); `op=compress_status` has the byte figures.
Repacking empties the legacy columns; it does **not** reclaim disk.
VACUUM stays a manual operator step. `op=compress_gc` is an explicit
one-family override, not the only path.

The packer yields (🎯T168): rows are compressed OUTSIDE the write
transaction, which then holds SQLite's single writer only for the
UPDATEs, and it pauses between batches in proportion to what each batch
cost rather than by a fixed amount. It also spends a PASSIVE WAL
checkpoint every 64 MiB. The maintenance worker now attempts a PASSIVE
checkpoint on every tick too (🎯T172) — only TRUNCATE waits for a write
lull, since PASSIVE blocks neither readers nor writers — so frames keep
being copied during exactly the bursts that grow the WAL fastest. A pass takes longer
in wall-clock and leaves the daemon answering.

A row that cannot be written — a constraint violation, not a disk error
— is skipped rather than aborting the family (🎯T169), and the reason is
recorded on the family's cursor, so `op=compress_status` says why a
family that reports done still carries a plain residue. Before this, one
poison row froze the cursor and the family never reached done, which in
turn gated VACUUM indefinitely.

Content types in `content_type`: `text`, `tool_use`, `tool_result`, `thinking`.

Example queries:
```sql
-- All Bash commands in a session
SELECT tool_command FROM messages_v WHERE tool_name = 'Bash' AND session_id = ?

-- Files edited across all sessions
SELECT DISTINCT tool_file_path FROM messages_v WHERE tool_name = 'Edit'

-- Failed tool calls (text comes from the view, or it comes back empty)
SELECT tool_name, text FROM messages_v WHERE content_type = 'tool_result' AND is_error = 1

-- Tool call with its result (join via tool_use_id)
SELECT tu.tool_name, tu.tool_command, tr.text AS result
FROM messages_v tu
JOIN messages_v tr ON tr.tool_use_id = tu.tool_use_id AND tr.content_type = 'tool_result'
WHERE tu.content_type = 'tool_use' AND tu.tool_name = 'Bash'
```

sqldeep nested syntax returns hierarchical JSON directly from SQL:
```sql
FROM session_meta sm
JOIN session_summary ss ON ss.session_id = sm.session_id
WHERE ss.last_msg >= datetime('now', '-7 days')
  AND ss.session_type = 'interactive'
SELECT {
  sm.repo,
  sm.cwd,
  ss.substantive_msgs,
  ss.last_msg,
}
ORDER BY ss.last_msg DESC
```

Results capped at 100 rows.

### mnemo_repos

List repositories that have been worked on in Claude Code sessions.
Returns repo name, filesystem path, session count, and last activity.

Use this to discover repo locations on disk, find related projects, or
get an overview of recent work across all repos.

The optional `filter` parameter supports:
- Bare name: `"mnemo"` — matches anywhere in repo name or path
- Org/repo: `"marcelocantos/mnemo"` — substring match
- Glob: `"marcelocantos/sql*"` — wildcard matching
- Path fragment: `"/work/github"` — matches against working directory

### mnemo_stats

Index statistics — total sessions and messages broken down by session
type, with noise vs substantive counts.

### mnemo_usage

Token usage analytics across sessions. Aggregates input, output, cache
read, and cache creation tokens with costs. Returns per-period breakdown,
totals, and hourly rate detection (tokens/hour, cost/hour).

Costs come from a fetched rate card matched on the **exact** model
identifier — no prefix matching and no fallback. Two disclosure fields
matter as much as the totals:

- `unpriced_models` — counted but **not costed**, because the rate card
  has no entry. Normal for a newly released model, which is exactly the
  spend worth watching. Never reported as `$0.00`.
- `uncounted` — volume **excluded** from every row and total, per source,
  with the reason. A record carrying no message id cannot be
  deduplicated, and deduplication is worth 1.95x–2.83x, so sources that
  supply no key (Codex and Grok today) are reported separately rather
  than summed into a figure that claims to be deduplicated.

Pricing requires opting in (see "Budgeting" below). Without it, token
counts stay exact and every model reports as unpriced.

Parameters:
- `days` — recency window (default 30)
- `since` / `until` — RFC3339 bounds; override `days`
- `repo` — repo filter
- `model` — model prefix filter (e.g. "claude-opus-4")
- `group_by` — "day" (default), "model", "repo", "session", or "block"

### Budgeting and cost control

Opt in to pricing, and optionally set a cap, in `~/.mnemo/config.json`:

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

`pricing.enabled` gates the single outbound HTTP GET that fetches the
model rate card; it is read per attempt, so it takes effect in both
directions without a restart. Cards are cached at
`~/.mnemo/pricing.json` and archived by date under `~/.mnemo/pricing/`,
which is what lets a record be priced with the card that was in force
when it was written.

`budget.timezone` is an IANA zone and must be explicit — the same data
bucketed in a different zone yields a different report, and a period
boundary is exactly where that shows up.

`dedup_key` is configurable because its validity is
environment-dependent: `message_request` is right against a provider's
own API, but a gateway may retry, coalesce, or reissue identifiers.
Validate it by reconciling against your billing source per serving path.
An unrecognised value resolves to the default rather than being honoured.

Once a soft limit is breached, mnemo throttles the agents it invokes
itself — compactor, segmenter, reviewer, image description — and nothing
else. Throttling is soft (a delay between runs, never a refusal) and
loud (`mnemo_ops` (op=doctor) reports the level, reason, and what would lift it).

### mnemo_compacted_session

Return the compacted view of a session — its distilled retrieval form
under the token-volume model (🎯T72): the compaction summaries (the
dense, durable layer) followed by the addenda tail, the substantive
messages past the latest compaction cursor, computed live from the
index.

A converged session is mostly summary plus a bounded tail. A session
below the size floor has no summary and the addenda ARE the whole
session — its raw entries are its retrieval form. Reach for this instead
of `mnemo_read_session` when you want the distilled view rather than the
raw transcript.

Parameters:
- `session_id` (required) — exact ID or prefix, consistent with
  `mnemo_read_session`
- `addenda_limit` — max addenda messages past the cursor to include
  (default 200)

### mnemo_session_structure

Returns a structural summary of a session — counts of entry types,
assistant `stop_reason` values, system `subtype` values, content-block
kinds (text / tool_use / tool_result / thinking), and tool names
invoked inside `tool_use` blocks. JSON output, compact enough to
inspect directly. Use to quickly answer "what is in this session?"
without deep-reading the transcript, or to compare session shapes.

Parameters:
- `session_id` (required) — full ID or prefix

### mnemo_locate_uuid

Locates an entry by full or prefix UUID across all sessions. Searches
six uuid sources: `entry_uuid`, `parent_uuid`, `top_tool_use_id`,
`parent_tool_use_id`, content-block `tool_use_id`, content-block
`tool_result_id`. Returns each match with `session_id`, `entry_id`,
type, timestamp, `match_kind` (which arm matched), the full matched
UUID, and surrounding context. Use to debug session chaining, trace
tool_use_id retries, or resolve cross-session references when all you
have is an opaque uuid.

Parameters:
- `uuid` (required) — full UUID or prefix (≥ 8 chars usually unique)
- `context_before` — context messages before the match (default 3)
- `context_after` — context messages after the match (default 3)

### mnemo_ops

Operational surface, op-dispatched:
`op=doctor|compactor|divergence|backup_status|backup_now|restore|budget|agent_trees|compress_status|compress_train|compress_gc|dedupe_entries`.

`op=doctor` is the first thing to reach for when something looks wrong —
a per-check health report (ok/warn/fail, remediation, and `duration_ms`
per check) covering the
summariser workdir, `claude` on PATH, configured roots, the compaction
circuit-breaker AND its sustained failure ratio (🎯T167), ingest and
compression backfill, and database responsiveness. The same data backs `GET /health` and the dashboard.

`op=backup_status` reports the retained snapshots AND the total bytes in
the backup directory. When those disagree, the difference is scratch
from an interrupted run; the daemon sweeps its own (`.backup-*.db` and
its `-journal`/`-wal`/`-shm` siblings, plus `mnemo-*.tmp`) once over six
hours old, and the `backup.disk` check in
`op=doctor` warns about the rest. Every snapshot path — daily worker,
`op=backup_now`, pre-migration — prunes to the configured retention,
which is one daily snapshot (`backup.keep_dailies`, default 1). Manual
snapshots (`op=backup_now`) are a separate pool (`backup.keep_manual`,
default 2). The nightly run does not delete a manual snapshot.

`op=backup_now` starts the snapshot and returns at once; a 40 GB store
takes about 14 minutes, longer than tool-call timeouts. Poll
`op=backup_status`, which shows the snapshot in progress and the last
attempt's outcome; the daemon log records `backup_now: snapshot
complete` or `snapshot failed`. Every snapshot first checks that the
backup volume has 1.75x the database plus 1 GiB free, and skips with
`backup: snapshot skipped` if not. The `backup.recent` check warns when
no successful backup is recorded, the last success is over 30 hours
old, or the last attempt failed or was skipped. Freshness is
`last_success` in `.last-attempt.json` (daily, `backup_now`, or
pre-migration), not a snapshot file in the backup directory, so an
offloaded nightly snapshot does not look like a missing backup and a
successful `backup_now` after a missed night clears the warning.

`backup.dir` in `~/.mnemo/config.json` moves snapshots to another
directory, for example one on an external volume, and every backup path
uses it: the nightly worker, `op=backup_now`, the pre-migration backup,
`op=backup_status` and both health checks (🎯T199).
`.last-attempt.json` stays in `~/.mnemo/backups`, so the last attempt
and the last success remain readable while that volume is away. A
destination that does not answer is handled in one of two ways. When
`backup.dir` is a different directory, the snapshot is written to
`backup.staging_dir` (default `~/.mnemo/backups/staging`) and recorded
as a success with `staged: true`. It counts for the nightly window and
for `last_success`. The replicator copies it to the destination once
that volume answers. Staging is off when `backup.dir` is the default,
and that case is still a skip (`backup destination not available`).
The nightly snapshot is taken at the first quiet moment after the
destination returns, without waiting for the next window. On the
default-dir skip, `backup.recent` stays healthy until a night has been
missed.

`op=compactor` is the compaction diagnostic: tick counts include
`deferred` vs `failed`, and the quarantined count excludes deferrals
(🎯T163). A deferred tick (summariser returned a well-formed
non-payload) is not a failure and does not increment `fail_count`.
Leftover `last_error=deferred` rows are cleared on watcher start. Only
hard failures and timeouts accrue toward quarantine.

`op=compress_status` reports dictionary and cursor state, and flags any
family whose stored lengths are still being measured, since its byte
totals understate until that finishes.
`op=compress_gc` is an explicit one-family override of the automatic
backfill (🎯T162); leave it alone unless you have paused
`compression.auto_backfill`.

`op=restore` returns compacted summaries for a session and its chain.
It requires `session_id` and it does not write. `op=dedupe_entries` is
the destructive one, and it changes rows only when `apply=true`.

An unknown op answers with the valid list, and a parameter belonging to
a different op is **rejected rather than ignored**, so a wrong guess
fails loudly instead of silently doing something else.

### mnemo_thread

Thread navigation: `op=list|show|new|archive|go`. Same data as the
daemon's `/api/thread/*` endpoints, which the menubar app uses.

### mnemo_rework_history

Prior rework attempts for a bullseye target, most recent first —
session_id, timestamp, repo, progress note, prose summary and open
threads. Sourced from compaction spans where the target appeared in
`targets_active` or `targets_progressed`.

Feed the output to `bullseye_rework` as `mnemo_history` so a retry does
not repeat an approach that already failed.

### mnemo_vault (🎯T143.3)

All vault operations behind one `op`: `status`, `sync`, `gc`,
`migration_doc`, `bridge_list`, `recluster`, `themes_inspect`,
`themes_pin`, `themes_split`, `themes_merge`. Ten tools were folded
here; none had ever been called by an agent. `themes_split` and
`themes_merge` remain stubs recording a `theme_overrides` row.

Document-level themes cluster decisions, compaction summaries,
patterns, and (when indexed) user vault notes into named groups.

Default engine is fully local: TF-IDF + single-link agglomerative
clustering, bigram labels. Two independent opt-ins open egress
(API keys alone never call out):

```json
{
  "vault_clustering": {
    "engine": "embeddings",
    "label": { "engine": "llm" }
  }
}
```

- `engine: "embeddings"` + `VOYAGE_API_KEY` → Voyage vectors (cached in
  `cluster_embeddings`); falls back to heuristic on outage when
  `fallback_to_heuristic_on_outage` is true (default).
- `label.engine: "llm"` + `ANTHROPIC_API_KEY` → Haiku labels; otherwise
  bigram / user-anchor labels.

Tools:

All of these are ops on the consolidated `mnemo_vault` tool (🎯T143.3):

- `op=recluster` — run a clustering pass now. Params: `engine`
  (optional override: `heuristic` | `embeddings`), `force_reembed`
  (bool, default false). Returns a `cluster_runs` row.
- `op=themes_inspect` — full members, centroid, pin/archive state, and
  `label_path` / `label_gate` for a theme id or slug.
- `op=themes_pin` — pin/unpin so `retire_after` (default 180d) does not
  auto-archive. Params: `theme`, `unpin`, `reason`.
- `op=themes_split` / `op=themes_merge` — **stubs**: record a
  `theme_overrides` directive only; live apply is a follow-up.

Vault pages land at `_mnemo/themes/<slug>.md` (archived under
`_mnemo/themes/_archive/`). A 24h reconciler also runs when the daemon
is up; use recluster for an immediate pass.

### Configuration (no tool — the file is the interface)

mnemo's runtime configuration lives in `~/.mnemo/config.json`. There is
no config tool: the file is the only writer, and the daemon watches it
and adopts changes in place. To change a setting, edit the file.

Run `mnemo --help-config` for the schema. It is generated from the
config struct, so it lists every key that exists and cannot drift from
the code, and it separates keys adopted live (`vault_path`,
`workspace_roots`, `extra_project_dirs`, `synthesis_roots`, `plugins`,
`terminal.backend`, …) from those needing a daemon restart
(`linked_instances`).

An edit takes effect within a couple of seconds. A file that does not
parse is logged and ignored — the running configuration is kept, so a
half-saved edit never reverts the daemon to defaults.

## Command-line counterparts (🎯T187)

Every tool above is also a shell command. Drop the `mnemo_` prefix and
hyphenate: `mnemo_read_session` becomes `mnemo read-session`. Run
`mnemo --help` for the list, `mnemo <command> -h` for one command's
flags.

```bash
mnemo search qr pairing protocol --repo mnemo --limit 5
mnemo status --days 3
mnemo usage --days 7 --group-by model
mnemo read-session 08ddee56 --limit 20
mnemo ops doctor
mnemo stats --json
```

Three things worth knowing:

- **It goes through the running daemon** (`POST /api/tool/<name>`), so
  the CLI never opens the database itself and never contends with the
  daemon's writer. If mnemo is not running, the command says so rather
  than doing something local and different. This is not a second MCP
  transport: there is no JSON-RPC envelope and no handshake, because
  mnemo has no stdio modality (🎯T160).
- **The surface is derived, not written.** Commands, flags and
  positional arguments all come from each tool's input schema, so the
  CLI cannot drift from the tool an agent calls, and a new tool arrives
  on the command line for free. A ratchet fails the build on drift in
  either direction.
- **`--json` returns the envelope**, `{"ok": …, "text": …}`, not a
  structured rendering of the result: tool output is prose written for
  an agent. The flag is there so a script can read the `ok` verdict; the
  exit status carries it too (1 when the tool reports an error).

`mnemo thread` is the deliberate exception. It keeps its own local
implementation, because `list`, `show`, `new` and `archive` read the
filesystem directly and work with the daemon stopped; routing them
through the bridge would take a working command and give it a new
prerequisite. Only `thread go` needs the daemon — it holds the single
iTerm2 Automation grant — and it already delegates.

## Federation across linked instances

If `~/.mnemo/config.json` declares `linked_instances`, four read-shaped
tools (`mnemo_search`, `mnemo_sessions`, `mnemo_recent_activity`,
`mnemo_rework_history`) wrap their result in a `FanoutEnvelope`
attributing per-instance results:

```json
{
  "local": <local result>,
  "peers": [{"instance": "alice", "result": <alice's result>}],
  "warnings": [{"instance": "bob", "error_kind": "timeout", "message": "..."}]
}
```

`error_kind` values: `timeout`, `connection_refused`, `tls_handshake`,
`server_error`, `malformed_response`, `connect_failed`,
`unknown_instance`, `unknown`. Slow or offline peers drop into
`warnings[]` with a typed kind; the local response always returns.
Per-peer timeout default 5s.

When `linked_instances` is empty or absent, all tools return their
original local-only response shape unchanged. Write- and
control-shaped tools bypass federation entirely — as do read-shaped
tools whose result format does not merge into buckets (`mnemo_ops`,
`mnemo_query`, `mnemo_stats`, `mnemo_status`, `mnemo_vault`,
`mnemo_thread`, `mnemo_repos`, `mnemo_read_session`).

The inbound mTLS listener is off by default; enable it with
`--federated-addr=:19420`. Setup is documented in the README under "Federation across linked
instances" — `mnemo print-endpoint`, `mnemo print-federated-addr`,
`mnemo ping-peer <name>` are the operator-facing CLI tools.

## Self-diagnostics

mnemo continuously checks its own health (🎯T83). A registry of named
checks runs on a schedule — the full suite at startup, fast checks every
~3 minutes, the full suite hourly — each returning a severity
(ok / warn / fail), a detail, a remediation hint, and `duration_ms`.
Each check is bounded at 20 seconds; one that does not answer inside its
budget is reported as a **failed** check rather than being allowed to
hold the whole report, since the report is assembled sequentially.

Checks, grouped by what they answer (the roster is
`internal/registry/diagchecks.go`; plugins can add more at runtime):

*Is the daemon up and current?* — `startup.ready` (the store is serving,
and whether a schema upgrade is running concurrently),
`startup.capabilities` (the startup capability graph: what is available,
pending, or unavailable and why), `schema.upgrade` (a migration is
pending or in progress), `upgrade.available` (a newer release exists),
`background.lease` (background work holds a valid lease).

*Is ingest keeping up?* — `ingest.roots` (configured roots resolve),
`ingest.backfill` (the indexer has backfilled since startup),
`streams.overdue` (a convergence stream is behind), `watch.fds` (open
descriptors against the vnode budget).

*Is the database healthy?* — `db.readable`, `db.wal`. A large WAL is not
a fault: SQLite grows it, checkpoints it, and reuses it from offset zero,
and `journal_size_limit` bounds it at rest. So the check warns only when
the WAL is over its threshold AND still growing, and **fails** only when
checkpoints have demonstrably stopped advancing — no frames copied for 45
minutes while attempts continue (🎯T172), which means a reader is pinning
the log. A backfill that grows the WAL to gigabytes while checkpoints
keep copying frames is healthy and says so. The fail remediation is to
restart the daemon; the WAL is checkpointed on a clean shutdown, so
nothing is lost.

*Is compaction working?* — `compactor.workdir` (the summariser's working
dir exists and is writable), `claude.path` (the `claude` binary is on
the daemon's PATH), `compactor.breaker` (the compaction circuit-breaker
has not tripped, AND its lifetime failed/compacted ratio is within
`compact.FailureRatioHealthy` — 🎯T167: a closed breaker only rules out
the systemic case where every tick fails for one reason, so a steady
drizzle of failures used to read as healthy; the check now warns past
0.20 and fails past 0.50, once enough compactions have run to judge).
Deferred ticks do not quarantine a session (🎯T163);
`op=compactor` is the diagnostic, and prints the same threshold the
check enforces.

*Is historical compression finishing?* — `compress.backfill` (🎯T162 —
phase plus leftover row count; VACUUM is manual). It reads the worker's
published state rather than querying: it used to run a dozen aggregates
per Fast tick, which cost ~12s on a busy daemon. `op=compress_status`
has the byte breakdown when you want it.
Outstanding is membership (`z IS NULL`) filtered by the stored
`plain_len`, never a live `SUM(length(blob))` — that scan was most of a
95-second `/health`. A family whose only residue is rows **below** the
compression threshold reports healthy: they stay plain forever and a
check that can never return to OK is one people stop reading. After an
upgrade the detail may add "N rows unmeasured, byte totals provisional"
while a background pass measures stored lengths; that is disclosure, not
a fault, and it clears itself (🎯T173). A family that reports done with a
plain residue left names the reason (🎯T169).

*What is it costing?* — `budget.projection` (month-end projection
against the cap, or "unpriced" with no rate card), `budget.throttle`
(whether mnemo is throttling its own agents).

*Is anything accumulating?* — `backup.disk` (🎯T158 — the backup
directory's bytes on disk against the bytes retention accounts for;
warns on more than 1 GiB unaccounted, or more snapshots than `keep`
implies), `images.embedder` (🎯T121 — whether the CLIP image embedder
ran or was skipped and why: disabled by config, no `uv`, no helper
script, or running with per-outcome counts; failures are never retried
past their attempt budget, and are also queryable in
`image_embedding_attempts`).

Three surfaces expose the same report:
- **`mnemo_ops` (op=doctor)** (MCP) — runs the full suite on demand: the single
  "is mnemo healthy, and what do I do about it" call.
- **`GET /health`** — the JSON report; backs the dashboard **health
  page** at `http://localhost:19419/#health` (issues sorted by severity,
  with copy-remediation and file-a-fix affordances). It serves the
  scheduler's most recent result for each check and runs nothing, so it
  answers immediately however slow a check is. Results are up to a few
  minutes old for Fast checks and up to an hour for Full ones: each carries
  `checked_at`, and the `X-Mnemo-Health` header says `snapshot` or `live`.
  `GET /health?fresh=1` runs every check now.
- **OS notifications** — on a transition *into* fail severity, a native
  notification (macOS `osascript` / `terminal-notifier`; local-only, no
  network) deep-links the health page. **Opt-out**: enabled by default,
  fail-only, deduped with a 6h re-notify cooldown. Silence with
  `"disable_health_notifications": true` in `~/.mnemo/config.json`.

(There is also a one-shot `mnemo diagnose` CLI subcommand for a
terminal health check.)

**Duplicate entries (🎯T170).** Packing a row NULLs `raw`, which NULLs
the generated `uuid` column and drops the row out of
`idx_entries_session_uuid` — a partial index, `WHERE uuid IS NOT NULL`.
An insert that did not bind `uuid_m` then conflicted with neither index
and landed a second copy. The insert path now chooses its statements by
schema shape rather than codec readiness, probing for **every** column
the modern INSERT binds — not just `uuid_m`, since a 0.96-shaped schema
already had that one. A deferred upgrade can add columns after the first
writer starts, so a boot that probes during the backup window caches
"legacy" for the process lifetime and the AFTER INSERT trigger fills the
new columns once the migration lands. To clear rows already written:
`mnemo_ops op=dedupe_entries` (add `apply=true`; it reports and changes
nothing otherwise), or `mnemo dedupe-entries --apply` offline with the
daemon stopped. Idempotent. Space returns to the filesystem only after
a VACUUM.

**Resilience (🎯T84).** A background task that fails repeatedly — the
compaction watcher when every tick fails (a missing summariser cwd,
`claude` off PATH), or a stream reconciler that keeps erroring — trips a
circuit-breaker and backs off for a cooldown instead of retrying hot.
This stops one broken task from burning CPU and contending the SQLite
writer, so it can never starve ingestion. A tripped breaker surfaces as
a fail-severity `mnemo_ops` (op=doctor) check.

The breaker only catches the systemic case — *every* tick failing for
one reason. A sustained minority of failures never trips it, so
`compactor.breaker` also judges the lifetime failed/compacted ratio
(🎯T167). Both signals matter: the breaker for "everything is broken",
the ratio for "a stubborn subset keeps failing and nothing said so".

## Index freshness

Search answers from the index. `mnemo_status` is how you tell whether
ingest is behind the files on disk. A transcript rewritten without a
size or mtime change is not re-read. Agents still need not guess which
repos mnemo has seen: on daemon startup, every repo-level stream is
walked, as follows.

On daemon startup, every repo-level stream (`targets`, `audit`, `plans`,
`claude_configs`, CI) performs a filesystem-walk backfill rather than
enumerating repos from session history alone. Sources are:

1. **Workspace roots** — configured via `~/.mnemo/config.json`
   (`workspace_roots: ["/path/to/work"]`). Defaults to `~/work`. Each
   root is walked for `.git` entries to discover repos.
2. **Session metadata** — any repo reached through a Claude Code
   session's `cwd` is also included, so repos outside the workspace
   roots are not lost.

The union is the discovery set. While the daemon is stopped, any
changes to `docs/targets.md`, `docs/audit-log.md`, `CLAUDE.md`,
`.planning/**/*.md`, or new repos created under a workspace root are
picked up automatically on the next startup — no manual re-index.

Per-stream coverage is surfaced via `mnemo_status` and `mnemo_stats`
under the `streams` key:

```json
{
  "streams": [
    {"stream": "audit",          "files_indexed": 38, "files_on_disk": 38, "last_backfill": "2026-04-12T11:55:59Z"},
    {"stream": "claude_configs", "files_indexed": 52, "files_on_disk": 52, "last_backfill": "2026-04-12T11:55:59Z"},
    {"stream": "plans",          "files_indexed": 10, "files_on_disk": 10, "last_backfill": "2026-04-12T11:55:59Z"},
    {"stream": "targets",        "files_indexed": 10, "files_on_disk": 18, "last_backfill": "2026-04-12T11:55:59Z"}
  ]
}
```

`files_on_disk` counts the artefacts discovered under the workspace
roots; `files_indexed` counts how many actually landed in the index.
Non-zero drift (on_disk > indexed) typically indicates a parse error or
an empty source and is surfaced, not hidden.

## Common Patterns

- **What's been happening?**: `mnemo_status` — repos, sessions, and conversation excerpts from the last 7 days
- **Find a repo on disk**: `mnemo_repos` with `filter: "mnemo"` — returns the filesystem path
- **Find related repos**: `mnemo_repos` with `filter: "marcelocantos/sql*"` — glob matching
- **Find past decisions**: `mnemo_search` with query `"decided to" OR "went with" OR "chose"`
- **Recent work on a repo**: `mnemo_sessions` with `repo: "org/repo"` and `limit: 5`
- **Read a specific session**: `mnemo_sessions` to find the ID, then `mnemo_read_session`
- **What files were edited**: `mnemo_query` with `SELECT DISTINCT tool_file_path FROM messages_v WHERE tool_name = 'Edit'`
- **What commands were run**: `mnemo_query` with `SELECT tool_command FROM messages_v WHERE tool_name = 'Bash'`
- **Search within a repo**: `mnemo_search` with `repo: "mnemo"` and a query term
- **Trace a work span across /clear**: `mnemo_compacted_session` with any session ID — distilled summaries plus the live addenda tail; `session_chains` via `mnemo_query` for the linked-session graph
- **Which sessions are live?**: `mnemo_sessions` — live sessions are annotated with `[LIVE pid=NNNNN]`
- **Custom analytics**: `mnemo_query` with SQL — e.g., message volume by day, most active projects
