# mnemo

Searchable memory across coding-agent session transcripts. Runs as a
persistent MCP server — available in every agent session.

mnemo indexes Claude Code (`~/.claude/projects/`), Codex CLI
(`~/.codex/sessions/`), Grok CLI (`~/.grok/sessions/`), Cursor
Agent (`~/.cursor/projects/**/agent-transcripts/`), and Oh My Pi
(`~/.omp/agent/sessions/`) transcripts
into a realtime SQLite FTS5 index, and exposes a deliberately small
set of MCP tools — 16, sized to what agents actually use (🎯T143,
🎯T143.1, 🎯T156).
New transcripts are picked up automatically via filesystem watching. A
browser dashboard is served on the same port at `http://localhost:19419`
— no separate process or build step required.

**What it indexes:**

- **Session transcripts** — Claude, Codex, Grok, Cursor, and Oh My Pi
  (tagged `session_meta.source`); all content block types (text, tool use,
  tool results, thinking), with full-text search and surrounding context
- **Images** — inline and file-path images from transcripts, with AI
  descriptions and Apple Vision OCR. CLIP embeddings for semantic and
  visual-similarity search run only when `image_embeddings.enabled`
  is true, and the embedder ships in the source tree only.
- **Git commits** — full history from all tracked repos, searchable by
  message, author, date
- **GitHub PRs and issues** — backfilled via `gh` CLI across all repos
  in session history
- **CI/CD runs** — GitHub Actions history with failure log indexing
- **Project documentation** — markdown, plain text, and PDF files from
  `docs/`, `design/`, `notes/`, repo root, and more
- **Auto-memory files** — cross-project memory search across all
  `~/.claude/projects/*/memory/` directories
- **Skills** — `~/.claude/skills/*.md` discovery and search
- **CLAUDE.md configs** — project instructions from all repos
- **Convergence targets** — `docs/targets.md` from all repos
- **Implementation plans** — `.planning/` directories from all repos
- **Audit logs** — `docs/audit-log.md` from all repos
- **Decisions** — automatically detected proposal+confirmation pairs
  across all sessions

**What else it does:**

- **Live session monitoring** — per-session CPU%, RSS, and memory
  pressure for active Claude Code processes
- **Session chain detection** — links `/clear`-bounded sessions into
  continuous work spans, with definitive detection for live transitions
  and heuristic fallback for historical sessions
- **Context compaction** — background summariser preserves context
  across `/clear` boundaries; `mnemo_ops` (op=restore) retrieves it
- **Token usage analytics** — aggregated input/output/cache tokens with
  cost estimates, grouped by day, model, or repo
- **Pattern discovery** — analyses transcript history to find workaround
  patterns suggesting missing features
- **Raw SQL access** — read-only queries against the full database,
  including sqldeep nested syntax for hierarchical JSON output. This is
  the entry point for the indexes above that have no dedicated tool.

## Dashboard

Open `http://localhost:19419` in a browser after starting mnemo. The
dashboard is embedded in the binary — no separate install needed.

**Row 1 — Index overview**
Session and message counts, hourly token rate, subagent session count,
and DB health (file size, all-time cost, images, decisions, git commits).

**Row 2 — Cost and activity**
Cost by model, cost by repo, daily cost (today and yesterday), and
recent activity by repo.

**Row 3 — Sessions**
Scrollable conversation list (filterable by session type) alongside a
live session monitor that polls running `claude` processes every 5s and
correlates them with session metadata.

**Row 4 — Context pressure**
Per-session peak context window usage, colour-coded green / orange / red,
scrollable when more than four rows are present.

Dark/light theme is toggled via the button in the top-right corner and
persisted in `localStorage`.

## Quick start

Tell your agent:

```
Install mnemo from https://github.com/marcelocantos/mnemo — brew
install, start the service, register it as an MCP server, and
restart the session. Follow the agents-guide.md in the repo.
```

Or do it yourself:

```bash
brew install marcelocantos/tap/mnemo
brew services start mnemo
claude mcp add --scope user --transport http mnemo http://localhost:19419/mcp
# or: grok mcp add --transport http mnemo http://localhost:19419/mcp
```

