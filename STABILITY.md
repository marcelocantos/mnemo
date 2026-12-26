# Stability

## Stability commitment

Once mnemo reaches 1.0, backwards compatibility becomes a binding
contract. Breaking changes to the CLI interface, MCP tool signatures,
configuration, or database schema will not be made without forking to a
new product. The cut requires the agent's `## 1.0 judgment`, under
`/release` B.3a, and the last breaking release is v0.85.0. The
retired rule was that the pre-1.0 period existed to get these surfaces
right before the cut.

## Annotation key

- **Stable** — the owner will fork the product rather than break this
  promise after 1.0.
- **Needs review** — may still be true after 1.0. A non-empty pile is
  not a failed gate.
- **Fluid** — may still be true after 1.0. A non-empty pile is not a
  failed gate. Used here for a shape the catalogue already treats as
  unsettled.

## Interaction surface catalogue

Snapshot as of v0.33.0, amended for the 🎯T143 tool-surface reduction
(see the v0.84.0 and v0.85.0 notes below).

**v0.88.0 note**: Default local MCP/API bind is dual-stack loopback
(`tcp4 127.0.0.1:19419` and `tcp6 [::1]:19419`) instead of all
interfaces. The implicit default uses the `localhost:19419` sentinel
and expands before listen; a missing address family on one side is
non-fatal. Explicit `--addr :19419` remains the deliberate LAN-exposure
bind. Self-check and diagnose URLs target an address that actually
bound. Matches the documented localhost-only trust model for the
auth-less local surface. mTLS federation (`--federated-addr`) is
unchanged.

**v0.84.0 / v0.85.0 note — MCP tool surface reduced from 70 tools to 18
(🎯T143, 🎯T144).** This is the largest breaking change to the tool
surface recorded here. v0.85.0 is the last breaking release this file
names. An audit on 2026-08-07 found
that of 70 registered tools, only 40 had ever been called by an agent and
15 in the previous 30 days, with `mnemo_search` alone accounting for 55%
of all calls.

The reduction landed in two waves. v0.84.0 took 70 → 38 by deleting
dead tools and consolidating families behind an `op` parameter. v0.85.0
took 38 → 18 by deleting a further eighteen tools whose whole function
was to wrap a query shape that `mnemo_query` already expresses, and by
folding two search pathways into `mnemo_search` itself (🎯T144).

*Removed in v0.85.0 as query wrappers with no replacement*:
`mnemo_memories`, `mnemo_skills`, `mnemo_configs`, `mnemo_audit`,
`mnemo_targets`, `mnemo_who_ran`, `mnemo_commits`, `mnemo_prs`,
`mnemo_docs`, `mnemo_synthesis`, `mnemo_chain`, `mnemo_budget`,
`mnemo_agent_trees`, `mnemo_session_go`, `mnemo_whatsup`,
`mnemo_permissions`, `mnemo_discover_patterns`, `mnemo_self`. Every
underlying index is retained and reachable through `mnemo_query`; only
`mnemo_self` lost its mechanism outright, its session-nonce binding
having never worked reliably.

*Folded into `mnemo_search` (🎯T144)*: `mnemo_segments` and
`mnemo_decisions`. Segmentation and decision detection were never
separate domains — they are additional signal about the same
transcripts — so they are now corpora within the one search rather than
parallel entry points. See the `mnemo_search` `kinds` parameter.

*Removed* (no consumer in four months): `mnemo_plans`, `mnemo_ci`,
`mnemo_define`, `mnemo_evaluate`, `mnemo_list_templates`,
`mnemo_images`, `mnemo_get_memory`, `mnemo_tool_result`,
`mnemo_source_drift`, `mnemo_todos`, `mnemo_todo_add`,
`mnemo_todo_set`. The plan, CI and image **indexes are retained** and
remain queryable through `mnemo_query`; only the todo index was removed
with its tools, since nothing else read it.

*Consolidated* behind an `op` parameter, capability-for-capability:
`mnemo_vault` (was 10 `mnemo_vault_*` tools), `mnemo_thread` (was 5),
`mnemo_ops` (was `mnemo_doctor`,
`mnemo_compactor_status`, `mnemo_divergence`, `mnemo_backup_status`,
`mnemo_backup_now`, `mnemo_restore`). `mnemo_note` was consolidated
the same way (was 3) and then **removed entirely** in 🎯T156, along
with `mnemo_config`: configuration became file-only, with the schema
served by `mnemo --help-config` rather than a tool, because the tool
cost ~944 tokens of every session's context for twelve calls across
four sessions and made the daemon a second writer of the config file.
`mnemo_status` and `mnemo_stats`
were deliberately **not** folded in — they carry real traffic, and for
a tool agents already find, a name beats an op.

An unknown `op` returns an error naming the valid ops, and a parameter
belonging to a different op is rejected rather than ignored.
**Stability**: the consolidated tools are Needs review. The `op`
vocabulary may still change. The level may remain after 1.0.

**v0.33.0 note**: Cost-tracking trio (🎯T43 🎯T44 🎯T45) plus
Homebrew formula runtime deps (🎯T47). `mnemo_usage` gains
`group_by="session"` (per-Claude-Code-session aggregation) and
`group_by="block"` (Anthropic's 5-hour billing windows aligned to
UTC hour boundaries — same algorithm ccusage uses); accepts
`since` / `until` RFC3339 params for sub-day windows that override
`days`; surfaces a top-level `freshness` field (timestamp of the
most-recently-ingested assistant message) so polling consumers can
bound staleness. Each row gains a `source` field
(`"estimated"` / `"reconciled"` / `"mixed"`) reporting whether the
cost figure is mnemo's local price-table estimate or reconciled
against Anthropic's authoritative `/v1/organizations/cost_report`
admin endpoint. Reconciliation is a background loop (poll-once-per-
minute when `ANTHROPIC_ADMIN_API_KEY` is set; logs a single warning
and stays dormant when absent). Schema bumps **22 → 24**: PR #68
adds `reconciled_costs (date PK, cost_usd, fetched_at)`. T47:
formula now declares `depends_on "gh"`, `"uv"`, `"tesseract"`,
`"poppler"`, `"mupdf"` and the launchd service block sets a PATH
that covers `/opt/homebrew/{bin,sbin}` and the user's
`.cargo`/`.local`/`.py`/`go`/`.claude/local` bins, so brew-services
no longer hands the daemon a spartan PATH. Phantom `"serve"` arg
dropped from the launchd `run` line as a side-effect (also
satisfies 🎯T39). `diagnose.go`'s daemon-PATH-vs-process-PATH
delta detection removed (the bug it caught no longer occurs).
**Stability**: `since`/`until`/`freshness`/`source` are first-cut
under "Needs review" pending broader real-time-consumer feedback
(🎯T46 verify); `group_by` block/session boundaries follow ccusage
and are intended to remain stable.

**v0.32.0 note**: Two-commit reliability/test release. **MCP keepalive**
(`49e015f`): the local streamable-HTTP server (`:19419`) and the
federated mTLS endpoint (`:19420`) now pass
`server.WithHeartbeatInterval(30*time.Second)` to `mark3labs/mcp-go`'s
`NewStreamableHTTPServer`. Sends a `ping` JSON-RPC frame on each
session's GET (SSE) stream every 30s so OS / NAT / proxy idle timeouts
don't collapse the underlying TCP — fixes the user-visible
`MCP error -32000: Connection closed` that surfaced on the first tool
call after ~3 minutes of idle. No public-surface change; pure
reliability fix. **`mnemo_rework_history` test coverage** (`20203fd`):
the tool itself shipped in v0.31.0 (commit `09a3149`, missed by that
release's STABILITY.md update) and is now fully exercised by tests
plus documented in this catalogue (see `### MCP tools` below).
**Stability**: heartbeat interval is internal; no behavioural promise
on its exact cadence.

**v0.31.0 note**: Two-target follow-up to v0.30.0. **`mnemo_repos`
gains four new per-repo fields** (🎯T40): `Summary` (first
non-blank, non-heading sentence of the repo's root CLAUDE.md, capped
at 120 chars), `LastCommit` (MAX commit_date from indexed
git_commits, second precision), `SummaryVerdict` (latest LLM-review
verdict — see below), `SummaryReviewedAt` (timestamp of that
verdict). Output is now sufficient to replace an externally
maintained `active-projects.md` for the at-a-glance scan; the tool
description calls out this use case. **New background reviewer
worker** (🎯T41): per-user goroutine, ticks every 10 minutes with
60s startup delay, scans every repo with an indexed CLAUDE.md, and
when a cheap-signal trigger fires (≥500 entries since last review,
OR ≥50 entries AND ≥24h since last review) invokes `claudia.Task`
to compare the existing summary against recent activity. Verdict is
one of `current` / `stale` / `rewritten`, recorded in the new
`claude_md_reviews` table with optional `proposed_summary` /
`proposed_claude_md`. Schema bump 22 → **23**. Nothing
auto-applies; `mnemo_repos` annotates summaries with `[stale,
reviewed <ts>]` or `[needs rewrite, reviewed <ts>]` markers.
**Stability**: Fluid — trigger thresholds, verdict vocabulary, and
the marker rendering may still change. The level may remain after 1.0.

**v0.30.0 note**: Eight targets shipped in parallel. Four new MCP
tools — `mnemo_session_structure(session_id)` (🎯T28, structural
counts of entry types / stop_reasons / system subtypes / content-block
kinds), `mnemo_tool_result(session_id, tool_use_id, offset?,
truncate_len?)` (🎯T29, raw tool-result payload lookup with paging),
`mnemo_get_memory(project, name?)` (🎯T30, raw memory file content;
lists when name is omitted), `mnemo_locate_uuid(uuid,
context_before?, context_after?)` (🎯T31, locate any entry by full or
prefix UUID across six uuid sources: entry_uuid, parent_uuid,
top_tool_use_id, parent_tool_use_id, content-block tool_use_id,
content-block tool_result_id). Indexer is now idempotent (🎯T35) —
schema bumped to **22** with a UNIQUE(session_id, raw->>'$.uuid')
constraint + INSERT OR IGNORE; one-shot dedupe migration removes
existing bloat (was ~3.7× on backfill-heavy sessions). Compactor's
launchd PATH issue (🎯T37) — Homebrew formula service block now
sets `PATH=#{HOMEBREW_PREFIX}/bin:#{ENV["HOME"]}/.claude/local:...`
so `claudia.Task`'s `claude -p` subprocess can find the binary; spawn
failures emit a distinct `slog.Error` with the resolved PATH. Watcher
tick observability (🎯T38) — every tick emits a single structured
`compact: tick` line with `outcome` (compacted / nothing_to_compact /
budget_exceeded / failed / skipped_self / skipped_no_session) at
DEBUG/INFO/WARN as appropriate. Team-mnemo design doc (🎯T36) lives
at `docs/design/team-mnemo.md` — research-shaped target, no runtime
change.

**v0.29.0 note (🎯T15)**: Federation across linked mnemo instances.
A second mTLS-authenticated MCP endpoint on `:19420` exposes a
curated read-only tool subset to peer hosts. mTLS material lives
under `~/.mnemo/endpoint/{cert.pem,key.pem}` (self-signed ECDSA P-256,
key mode 0600, regenerated on corruption or expiry); trusted peer
certs go under `~/.mnemo/peers/<name>.pem`. A new
`linked_instances` array in `~/.mnemo/config.json` declares peer
URLs + per-peer pinned certs. New CLI subcommands: `print-endpoint`
(emit local cert.pem for paste-distribution), `print-federated-addr`
(emit URL peers paste into their config), `ping-peer <name>`
(invoke `mnemo_stats` on a configured peer). New flag
`--federated-addr` (originally default `:19420`; now opt-in, empty disables). The v0.29 set that wrapped a response in a `FanoutEnvelope` was nine tools: mnemo_search, mnemo_sessions, mnemo_recent_activity, mnemo_read_session, mnemo_repos, mnemo_query, mnemo_stats, mnemo_status, and mnemo_usage. The current set is the four names in `FanoutToolNames` (`internal/federation/fanout.go`): mnemo_search, mnemo_sessions, mnemo_recent_activity, and mnemo_rework_history. Slow or offline
peers are dropped with a typed warning rather than blocking the
response.

**v0.28.0 note**: New `mnemo diagnose` subcommand — single-screen
health report covering daemon process, HTTP MCP endpoint reachability,
external tools (`gh` / `git` / `claude` / `uv` / `pdftotext` / `mutool` /
`lsof` / `brew`) checked against BOTH the calling shell's PATH and
the daemon's actual inherited PATH (the most common silent-failure
mode), filesystem (~/.claude/projects readability + JSONL count,
~/.mnemo writability), database (schema version, per-table row
counts, per-stream `ingest_status` recency, opened read-only so it
runs alongside the live daemon), index freshness (newest JSONL
mtime vs newest indexed message timestamp with drift classification),
configuration (workspace_roots / extra_project_dirs / synthesis_roots
existence), Claude Code integration (`~/.claude.json` mnemo entry
shape, recognises mcpbridge wrappers), and recent ERROR/WARN log
lines. Exit code 1 on any FAIL so it's scriptable.

**v0.93.0 note (🎯T160)**: mnemo runs the HTTP daemon, and only the
HTTP daemon. Nothing inspects stdin to guess how it was launched, and
no code path installs or starts mnemo as a service on its own behalf.
Both existed to smooth a transport change that completed in v0.20.0,
and both had outlived it: a pipe on stdin — which is what every process
supervisor, CI runner and container entrypoint provides — was read as
"an MCP client launched me", which rewrote `~/.claude.json`, ran `brew
services start mnemo`, and exited. Invocation mode now comes from argv
alone, which is the only input that carries intent. A registration that
names a command instead of a URL is reported as broken by `mnemo
diagnose` rather than silently rewritten; `mnemo register-mcp` remains
the only code that writes a registration, and only when you run it.