Then confirm the server is listening (`lsof -iTCP:19419 -sTCP:LISTEN`)
and restart your agent session. Do **not** probe `/mcp` with
`curl` — MCP endpoints only answer POST with a JSON-RPC body. After
restart, call `mnemo_stats` to confirm the tools are live. Other
clients: see [Registering as an MCP server](#registering-as-an-mcp-server).

## Install

### macOS

```bash
brew install marcelocantos/tap/mnemo
```

### Windows

Download the installer for your architecture from the
[releases page](https://github.com/marcelocantos/mnemo/releases/latest)
— `mnemo-<version>-windows-amd64-setup.exe` for Intel/AMD PCs or
`mnemo-<version>-windows-arm64-setup.exe` for Copilot+ / Surface Pro
X / other Windows-on-ARM devices — and double-click it. The
installer:

- copies `mnemo.exe` to `C:\Program Files\mnemo\`,
- registers mnemo as a Windows Service (auto-start on boot,
  restart-on-failure, survives logoff / battery / sleep),
- patches `%USERPROFILE%\.claude.json` with an MCP URL that includes
  `?user=<your username>` so the service routes requests to your
  home directory correctly,
- shows up in **Add/Remove Programs** as `mnemo` for a clean uninstall.

No terminal required. Restart your Claude Code session after install.

### Build from source

Requires Go and CGo for SQLite:

```bash
make build
```

`make build` publishes `bin/mnemo` by rename. Do not `go build -o bin/mnemo`:
overwriting that path in place makes macOS kill a signed copy that is running.

On Windows, CGo requires a MinGW-w64 or LLVM clang toolchain on the
PATH — Go cgo does not use MSVC. The simplest setup is
[MSYS2](https://www.msys2.org/) with the `mingw-w64-x86_64-toolchain`
package. Release binaries from the GitHub release page are statically
linked and have no external runtime requirements. Live-session
discovery (`/api/whatsup`, `lsof`-based liveness) degrades gracefully
on Windows; transcript indexing and all query tools work identically.

## Running

**As a service** (recommended — survives reboots):

```bash
brew services start mnemo       # macOS: LaunchAgent sh.brew.mnemo
```

On Windows the installer registers mnemo as a Windows Service
(`sc query mnemo` to inspect, services.msc to manage). The service
runs as LocalSystem and routes each request to the right user's
home based on the `?user=<name>` query parameter on the MCP URL —
written into `%USERPROFILE%\.claude.json` automatically by the
installer.

Logs on macOS: `$(brew --prefix)/var/log/mnemo.log`.

**Under your own LaunchAgent, from a fixed path** (macOS, optional):
macOS keys a privacy grant (removable volumes, Automation) to a
program's real path, and Homebrew's path contains the version, so
every upgrade asks for the grants again. `launchd/install.sh` replaces
the Homebrew service with the LaunchAgent `com.marcelocantos.mnemo`.
Where the `daemon-pin` tool is on `PATH`, the agent runs the installed
release from a signed copy under `~/.local/libexec/pinned/mnemo`,
refreshed on the first start after each `brew upgrade`; without it the
agent runs Homebrew's binary. It stops `brew services` mnemo first and
keeps the same log, port and environment. After that, never
`brew services start mnemo` — it would run a second daemon on the same
database.

> **PATH note for service deployments**: the compactor shells out to
> the configured summariser CLI. With `summariser.provider` unset, that
> is `grok` when the binary resolves, otherwise `claude`. A machine with
> neither binary logs
> `compact: claude subprocess spawn failed — executable not found in PATH`
> (the log line still says "claude"). Services (launchd, supervisord)
> inherit a minimal `PATH`. The Homebrew formula's service block sets
> `PATH` to include `$(brew --prefix)/bin` and `~/.claude/local`
> automatically. If you run mnemo via a custom plist or supervisord
> program, put the chosen binary on `PATH`: `grok`, or `claude` under
> `$(brew --prefix)/bin` or `~/.claude/local`.

**Manually**:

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

## Reopening a past conversation

You rarely have a session id to hand. Describe the conversation instead
and mnemo opens a terminal tab in the directory that session ran in,
resuming it there:

```bash
mnemo resume                    # pick up the most recent session
mnemo resume mnemo              # newest session in a matching repo
mnemo resume latest:yourworld
mnemo resume 84369401           # an id or unique prefix; exact wins
```

It prints which session it chose, because you did not name one exactly.
Reopening happens in the session's **own** working directory — a
conversation is about a working tree, and resuming it somewhere else
hands the agent context that contradicts its own transcript. A directory
that has since been deleted is reported rather than silently substituted.

Claude Code (`claude --resume`), Grok CLI (`grok --resume`), Cursor
Agent (`agent --resume`), Oh My Pi (`omp --resume`), and Codex
(`codex resume`) sessions resume. Codex and ChatGPT tags both use
`codex resume`, and only a UUID session id is accepted; a non-UUID
is refused by name so it cannot be taken as a session title.

The same resolution is available over HTTP at `POST /api/session/go`, which is
usually the better route: ask mnemo to find the conversation, then ask it
to open the one you meant.

Requires the daemon to be running (it owns the terminal automation
grant), and iTerm2 on macOS.

## Upgrading

**macOS (Homebrew)**:

```bash
brew upgrade marcelocantos/tap/mnemo
brew services restart mnemo          # or: launchctl kickstart -k gui/$(id -u)/sh.brew.mnemo
```

Under the LaunchAgent from `launchd/install.sh` (see below), restart
with `launchctl kickstart -k gui/$(id -u)/com.marcelocantos.mnemo`
instead. `brew services restart mnemo` there starts a second daemon.

The restart is not optional. `brew upgrade` replaces the binary on
disk but leaves the running daemon on the old one, so skipping it
looks like a successful upgrade that changed nothing.

**Windows**: download the current installer from the
[latest release](https://github.com/marcelocantos/mnemo/releases/latest)
and run it — the same installer used for a fresh install. It stops the
service, replaces the binary, and restarts it.

You do **not** need to re-register the MCP server or re-run
`register-mcp`: the registration is a stable URL. A running agent
session reconnects on its own once the daemon is back.

Confirm the new binary is the one actually serving:

```bash
mnemo --version
```

or check the `upgrade.available` entry in `mnemo_ops` (op=doctor) / `GET /health`,
which reports the running version against the latest release.

### The first start after an upgrade may take a while

When a release changes the database schema, mnemo takes a
**pre-migration backup before applying it** — a full compressed
snapshot, so an upgrade can never be the thing that loses data. On a
20 GB index that runs a couple of minutes, most of it the `VACUUM INTO`
that produces the consistent snapshot.

Snapshots are multithreaded-zstd `.db.zst`, decompressed and checked
before the previous one is retired. The daily pool keeps one snapshot
(`backup.keep_dailies`, default 1). Manual snapshots (`op=backup_now`)
are a separate pool (`backup.keep_manual`, default 2). The nightly run
does not delete a manual snapshot (🎯T158, 🎯T159). Older `.db.gz`
snapshots stay restorable. Backups are
reachable through `mnemo_ops` (`op=backup_status`, `op=backup_now`).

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

Every path that takes a snapshot applies retention — the daily worker,
`op=backup_now`, and the pre-migration backup — and retention also runs
on its own at startup and each cycle, so a run of failed backups or a
day of migrations cannot quietly accumulate snapshots. The daemon
additionally sweeps its own stranded scratch files (`.backup-*.db` left
by a backup that was killed mid-`VACUUM`) once they are over six hours
old; that sweep runs even when backups are disabled, because the residue
belongs to backups that already ran. `op=backup_status` reports total
bytes in the directory alongside the retained snapshots, and the
`backup.disk` health check warns when they diverge materially — the gap between
"retention is working" and "the directory is enormous" is where 187 GB
once hid.

The daemon serves throughout, on the *old* schema, and says so:

```
schema upgrade deferred to background (store serving on current schema)
```

`mnemo_ops` (op=doctor)'s `schema.upgrade` check reports the same thing. This is
normal, and it is the one moment worth **not** restarting the daemon —
let the backup and migration finish. Search and the MCP tools keep
working the whole time.

After the schema is current, historical plaintext rows pack in the
background (🎯T162). Watch `compress.backfill` in `mnemo_ops`
(op=doctor) for phase and outstanding plain bytes — a membership count
against stored lengths rather than a live scan of every blob, which is
what made `/health` fast in v0.97.0. Straight after an upgrade the check
may add "N rows unmeasured, byte totals provisional" while a background
pass measures those lengths; it clears itself. Repacking does not
return space to the filesystem — VACUUM stays a manual operator step.

The packer is built to stay out of the way: rows are compressed outside
the write transaction, the pause between batches scales with what each
batch cost, and the write-ahead log is checkpointed as it goes, so a
multi-hour pack does not make the daemon unresponsive. A row that cannot
be written is skipped and reported rather than stranding the rest.

If the index ever holds duplicate copies of the same transcript entry,
`mnemo_ops op=dedupe_entries` reports them and `apply=true` removes
them; `mnemo dedupe-entries --apply` does the same offline with the
daemon stopped. Both are idempotent.

### Auto-upgrade (opt-in)

```json
{ "auto_upgrade": { "enabled": true, "quiescence": "5m" } }
```

Off by default. When enabled, mnemo watches for new releases and
applies them during a quiet window, preserving open connections. Only
**Homebrew non-Windows** installs actually auto-apply; every other
install (Windows, source builds) stays notify-only regardless of this
setting, surfacing the new release through `upgrade.available` and
leaving the upgrade to you.

## Registering as an MCP server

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

Restart your agent session after registration — tools registered
mid-session are not picked up.

Before restarting, confirm the server is listening:

```bash
lsof -iTCP:19419 -sTCP:LISTEN
```

Do **not** use `curl` to probe `/mcp` — MCP endpoints only respond to
POST requests with a JSON-RPC body. After restart, call `mnemo_stats`.

## Vault export (optional)

Export your knowledge graph as Markdown notes compatible with Obsidian
and Logseq. Human annotations sync back into mnemo's FTS5 search within
~2 seconds. Zero overhead when disabled.

Add to `~/.mnemo/config.json`. The daemon watches the file and adopts
`vault_path` in place — no restart, no tool call:

```json
{
  "vault_path": "~/Documents/mnemo-vault",
  "vault_layout": "v2"
}
```

`vault_layout` controls the directory structure:
- `"v2"` — writes under `<vault>/_mnemo/` (new default for fresh vaults)
- `"v1"` — legacy root layout (flat files at vault root)
- `"both"` — dual-write during migration (default when upgrading from v1)

Upgrading from v0.48.x or earlier? mnemo auto-detects an existing v1 vault
and sets the default to `"both"`. A `_mnemo/MIGRATION.md` guide is written
once. When ready, set `vault_layout: "v2"` to complete the migration.

Full setup guide: [`internal/vault/README.md`](internal/vault/README.md)

## MCP Tools

### Transcript search and browsing

| Tool | Description |
|---|---|
| `mnemo_search` | Full-text search with context (like `grep -C`). Repo filter, configurable before/after context. |
| `mnemo_sessions` | List sessions by recency; filter by project, repo, work type, or session type |
| `mnemo_read_session` | Read messages from a specific session (supports prefix IDs) |
| `mnemo_compacted_session` | Distilled view of a session — compaction summaries plus the live addenda tail past the latest cursor |
| `mnemo_recent_activity` | Per-repo summary of recent session activity with work types and topics |
| `mnemo_status` | Rich status report: repos, sessions, and conversation excerpts, plus a transcript-ingest freshness/lag diagnostics block |
| `mnemo_ops` (op=doctor) | Self-diagnostics: per-check health report (ok/warn/fail + remediation) — summariser workdir, `claude` on PATH, configured roots, the compaction circuit-breaker, ingest backfill-since-startup, compression backfill (`compress.backfill`), db responsiveness. Same data backs `GET /health`, the dashboard health page, and opt-out OS notifications |
| `mnemo_session_structure` | Structural summary of a session — counts of entry types, stop_reasons, content-block kinds, tool names |
| `mnemo_locate_uuid` | Locate any entry by full or prefix UUID across six uuid sources, with surrounding context |

### Convergence and threads

| Tool | Description |
|---|---|
| `mnemo_rework_history` | Prior rework attempts for a bullseye target, most recent first — feed to `bullseye_rework` so a retry does not repeat a failed approach |
| `mnemo_thread` | Thread navigation: `op=list\|show\|new\|archive\|go`. Same data as the daemon's `/api/thread/*` endpoints, which the menubar app uses |

### External source indexing

mnemo indexes docs, commits, PRs, issues, CI runs, plans, skills and
memories alongside transcripts. These have **no dedicated tools** — they
are reachable through `mnemo_search` (which spans them by default) and
`mnemo_query`. 🎯T143.1 removed twelve narrow tools that had no consumer
in four months; the indexes behind them stayed.

### Analytics and observability

| Tool | Description |
|---|---|
| `mnemo_usage` | Token usage analytics with costs, grouped by day/model/repo/session/block. Reports what it excludes: unpriced models and undeduplicable sources |
| `mnemo_hours` | Attended hours, agent hours, and unattended agent hours per project and day; reports provenance and degraded inputs |

### Database

| Tool | Description |
|---|---|
| `mnemo_query` | Read-only SQL or sqldeep nested syntax against the full database. Call `mnemo_query(describe=true)` — or read the `mnemo://schema` resource — for the table/column catalogue, generated from the live database so it cannot drift (🎯T156). Read message text through `messages_v`, doc content through `docs_v` and entries through `entries_v`: those columns are zstd-compressed per row (🎯T151, 🎯T152) and the bare column is empty for compressed rows. **For aggregates and filters on a materialised field, read `entries.<field>_m` on the base table instead** — `entries_v`'s `COALESCE` cannot use an index, so a query through the view scans every row (🎯T179) |
| `mnemo_repos` | List repos with paths, session counts, last activity. Supports globs. |
| `mnemo_stats` | Index statistics — sessions and messages by type |

### Context restoration

| Tool | Description |
|---|---|
| `mnemo_ops` (op=restore) | Retrieve compacted context from prior `/clear` boundaries |

### Vault

Configure `vault_path` in `~/.mnemo/config.json` to export the knowledge
graph as Markdown (Obsidian/Logseq-friendly). Layout lives under
`_mnemo/` in v2. **Themes** (🎯T64.8) cluster decisions, compactions,
patterns, and user notes via local TF-IDF by default; set
`vault_clustering.engine: "embeddings"` and/or
`vault_clustering.label.engine: "llm"` to opt into Voyage / Anthropic
(keys alone never open egress). Design:
[`docs/design/vault-clustering.md`](docs/design/vault-clustering.md).

| Tool | Description |
|---|---|
| `mnemo_vault` | `op=status\|sync\|gc\|migration_doc\|bridge_list\|recluster\|themes_inspect\|themes_pin\|themes_split\|themes_merge`. Requires `vault_path` |

### Runtime configuration

Configuration is **file-only** (🎯T156): `~/.mnemo/config.json` is the
only writer, and there is no config tool. The daemon watches the file
and adopts most changes in place. Run `mnemo --help-config` for the
schema — it is generated from the config struct, split into keys adopted
live and keys needing a restart, and a build-time ratchet fails if a
field is undocumented.

The tool this replaced cost ~944 tokens of every session's context for
twelve calls across four sessions, and its write path made the daemon a
second writer of the file.

For full parameter documentation, see [`agents-guide.md`](agents-guide.md)
or run `mnemo --help-agent`.

## Tools from the command line

Every MCP tool is also a shell command: drop the `mnemo_` prefix and
hyphenate the rest.

| Command | Purpose |
|---|---|
| `mnemo search` | Search across indexed corpora |
| `mnemo sessions` | Browse recent sessions |
| `mnemo read-session` | Read a session by id, prefix, repo, or latest shorthand |
| `mnemo compacted-session` | Read summaries and the addenda tail |
| `mnemo session-structure` | Inspect session structure |
| `mnemo locate-uuid` | Find an entry by UUID |
| `mnemo recent-activity` | Activity by repository |
| `mnemo status` | Index freshness and session status |
| `mnemo stats` | Index totals |
| `mnemo repos` | Repository inventory |
| `mnemo usage` | Token usage and estimated costs |
| `mnemo hours` | Attended and agent hours |
| `mnemo query` | Read-only SQL and schema catalogue |
| `mnemo rework-history` | Prior attempts at a target |
| `mnemo vault` | Vault status, export, and maintenance |
| `mnemo ops` | Operational diagnostics and controls |
| `mnemo thread` | List, show, create, archive, and open threads |
| `mnemo resume` | Reopen a session in its working directory |
| `mnemo budget` | Spend, projection, and throttle state |
| `mnemo register-mcp` | Register this daemon with a client |
| `mnemo unregister-mcp` | Remove a client registration |
| `mnemo install-service` | Install the OS service definition |
| `mnemo uninstall-service` | Remove the OS service definition |
| `mnemo diagnose` | Check the daemon and registrations |
| `mnemo print-endpoint` | Print the MCP endpoint |
| `mnemo print-federated-addr` | Print the mTLS listen address |
| `mnemo ping-peer` | Probe a federation peer |
| `mnemo edge` | Manage federation edges |
| `mnemo replay-files` | Rebuild files from transcripts and file snapshots into a quarantine tree, with a verdict for each |
| `mnemo file-snapshots` | Show what the file snapshot store holds |
| `mnemo dedupe-entries` | Remove duplicate rows while the daemon is stopped |

```bash
mnemo search qr pairing protocol --repo mnemo --limit 5
mnemo status --days 3
mnemo usage --days 7 --group-by model
mnemo read-session 08ddee56 --limit 20
mnemo ops doctor
```

`mnemo --help` lists the commands; `mnemo <command> -h` shows one
command's flags. Generated tool commands run against the running daemon
and do not open the database. Four commands do not: `mnemo thread`
list/show/new/archive read the thread files with the daemon stopped
(`thread go` still uses the daemon); `mnemo dedupe-entries` opens the
database and is meant to run with the daemon stopped; `mnemo
replay-files` opens it read-only. `mnemo file-snapshots` reads only its
own store. If the daemon is not running, a
generated tool command says so. `--json` returns the daemon's
`{"ok": …, "text": …}` envelope, and a tool that reports an error exits
non-zero.

The command surface is derived from the tools' own schemas rather than
written by hand, so it cannot drift from what an agent sees.

### Operational commands

Use these through `mnemo ops <op>` or `mnemo_ops(op=...)`:

| Operation | Purpose |
|---|---|
| `op=doctor` | Run health diagnostics |
| `op=compactor` | Inspect the compaction queue and breaker |
| `op=divergence` | Report gaps between desired and indexed state |
| `op=backup_status` | Inspect retained and staged backups |
| `op=backup_now` | Take a retained snapshot |
| `op=restore` | Retrieve compacted context; requires a session id |
| `op=budget` | Budget, projection, throttling, and top agent trees |
| `op=agent_trees` | Attribute cost to whole agent trees |
| `op=compress_status` | Compression accounting and backfill state |
| `op=compress_train` | Train a compression dictionary |
| `op=compress_gc` | Repack historical rows |
| `op=dedupe_entries` | Inspect duplicates; `apply=true` removes them |

### Budgeting and outbound calls

Set a monthly cap in `~/.mnemo/config.json`:

```json
{
  "pricing": { "enabled": true },
  "budget": { "monthly_cap_usd": 500, "timezone": "Australia/Sydney" }
}
```

`mnemo budget`, `mnemo_ops(op=budget)` and the dashboard report spend,
projection and soft-limit throttling. Throttling delays work mnemo starts
itself; it does not stop agents started independently by the owner.
`mnemo_ops(op=agent_trees)` attributes a fan-out's aggregate cost. With no
rate card enabled, usage remains counted but unpriced, rather than $0.

Transcript ingestion reads local files. Enrichment has separate controls:

| Outbound path | Default and control |
|---|---|
| Admin cost reconciliation | Off; needs `cost_reconciliation.enabled=true` and an admin API key |
| Model rate card | Off; `pricing.enabled=true` allows its public download |
| CLIP models/dependencies | Off; `image_embeddings.enabled=true` allows downloads |
| Vault embeddings and LLM labels | Local heuristic/bigram defaults; hosted engines require their config choice and API key |
| Federation | Off unless `linked_instances` names peers |
| Compaction and summary review | Historical enabled default; `summariser.disabled=true` stops them |
| Streaming spans | Off; enabled explicitly by `streaming_segmentation.enabled` |
| Image descriptions | Historical enabled default when Claude is installed; `image_description.disabled=true` stops new calls live |
| GitHub mirrors | Session-discovered GitHub repos are polled when authenticated `gh` is available |

A key alone does not enable the features that require both configuration
and a key. The historical model-worker and GitHub defaults above are
exceptions to an all-opt-in posture. See the provider-path audit and
per-feature details in [CLAUDE.md](CLAUDE.md#external-api-egress).

## Federation across linked instances

Multiple mnemo daemons (different machines, different Claude Code
projects) can be peered so a single query reaches every host's index.
mTLS authentication, per-peer pinned trust, parallel fan-out, graceful
degradation under peer failure.

### Setup

On each host, start the daemon with `mnemo --federated-addr=:19420` to enable
the mTLS listener (disabled by default). Choose a different bind address if
needed, and use the same port when sharing the URL below.

1. Generate the local mTLS material and print the public cert:

   ```bash
   mnemo print-endpoint > /tmp/<hostname>.pem
   ```

   First invocation generates `~/.mnemo/endpoint/{cert.pem,key.pem}`
   (key mode 0600, ECDSA P-256, 10-year validity, regenerated on
   corruption or expiry).

2. Distribute that PEM to peer hosts. Each peer drops it into its
   own `~/.mnemo/peers/<name>.pem` (any name is fine; it's the
   filename the peer uses to refer to this host).

3. Print this host's federation URL:

   ```bash
   mnemo print-federated-addr
   # → https://<hostname>:19420/mcp
   ```

4. On each peer, declare the link in `~/.mnemo/config.json`:

   ```json
   {
     "linked_instances": [
       {
         "name": "alice",
         "url": "https://alice.example:19420/mcp",
         "peer_cert": "alice"
       }
     ]
   }
   ```

   `peer_cert` is either the basename of the file under
   `~/.mnemo/peers/` (without `.pem`) or an inline PEM block. Validation
   fails loud at startup on duplicate names, non-https URLs, or
   unresolvable certs.

5. Restart the daemon (`brew services restart mnemo`).

6. Verify with `mnemo ping-peer <name>` — invokes `mnemo_stats` on the
   peer over mTLS and prints the response.

### Behaviour

When `linked_instances` is non-empty, four read-shaped tools
(`mnemo_search`, `mnemo_sessions`, `mnemo_recent_activity`,
`mnemo_rework_history`) wrap their response in a `FanoutEnvelope`:

```json
{
  "local": <local result>,
  "peers": [{"instance": "alice", "result": <alice's result>}],
  "warnings": [{"instance": "bob", "error_kind": "timeout", "message": "..."}]
}
```

Slow or offline peers drop into `warnings[]` with a typed
`error_kind` (`timeout`, `connection_refused`, `tls_handshake`,
`server_error`, `malformed_response`, `connect_failed`); the local
response returns regardless. Per-peer timeout default 5s.

Every other tool bypasses federation — write- and control-shaped ones,
plus read-shaped ones whose result format does not merge into buckets
(`mnemo_ops`, `mnemo_query`, `mnemo_stats`, `mnemo_status`,
`mnemo_vault`, `mnemo_thread`, `mnemo_repos`, `mnemo_read_session`).

When `linked_instances` is empty or absent, outbound federation is disabled and
all tools return their original local-only response shape unchanged
(backwards-compatible).

## Workflows mnemo enables

mnemo's tools are building blocks. Some examples of what you can build
on top of them:

- **Context restoration after `/clear`** — use `mnemo_ops` (op=restore) to
  retrieve compacted summaries from prior conversation spans, so a
  fresh session can pick up where the last one left off
- **"Where are we?" briefings** — combine `mnemo_recent_activity` and
  `mnemo_search` to generate a summary of recent work across repos
  after being away
- **Convergence evaluation** — query `mnemo_recent_activity` to
  understand recent movement before assessing whether targets are on
  track
- **Cross-repo knowledge lookups** — search memories, configs, targets,
  and plans from any project without leaving your current session
- **Session forensics** — replay decisions with
  `mnemo_search(kinds: "decision")`, or audit what commands were run
  with `mnemo_query` over `messages.tool_command`
- **Custom dashboards** — use `mnemo_query` with SQL or sqldeep syntax
  to build project-specific analytics (message volume, tool usage
  patterns, active repos)

These workflows can be codified as Claude Code
[skills](https://docs.anthropic.com/en/docs/claude-code/skills) for
one-command invocation.

## Agent guide

If you use an agentic coding tool, run `mnemo --help-agent` for the
full agent guide, or include
[`agents-guide.md`](agents-guide.md) in your project context.

## Licence

Apache 2.0 — see [LICENSE](LICENSE).