**v0.27.0 note**: Trim `mnemo_status` defaults so a routine call no
longer blows past Claude Code's 25KB inline tool-result threshold.
Defaults: `max_sessions` 3 → 2, `max_excerpts` 20 → 6, `truncate_len`
200 → 160. Also: truncation now applies to **every** excerpt rather
than just assistant ones, so user pastes (logs, command output)
stop dominating response size. A typical 30-day call against a
moderately busy machine drops from ~74 KB to ~6 KB. Behaviour is
configurable per call — pass larger explicit values to recover the
old verbosity. No CLI or MCP surface change.

**v0.25.0 note (🎯T32 groundwork)**: Per-user Registry + Windows
Service. The daemon no longer runs as a singleton tied to one home
directory; it holds a Registry of per-user Stores keyed by the
`?user=<name>` query parameter on the MCP URL. First request for
each user lazily spins up that user's Store, ingest workers,
watcher, and compactor. On macOS / Linux / brew-services, `?user=`
is optional and defaults to the daemon's own user; on Windows it's
required because the Windows Service runs as LocalSystem and has
no implicit identity. Replaces the v0.23.0 Scheduled Task (which
died on battery / sleep / 3-day timeout defaults) and the v0.24.0
`-H=windowsgui` workaround. Upgrade installers tear down any
legacy Scheduled Task automatically. The `register-mcp` subcommand
now writes an MCP URL with `?user=<current-user>` embedded; legacy
URLs without the parameter still work on non-service deployments.
New CLI subcommands: `install-service` / `uninstall-service`
(replacing v0.23/v0.24's `install-agent` / `uninstall-agent`).
Internal: new `internal/registry/` package and
`internal/store/homedir.go` for cross-platform username → home
resolution.

**v0.24.0 note (🎯T32 groundwork)**: Suppress the console window the
Windows Scheduled Task was popping on logon. mnemo.exe is now built
with `-ldflags -H=windowsgui` so Windows never attaches a console
to it; a `console_windows.go` init shim calls
`AttachConsole(ATTACH_PARENT_PROCESS)` so `mnemo --version` et al.
still show output when invoked from PowerShell / cmd. No CLI or
MCP surface change.

**v0.23.0 note (🎯T32 groundwork)**: Windows ARM64 installer parity
and a critical fix to how mnemo runs on Windows. v0.22.0 installed
mnemo as a Windows Service (LocalSystem), which made
`os.UserHomeDir()` return `C:\Windows\System32\config\systemprofile`
instead of the installing user's home — so the indexer found zero
transcripts. v0.23.0 switches to a per-user Scheduled Task
triggered AtLogon, which runs mnemo in the user's session with the
correct `USERPROFILE`. The installer now calls
`mnemo install-agent` / `uninstall-agent` (replacing
`install-service` / `uninstall-service`); the agent subcommands
also clean up any v0.22.0-era Service of the same name so
upgrade-in-place works. Additionally, the release produces
`mnemo-<version>-windows-arm64-setup.exe` alongside the amd64
installer, built natively on a `windows-11-arm` GitHub runner.
The `.iss` takes a `/DArch=...` preprocessor flag and emits the
correct `ArchitecturesInstallIn64BitMode` directive per
architecture. No MCP surface change.

**v0.22.0 note (🎯T32 groundwork)**: Windows-native install pathway
— mnemo ships as a double-click `.exe` installer produced by Inno
Setup in CI. The binary gains a Windows Service mode (auto-start on
boot, restart-on-failure, Event Log source) via
`golang.org/x/sys/windows/svc`, plus four cross-platform subcommands:
`register-mcp`, `unregister-mcp`, `install-service`,
`uninstall-service`. The installer is not yet code-signed, so
SmartScreen will warn on first run until an EV cert is added.
Default bare-invocation behaviour (`mnemo` → serve HTTP on :19419)
is unchanged — existing macOS / Linux / brew-managed setups are
untouched.

**v0.21.0 note (🎯T22)**: mnemo now builds and runs natively on Windows
(amd64 and arm64 in addition to darwin-arm64, linux-amd64, linux-arm64).
No CLI or MCP surface change; platform-specific code is split into
`store_unix.go` / `store_windows.go` so the daemon, watcher, and ingest
pipeline work without CGO cross-compilation workarounds.

**v0.20.0 note (🎯T27)**: mnemo collapsed from two binaries (stdio proxy +
serve daemon coupled by a custom UDS JSON-RPC protocol) to a single HTTP
MCP daemon. Registration is now
`claude mcp add --scope user --transport http mnemo http://localhost:19419/mcp`.
The `Mcp-Session-Id` HTTP header replaces the UDS connection ID for
session-binding, compaction anchoring, and chain detection.

### CLI flags

| Flag | Type | Default | Stability |
|---|---|---|---|
| `--addr` | string | `localhost:19419` | Stable |
| `--federated-addr` | string | `""` (off) | Needs review |
| `--version` | bool | false | Stable |
| `--help-agent` | bool | false | Stable |
| `--help-config` | bool | false | Needs review |
| `--home` | string | `""` | Needs review |

`--federated-addr=:19420` enables the mTLS federated MCP endpoint (🎯T15.3).
The default empty value disables the inbound listener. Outbound peer calls
are independently controlled by `linked_instances` in the configuration.

### CLI subcommands

| Subcommand | Flags | Platform | Description | Stability |
|---|---|---|---|---|
| `register-mcp` | `--url`, `--user`, `--config` | all | Add mnemo entry to `~/.claude.json`; default URL embeds `?user=<current>` | Needs review |
| `unregister-mcp` | `--config` | all | Remove mnemo entry from `~/.claude.json` (idempotent) | Needs review |
| `install-service` | `--exe` | Windows | Install mnemo as a Windows Service (auto-start, restart-on-failure, LocalSystem) | Needs review |
| `uninstall-service` | — | Windows | Stop and remove the Windows Service + any legacy Scheduled Task | Needs review |
| `diagnose` | `--addr`, `--log` | all | Manual health check across 9 dimensions; exits 1 on any FAIL | Needs review |
| `print-endpoint` | `--dir` | all | Emit `~/.mnemo/endpoint/cert.pem` for paste-distribution to peers (generates on first call) | Needs review |
| `print-federated-addr` | `--addr` | all | Emit the URL peers paste into their `linked_instances` entry (defaults to `https://<hostname>:19420/mcp`) | Needs review |
| `ping-peer` | `--tool`, `<name>` | all | Invoke a tool (default `mnemo_stats`) on a configured federation peer; manual smoke test | Needs review |
| `thread` | see `thread --help` | all | Thread navigation from the CLI (same data as `/api/thread/*`) | Needs review |
| `resume` | see `resume --help` | all | Resume a prior session in its own CLI | Needs review |
| `budget` | see `budget --help` | all | Monthly budget, projection and throttle state | Needs review |
| `edge` | see `edge --help` | all | Edge/backend routing operations | Needs review |
| `replay-files` | see `replay-files --help` | all | Replay transcript file operations and file snapshots into a quarantine root | Needs review |
| `file-snapshots` | `--snapshots`, `--json` | all | Show what the file snapshot store holds | Needs review |

This table is the whole of mnemo's argv surface. There is no mode
selector and no stdio subcommand: bare `mnemo` runs the HTTP daemon,
and nothing about how it was launched changes that (🎯T160).

Subcommand history: v0.22.0 shipped SCM-backed `install-service` /
`uninstall-service`; v0.23.0 replaced them with Scheduled-Task-based
`install-agent` / `uninstall-agent` (LocalSystem profile lookup
issues); v0.25.0 restores `install-service` / `uninstall-service`
names backed by the Windows Service, with the LocalSystem problem
now solved via the Registry's explicit `?user=<name>` routing.
Non-Windows invocations of the `*-service` subcommands return a
helpful error pointing at brew services / systemd instead.

### MCP tools

#### mnemo_search

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `query` | string | yes | Search query — plain words are ORed. On a corpus whose stem backfill has finished they match the porter index; until then they match the unicode61 index, and a quoted phrase's last word keeps its trailing star. Explicit AND/NOT/NEAR/quotes still pass through | Stable |
| `limit` | number | no | Max results (default 20) | Stable |
| `session_type` | string | no | Filter: interactive, subagent, worktree, ephemeral, all (default interactive) | Stable |
| `repo` | string | no | Repo filter (bare name, org/repo, or path fragment) | Stable |
| `context_before` | number | no | Messages before each hit (default 3) | Stable |
| `context_after` | number | no | Messages after each hit (default 3) | Stable |
| `context_filter` | string | no | "substantive" (default) or "all" | Needs review |
| `kinds` | string | no | Comma-separated corpora to search (🎯T144). Omitted = the default nine: message, tool_output, segment, decision, doc, target, commit, pr, memory. Also available on request: plan, config, skill, audit | Needs review |
| `expand` | string | no | "none" (default), "segment", or "segment:coarse" — expand each hit to its enclosing topic span | Needs review |

**Notes**: as of v0.85.0 `mnemo_search` spans the whole index rather
than messages alone (🎯T144). Each hit is typed with the corpus it came
from, and results are ranked across corpora by quantile calibration with
shrinkage toward neutral, so a corpus with few samples cannot dominate on
the strength of a thin empirical distribution. Message hits keep their
full existing shape — context windows, session and repo filters — so the
message-only contract above is unchanged for callers that ignore `kinds`.
Cost scales with corpora in scope: one FTS query each, nine by default.
`expand` stays default-off pending the boundary-quality gate in 🎯T138.

When any corpus in scope has too little sampled evidence to place on the
quantile axis, the **whole** merge drops to reciprocal rank fusion rather
than mixing two scales, and the result reports `ranking: "rank_fusion"`
instead of `"calibrated"`. Fusion is quality-blind — a corpus's top hit
counts as a top hit however poor it is — so it is the fallback and never
the default. The alternative, ranking an unmeasured corpus at a flat
median, reads as a safe default and is not one: it loses deterministically
to any corpus holding a full result window above its own median, which
removes the corpus from the results entirely.
Both parameters are **Needs review**: the corpus vocabulary and the
ranking may still change. The level may remain after 1.0.

#### mnemo_sessions

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `session_type` | string | no | Filter by session type (default interactive) | Stable |
| `min_messages` | number | no | Min substantive messages (default 6) | Needs review |
| `limit` | number | no | Max sessions (default 30) | Stable |
| `project` | string | no | Project name substring filter | Stable |
| `repo` | string | no | Repo org/name substring filter | Stable |
| `work_type` | string | no | Work type filter | Needs review |

**Notes**: `min_messages` default of 6 may need tuning. `work_type`
values are heuristically extracted and the set may evolve. As of v0.16.0,
live sessions (detected via `lsof` with a 5-second cache) are annotated
with `[LIVE pid=NNNNN]` in the output.

#### mnemo_read_session

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `session_id` | string | yes | Session ID or prefix | Stable |
| `role` | string | no | Filter: user, assistant | Stable |
| `offset` | number | no | Skip first N messages (default 0) | Stable |
| `limit` | number | no | Max messages (default 50) | Stable |

#### mnemo_recent_activity

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `days` | number | no | Recency window in days (default 7) | Stable |
| `repo` | string | no | Repo filter (name or path fragment) | Stable |

**Added in v0.8.0.** Returns structured JSON per repo. **Stability**: Needs review — output shape may evolve.

#### mnemo_status

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `days` | number | no | Recency window in days (default 7) | Stable |
| `repo` | string | no | Repo filter | Stable |
| `max_sessions` | number | no | Max sessions per repo (default 3) | Needs review |
| `max_excerpts` | number | no | Max message excerpts per session (default 20) | Needs review |
| `truncate_len` | number | no | Assistant message truncation length (default 200) | Needs review |

**Added in v0.8.0.** Returns hierarchical JSON (repos → sessions → excerpts). **Stability**: Needs review — defaults and output shape may evolve.

#### mnemo_usage

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `days` | number | no | Recency window in days (default 30); ignored when `since`/`until` is supplied | Stable |
| `since` | string | no | RFC3339 lower bound; overrides `days` when set | Needs review |
| `until` | string | no | RFC3339 upper bound; overrides `days` when set | Needs review |
| `repo` | string | no | Repo filter (name or path fragment) | Stable |
| `model` | string | no | Model prefix filter (e.g. "claude-opus-4") | Needs review |
| `group_by` | string | no | Group by: `day` (default), `model`, `repo`, `session`, `block` | Needs review |

**Added in v0.11.0.** Returns aggregated token usage with cost estimates.
Each row carries a `source` field (`"estimated"` / `"reconciled"` /
`"mixed"`) reporting how `cost_usd` was computed; `"reconciled"` and
`"mixed"` rows are present only when `ANTHROPIC_ADMIN_API_KEY` is
configured and the background reconciler has populated
`reconciled_costs`. The response includes a top-level `freshness`
field carrying the timestamp of the most-recently-ingested assistant
message — consumers polling sub-day windows can use it to bound
staleness. **v0.33.0 (🎯T43/T44/T45)**: added `since`/`until` for
sub-day windows; added `group_by="session"` (per-Claude-Code-session
aggregation) and `group_by="block"` (Anthropic 5-hour billing
windows aligned to UTC hour boundaries — same algorithm ccusage
uses); added the `source` and `freshness` fields. **Stability**:
Needs review — first cut at the real-time-consumer surface
(🎯T46 verify pending); `group_by` block/session boundaries are
intended to remain stable.

#### mnemo_query

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `query` | string | yes | SQL SELECT/WITH or sqldeep nested syntax | Stable |

**Note**: Accepts plain SQL (SELECT/WITH) and sqldeep nested syntax
(`FROM ... SELECT { }`). sqldeep queries are transparently transpiled.
The SQL schema is an implicit part of this surface. See database schema below.

#### mnemo_repos

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `filter` | string | no | Bare name, org/repo, path fragment, or glob (e.g. `marcelocantos/sql*`) | Needs review |

**Notes**: Returns repo name, filesystem path, session count, and last
activity. Filter matching uses SQL LIKE with `*` mapped to `%`.

#### mnemo_stats

No parameters. Returns session/message counts by type, including a Streams
table showing per-stream ingest state (added in v0.16.0). **Stability**: Stable.

#### mnemo_ops (op=restore)

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `session_id` | string | yes | The session for which to restore prior compacted context. Typically the most recent interactive session for the repo (obtain via `mnemo_sessions`). | Needs review |

**Added in v0.18.0 (🎯T10).** Returns the compacted context accumulated
on the MCP session that owns this Claude Code session — every span
the background compactor summarised prior to the most recent
`/clear`, oldest first. Resolution: `session_id → connection_id` via
`connection_sessions`; all compactions tagged to that connection are
returned, deduped across multiple connections when a session was
observed on more than one (ctrl-c + `claude --continue` recovery).
Since v0.20.0 (🎯T27) the connection_id is sourced from the
Mcp-Session-Id HTTP header rather than a UDS connection accept.
Wrapped by the `/c` slash-command skill for one-liner post-`/clear`
restoration. Output is pre-formatted (span headers, targets, files,
decisions, open threads) with a trailing Budget footer showing the
compaction-to-session token ratio against the 10% invariant.
**Stability**: Needs review — first release, output shape may evolve.

#### mnemo_session_structure

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `session_id` | string | yes | Full ID or prefix (consistent with `mnemo_read_session`) | Needs review |

**Added in v0.30.0** (🎯T28). Returns a structural summary of a
session — counts of entry types (user/assistant/system/progress/...),
assistant `stop_reason` values, system `subtype` values, content-block
kinds (text/tool_use/tool_result/thinking), and tool names invoked
inside `tool_use` blocks. Output is a single compact JSON object;
shape designed to be diffable across sessions. Replaces the
inline-Python `Counter()` JSONL introspection pattern observed in 16
post-mnemo sessions. **Stability**: Needs review — shape may add
fields (e.g. byte counts per kind). The level may remain after 1.0.

#### mnemo_locate_uuid

| Parameter | Type | Required | Description | Stability |
|---|---|---|---|---|
| `uuid` | string | yes | Full UUID or prefix (≥ 8 chars usually unique) | Needs review |
| `context_before` | number | no | Messages before the matched entry (default 3) | Needs review |
| `context_after` | number | no | Messages after the matched entry (default 3) | Needs review |

**Added in v0.30.0** (🎯T31). Locates an entry by UUID across all
sessions via a 6-arm UNION SQL query covering: `entry_uuid`,
`parent_uuid`, `top_tool_use_id`, `parent_tool_use_id`,
content-block `tool_use_id`, content-block `tool_result_id`. Returns
each match with `session_id`, `entry_id`, entry type, timestamp,
`match_kind` (which arm matched), the full matched UUID, and the
surrounding context window. Returns "not found" cleanly when no arm
hits. Replaces Python-loop-over-JSONL workarounds for
debugging session chaining and tracing tool_use_id retries.
**Stability**: Needs review — output is structured JSON; shape may
add e.g. confidence ranking. The level may remain after 1.0.

#### `mnemo_rework_history`

**Added in v0.31.0** (commit `09a3149`; catalogue entry retroactively
added in v0.32.0). Returns prior rework attempts for a bullseye
target, ordered most-recent first. Each result is one compaction span
in which the target appeared as actively worked on (in
`targets_active` or `targets_progressed`); fields are session ID,
timestamp, repo, the per-target progress note (if the compactor
recorded one), the prose summary of the span, and any open threads
left unresolved. Designed to feed `bullseye_rework`'s `mnemo_history`
parameter so the rework agent sees what was tried before. Parameters:
`target_id` (required, exact match against `targets_active` /
`targets_progressed` keys, e.g. "T1.5"), `repo` (optional path
fragment filter), `limit` (default 20). **Stability**: Needs review —
the per-span fields are likely stable, but the ordering / dedup story
across overlapping spans may still change. The level may remain after 1.0.

### Store / Backend interface methods

These methods are part of the `Backend` interface used by the local
`Store`. Breaking changes here are internal-only since v0.20.0
(🎯T27) — the daemon serves MCP directly over HTTP and no longer
exposes the Backend via a cross-process protocol.

| Method | Signature | Added | Stability |
|---|---|---|---|
| `LiveSessions` | `() map[string]int` | v0.16.0 | Needs review |
| `Predecessor` | `(sessionID string) (string, error)` | v0.16.0 | Needs review |
| `Successor` | `(sessionID string) (string, error)` | v0.16.0 | Needs review |
| `Chain` | `(sessionID string) ([]ChainLink, error)` | v0.16.0 | Needs review |
| `SearchDecisions` | `(query, repo string, days, limit int) ([]DecisionInfo, error)` | v0.17.0 | Fluid |
| `Whatsup` | `(postmortem bool) (*WhatsupResult, error)` | v0.17.0 (signature changed in v0.18.0) | Fluid |
| `ChainCompactions` | `(sessionID string) ([]Compaction, error)` | v0.18.0 | Needs review |
| `CompactionsForConnection` | `(connectionID string) ([]Compaction, error)` | v0.18.0 | Needs review |
| `SessionTokens` | `(sessionID string) (int64, int64, error)` | v0.18.0 | Needs review |
| `CompactionTokens` | `(sessionID string) (int64, int64, error)` | v0.18.0 | Needs review |
| `SearchDocs` | `(query, repo, kind string, limit int) ([]DocInfo, error)` | v0.18.0 | Needs review |
| `RecordConnectionSession` | `(connectionID, sessionID string)` | v0.18.0 | Needs review |
| `ConnectionsForSession` | `(sessionID string) ([]ConnectionSession, error)` | v0.18.0 | Needs review |
| `InferChainHeuristic` | `(sessionID string, limit int) ([]ChainCandidate, error)` | v0.18.0 | Needs review |
| `SearchCommits` | `(query, repo, author string, days, limit int) ([]GitCommit, error)` | v0.17.0 | Needs review |
| `SearchGitHubActivity` | `(query, repo, state, author, activityType string, days, limit int) ([]GitHubActivityResult, error)` | v0.17.0 | Needs review |
| `DiscoverPatterns` | `(days int, repoFilter string, minOccurrences int) ([]PatternCandidate, error)` | v0.17.0 | Fluid |
| `DefineTemplate` | `(name, description, queryText string, paramNames []string) error` | v0.17.0 | Needs review |
| `EvaluateTemplate` | `(name string, params map[string]string) ([]map[string]any, error)` | v0.17.0 | Needs review |
| `ListTemplates` | `() ([]QueryTemplate, error)` | v0.17.0 | Stable |
| `SearchImages` | `(query, repo, session string, days, limit int) ([]ImageSearchResult, error)` | v0.17.0 | Fluid |
| `SearchImagesFiltered` | `(query, repo, session string, days, limit int, searchFields string) ([]ImageSearchResult, error)` | v0.17.0 | Fluid |

**Notes**: `LiveSessions` uses `lsof` to detect active Claude Code processes
and maps session IDs to PIDs, with a 5-second in-process cache. The lsof
dependency and cache TTL are implementation details and may change.
`Predecessor`/`Successor`/`Chain` traverse the `session_chains` table.

### Database schema (exposed via mnemo_query)

| Table/View | Columns | Stability |
|---|---|---|
| `entries` / `entries_v` | id, session_id, project, type, timestamp. Packed rows keep the line in `raw_z` (`raw` NULL). Read the decoded line through `entries_v`, not the bare `raw` column | Needs review |
| `entries` (virtual) | model, stop_reason, input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, agent_id, version, slug, is_sidechain, data_type, data_command, data_hook_event, top_tool_use_id, parent_tool_use_id | Needs review |
| `messages` / `messages_v` | id, entry_id, session_id, project, role, timestamp, type, is_noise, content_type, tool_name, tool_use_id, tool_input (JSONB), is_error. Packed rows keep the body in `text_z` (legacy `text` is `''`). Read it through `messages_v` or `mnemo_text(text, text_z)` | Needs review |
| `messages` (virtual) | tool_file_path, tool_command, tool_pattern, tool_description, tool_skill, tool_old_string, tool_new_string, tool_content, tool_query, tool_url, tool_name_param, tool_prompt, tool_subject, tool_status, tool_task_id | Needs review |
| `messages_fts` | FTS5 virtual table matching `messages` (excludes noise) | Stable |
| `snapshot_files` | id, entry_id, session_id, file_path, backup_time — auto-extracted via trigger from file-history-snapshot entries | Needs review |
| `snapshot_files_fts` | FTS5 on file_path | Needs review |
| `sessions` | View joining session_summary + session_meta: session_id, project, session_type, repo, git_branch, work_type, topic, total_msgs, substantive_msgs, first_msg, last_msg | Needs review |
| `session_summary` | Trigger-maintained materialised table: session_id, project, session_type, total_msgs, substantive_msgs, first_msg, last_msg | Needs review |
| `session_meta` | Per-session metadata: session_id, repo, cwd, git_branch, work_type, topic | Needs review |
| `memories` | id, project, file_path (unique), name, description, memory_type, content, updated_at — auto-memory files from ~/.claude/projects/*/memory/*.md | Needs review |
| `memories_fts` | FTS5 on name, description, content, project — with insert/update/delete triggers | Needs review |
| `skills` | id, file_path (unique), name, description, content, updated_at — ~/.claude/skills/*.md | Needs review |
| `skills_fts` | FTS5 on name, description, content | Needs review |
| `claude_configs` | id, repo, file_path (unique), content, updated_at — CLAUDE.md from all repos | Needs review |
| `claude_configs_fts` | FTS5 on content, repo | Needs review |
| `audit_entries` | id, repo, file_path, date, skill, version, summary, raw_text — docs/audit-log.md | Needs review |
| `audit_entries_fts` | FTS5 on summary, raw_text, repo | Needs review |
| `targets` | id, repo, file_path, target_id, name, status, weight, description, raw_text — docs/targets.md | Needs review |
| `targets_fts` | FTS5 on name, description, raw_text, repo | Needs review |
| `plans` | id, repo, file_path (unique), phase, content, updated_at — .planning/**/*.md | Needs review |
| `plans_fts` | FTS5 on content, repo, phase | Needs review |
| `ci_runs` | id, repo, run_id (unique), workflow, branch, commit_sha, status, conclusion, started_at, completed_at, log_summary, url | Needs review |
| `ci_runs_fts` | FTS5 on repo, workflow, branch, log_summary, conclusion | Needs review |
| `session_chains` | successor_id (PK), predecessor_id, boundary, gap_ms, confidence, mechanism, detected_at — /clear-bounded chain links | Fluid |
| `session_nonces` | nonce → session_id mapping; **no longer written or read** since mnemo_self was removed in v0.85.0. Retained per the append-only schema policy. | Fluid |
| `ingest_state` | path, offset | Fluid |
| `ingest_status` | stream, last_backfill, files_indexed, files_on_disk — per-stream backfill state | Fluid |
| `decisions` | id, session_id, proposal_msg_id, confirmation_msg_id, proposal_text, confirmation_text, repo, timestamp — proposal+confirmation pairs | Fluid |
| `decisions_fts` | FTS5 on proposal_text, confirmation_text, repo | Fluid |
| `query_templates` | id, name (unique), description, query_text, param_names (JSON), created_at, updated_at | Needs review |
| `compactions` | id, session_id, connection_id, generated_at, model, prompt_tokens, output_tokens, cost_usd, entry_id_from, entry_id_to, payload_json, summary — session summaries produced by the background compactor (🎯T10) | Needs review |
| `docs` | id, repo, file_path, kind (md/txt/pdf), title, content, content_hash, size, mtime, indexed_at (🎯T21) | Needs review |
| `docs_fts` | FTS5 on title, content, repo | Needs review |
| `daemon_connections` | connection_id (PK), pid, accepted_at, last_seen_at, closed_at — one row per observed MCP session. connection_id holds the Mcp-Session-Id header value since v0.20.0 (🎯T27); previously the UDS accept ID (🎯T25.1). | Needs review |
| `connection_sessions` | connection_id, session_id, first_seen_at, last_seen_at; PK(connection_id, session_id) — authoritative binding between an MCP session and the Claude Code sessions it drove (🎯T25.2, updated 🎯T27) | Needs review |
| `git_commits` | id, repo, commit_hash, author_name, author_email, commit_date, subject, body — UNIQUE(repo, commit_hash) | Needs review |
| `git_commits_fts` | FTS5 on subject, body, repo, author_name | Needs review |
| `github_prs` | id, repo, pr_number, title, body, state, author, created_at, updated_at, merged_at, url — UNIQUE(repo, pr_number) | Needs review |
| `github_prs_fts` | FTS5 on title, body, repo, author | Needs review |
| `github_issues` | id, repo, issue_number, title, body, state, author, created_at, updated_at, url, labels (JSON) — UNIQUE(repo, issue_number) | Needs review |
| `github_issues_fts` | FTS5 on title, body, repo, author | Needs review |
| `images` | id, content_hash (unique SHA256), bytes (BLOB), original_path, mime_type, width, height, pixel_format, byte_size, created_at | Fluid |
| `image_occurrences` | image_id (FK), entry_id (FK), message_id (FK), session_id, source_type (`inline`\|`path`), occurred_at — UNIQUE(image_id, entry_id, message_id, source_type) | Fluid |
| `image_descriptions` | image_id (unique FK), name, description, model, prompt_tokens, completion_tokens, error, created_at | Fluid |
| `image_descriptions_fts` | FTS5 on name, description | Fluid |
| `image_ocr` | image_id (PK FK), text, backend (`apple_vision`\|`tesseract`), confidence, error, created_at | Fluid |
| `image_ocr_fts` | FTS5 on text | Fluid |
| `image_embeddings` | image_id (PK FK), model, dim, vector (float32 BLOB), error, created_at — `error` is no longer written (🎯T121); failures live in `image_embedding_attempts` | Fluid |
| `image_embedding_attempts` | image_id (PK FK), status (`ok`\|`failed`), attempts, error, last_attempt_at — terminal outcome per image; `vector NOT NULL` makes `image_embeddings` unable to hold a failure, and the attempt counter is what stops permanent failures being retried on every startup (🎯T121) | Fluid |
| `reconciled_costs` | date (PK), cost_usd, fetched_at — authoritative per-day USD from Anthropic Cost Admin API; the reconciler starts only when `ANTHROPIC_ADMIN_API_KEY` is set and `cost_reconciliation.enabled` is true (the v0.33 note above is the older key-only behaviour) | Needs review |

**Notes**: v0.9.0 added the `entries` table which stores every JSONL line
as JSONB with 15 virtual columns for high-query fields. All entry types
(user, assistant, progress, system, file-history-snapshot) are now ingested.
`messages` gained `entry_id` FK linking content blocks to their source entry.
v0.10.0 added `snapshot_files` with trigger-based extraction from
file-history-snapshot entries and FTS5 on file paths.
v0.11.0 added `memories` table for cross-project auto-memory indexing,
`mnemo_usage` for token analytics, and changed search to OR-by-default
with BM25 ranking for fuzzy matching.
v0.12.0 added five context source tables: `skills`, `claude_configs`,
`audit_entries`, `targets`, `plans` — each with FTS5 indexes. These
index non-transcript sources (skill files, CLAUDE.md configs, audit
logs, convergence targets, implementation plans) from all known repos.
v0.13.0 added three observability tools: `mnemo_who_ran` (process
attribution), `mnemo_permissions` (permission analysis), `mnemo_ci`
(CI/CD run history). Added `ci_runs` table with FTS5 for GitHub Actions
indexing. `mnemo_usage` gained hourly rate detection.
v0.16.0 (🎯T16) added session chain detection. `session_chains` table
links /clear-bounded JSONL sessions into work spans via a time-gap
heuristic (≤5s, same cwd, /clear marker in successor's first message).
Chain detection runs at ingest time and on startup (backfill). Added
`Predecessor`, `Successor`, `Chain` store methods and the `mnemo_chain`
MCP tool.
v0.17.0 brought a major expansion: decisions (🎯T9.6), mnemo_whatsup
(🎯T9.5), full-fidelity observability (🎯T9), git history indexing
(🎯T11), GitHub PR/issue indexing (🎯T12), self-improving pattern
discovery (🎯T5), query templates (🎯T7), and the full image
indexing stack — storage of decoded image BLOBs, AI descriptions via
batched `claude -p` (🎯T18), Apple Vision OCR via in-process CGO with
Tesseract fallback (🎯T19), and CLIP/SigLIP embeddings for semantic
and visual-similarity search (🎯T20). Schema bumped from 11 to 18 in
six increments. The forward path processes each new image as it
arrives with one shared semaphore throttling all sidecars at
`runtime.NumCPU()`; backfill drains existing content in batched
parallel workers.
v0.15.0 (🎯T17) made every repo-level stream self-heal on startup:
targets, audit logs, plans, CLAUDE.md, and CI polling discover repos
via filesystem walk of configured workspace roots in addition to
session_meta. Added `ingest_status` table, `streams` field on
`StatusResult` and `StatsResult`, `Config` / `LoadConfig` /
`SetWorkspaceRoots` public API, and `~/.mnemo/config.json` optional
config file with `workspace_roots` (default `[~/work]`) and
`extra_project_dirs` keys.
This surface is still evolving. `ingest_state`, `ingest_status`, and
`session_nonces` are internal implementation details.

Entry types: `user`, `assistant`, `progress`, `system`, `file-history-snapshot`.
Content types (messages): `text`, `tool_use`, `tool_result`, `thinking`.

### Output formats

Tool outputs are plain text, not structured JSON. This is intentional
for readability in agent contexts but **Fluid** — structured output may
be added or replace text output. The level may remain after 1.0.

### Configuration

Optional config file at `~/.mnemo/config.json` (since v0.15.0):

```json
{
  "workspace_roots": ["/Users/you/work"],
  "extra_project_dirs": [],
  "synthesis_roots": [],
  "linked_instances": [
    {
      "name": "alice",
      "url": "https://alice.example:19420/mcp",
      "peer_cert": "alice"
    }
  ]
}
```

- `workspace_roots` — filesystem roots walked for `.git` entries to
  discover repos. Defaults to `[~/work]` when absent. The workspace
  walker skips `node_modules`, `.venv`, `venv`, `target`, `build`,
  `.build`, `dist`, `.next`, `.cache`, `__pycache__`, `.tox`,
  `.mypy_cache`, and `.pytest_cache`.
- `extra_project_dirs` — additional Claude Code project directories
  to index beyond `~/.claude/projects/`. Missing or unavailable
  entries (e.g. an unmounted SMB share) are skipped at scan time
  with a warning (v0.18.0, partial 🎯T15).
- `synthesis_roots` — filesystem roots walked by the synthesis-doc
  indexer for analysis/research/design/planning docs. Empty list
  disables synthesis-doc ingest.
- `linked_instances` — federation peers (🎯T15, since v0.29.0).
  Each entry has a unique `name`, an `https://` URL, and a
  `peer_cert` that is either the basename of a file under
  `~/.mnemo/peers/` or an inline PEM block. Missing or empty
  disables federation entirely. Validation fails loud at startup
  on duplicate names, non-https URLs, or unresolvable certs.

- `file_snapshots` — copies of the files agents change: `roots` (empty
  is off), `exclude`, `dir`, `max_gb`, `keep_days`, `max_file_mb`.
  See `docs/design/file-snapshots.md`.

The file is the configuration; `mnemo --help-config` prints it. CLI flags
choose the listen address and the home directory (`--addr`,
`--federated-addr`, `--home`, plus the help and version switches).
**Stability**: Fluid — the config schema may still grow. The level may
remain after 1.0.

### Data storage

- Database location: `~/.mnemo/mnemo.db`
- Transcript source: `~/.claude/projects/` (JSONL files); also
  `~/.codex/sessions/`, `~/.grok/sessions/`,
  `~/.cursor/projects/**/agent-transcripts/`, and
  `~/.omp/agent/sessions/` (tagged `session_meta.source`)
- Federation endpoint material: `~/.mnemo/endpoint/{cert.pem,key.pem}`
  (key mode 0600). Self-signed ECDSA P-256, 10-year validity,
  regenerated automatically on corruption or expiry. Generated lazily
  on first daemon start or first `mnemo print-endpoint` invocation.
- Trusted peer certs: `~/.mnemo/peers/<name>.pem`. One file per peer,
  containing a single CERTIFICATE PEM block. Malformed entries are
  skipped with a warning at startup; the daemon continues.

`--home` overrides `$MNEMO_HOME` and moves `~/.mnemo`. Transcript roots
also follow `GROK_HOME`, `CURSOR_HOME`, and `OMP_HOME`; the directories
above are the defaults. **Stability**: Needs review. Federation paths
(endpoint, peers) stay under that home; **Stability**: Needs review.
Neither level is a gate.

### Federation response shape (FanoutEnvelope)

When `linked_instances` is configured, read-shaped tools wrap their
result in a `FanoutEnvelope` JSON object. Empty federation produces
the original local response verbatim — backwards-compatible for
local-only deployments.

```json
{
  "local": <original local result, JSON if parseable, else string>,
  "peers": [
    {"instance": "alice", "result": <peer's parsed result>}
  ],
  "warnings": [
    {
      "instance": "bob",
      "error_kind": "timeout",
      "message": "federation: peer call timed out: \"bob\": ..."
    }
  ]
}
```

`error_kind` values: `timeout`, `connection_refused`, `tls_handshake`,
`server_error`, `malformed_response`, `connect_failed`,
`unknown_instance`, `unknown`. Peers are sorted by instance name for
deterministic ordering. Only four tools fan out: `mnemo_search`,
`mnemo_sessions`, `mnemo_recent_activity`, `mnemo_rework_history`.
Thirteen tools do not fan out. The thirteenth is `mnemo_hours`. The
other twelve are `mnemo_compacted_session`,
`mnemo_locate_uuid`, `mnemo_ops`,
`mnemo_query`, `mnemo_read_session`, `mnemo_repos`,
`mnemo_session_structure`, `mnemo_stats`, `mnemo_status`,
`mnemo_thread`, `mnemo_usage`, `mnemo_vault` — because they are either
write-shaped, local-state-shaped, or return a bespoke format that does
not merge across peers. **Stability**: Fluid — envelope shape may evolve
(per-record attribution vs envelope wrapping; rank normalisation
across instances). The level may remain after 1.0.

## Gaps

These are inputs to the agent's `## 1.0 judgment`, and they do not authorize the cut.

- **Structured output** (**Additive**). Most MCP tools return plain text. `mnemo_recent_activity`
  and `mnemo_status` return structured JSON; `mnemo_query` with sqldeep
  syntax returns hierarchical JSON. Remaining text-output tools can
  migrate to structured output later without revising a Stable promise.
- **Configurable paths** (**Additive**). `--home` and the per-source home variables move the database and the transcript roots. Further path keys can still grow without revising a Stable promise.
- **Session metadata completeness** (**Additive**). repo, work_type, and topic are
  extracted heuristically and may be missing or inaccurate. Extraction
  quality can be audited and improved later without revising a Stable promise.

## Out of scope for 1.0

Scope notes, not a gate. They do not authorize or block the cut.

- Multi-user / remote database support
- Authentication / access control on the HTTP endpoint
- Transcript modification or deletion tools

**Delivered in v0.20.0** (🎯T27):

- Single HTTP MCP daemon — no more stdio proxy, no more UDS
  custom-protocol. mark3labs/mcp-go StreamableHTTP serves directly.
  `internal/rpc/` and `internal/bridge/` deleted. connection_id
  sourced from Mcp-Session-Id header.

**Delivered in v0.18.0** (removed from the 1.0 out-of-scope list):

- Live context compaction (🎯T10) — per-connection background
  summariser + `mnemo_restore` + `/c` skill. Token budget guard
  enforces <10% compaction-to-session-tokens invariant.
- Project documentation indexing (🎯T21) — `mnemo_docs` indexes
  markdown / txt / PDF across tracked repos.
- MCP connection identity (🎯T25) — session chain detection is
  definitive when the daemon sees the transition live; heuristic
  fallback is query-time only. Compactor and `mnemo_restore` anchor
  to connection_id, surviving `/clear` deterministically.

**Delivered in v0.17.0** (removed from the 1.0 out-of-scope list):

- Semantic search (via CLIP embeddings for images; 🎯T20) — mnemo_images
  mode=semantic / mode=similar. Text corpus semantic search remains
  out-of-scope for 1.0.
- Agent-defined query templates (🎯T7) — mnemo_define / mnemo_evaluate
  / mnemo_list_templates.

## 1.0 judgment

Last breaking release recorded here: v0.85.0.

**Expandability.** A requirement not yet seen can be met by addition. The permanent limits are the ones named here.

`schema.sql` is the schema. It grows by new tables and nullable columns. Existing columns are not dropped, retyped, or newly constrained. The hand-written database-schema table in this file is not that definition and is not a promise. The `Backend` method list is internal since v0.20.0 and is not part of the public contract.

Stable filters that name a set can gain a value, and a named value keeps its meaning: `mnemo_search` `session_type` (`interactive`, `subagent`, `worktree`, `ephemeral`, `all`) and `mnemo_read_session` `role` (`user`, `assistant`). `session_id` stays an id or a prefix. Accepting a repo name or `latest` only after that resolution fails is addition. An exact id and a unique prefix keep resolving as they do now. `mnemo_query` `query` stays SQL SELECT/WITH or sqldeep. A truncation marker on a capped result is addition. A result under the cap stays as it is, and a capped call still returns its rows.

These can each gain a value, and a value named in the catalogue keeps its name: `kinds`, `expand`, ranking (`calibrated`, `rank_fusion`), `group_by`, `context_filter`, `mnemo_usage` `source`, the `mnemo_repos` verdicts (`current`, `stale`, `rewritten`), `error_kind`, entry types, and message content types. `error_kind` already includes `unknown`. A new `op` on `mnemo_vault`, `mnemo_thread`, or `mnemo_ops` is addition, because an unknown `op` returns the valid list. An `op` named today keeps its name. These rows are Needs review or Fluid, so they are not fork promises.

Config keys can be added. `workspace_roots`, `extra_project_dirs`, `synthesis_roots`, and a `linked_instances` entry's `name`, `url`, and `peer_cert` keep their meaning. Tool output can gain a structured form beside plain text. `mnemo_recent_activity`, `mnemo_status`, and sqldeep `mnemo_query` keep a structured result. Replacing today's plain text would revise a Fluid row. The federation envelope can gain a field. When `linked_instances` is empty, the local response is unchanged, and the four tools that fan out today still fan out. Replacing the envelope with per-record attribution would revise a Fluid row. Database and transcript paths can become configurable. The defaults stay `~/.mnemo/mnemo.db` and the transcript roots listed under data storage.

One database file, and no authentication on the local HTTP endpoint, are permanent. Codex, Grok, and Cursor are already recorded under data storage, so the out-of-scope bullet that declines non-Claude transcript formats does not describe the catalogue. A further source is that same shape: a source tag and an ingest path. The bullet is a stale scope note, not a seam.

**Closure.** The catalogue names no kind of situation the locked contract could not absorb. The hand-written schema table omits tables the rest of this file already describes, including `session_meta.source` and `claude_md_reviews`. That is a stale write-up of `schema.sql`, and the database already holds those tables. Heuristic `repo`, `work_type`, and `topic` can be improved without giving an existing column a new meaning. Text-corpus semantic search, a multi-user remote database, HTTP authentication, and transcript modification are declined scope, not unmapped situations.
