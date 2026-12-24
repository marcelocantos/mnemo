# Transcript File Replay

*Status: evolving — 2026-12-24 (judged rebuild is the default; see
"Judged rebuild"). MVP Write/patch timeline landed 2026-08-26;
pre-image seeding (🎯T150.10) 2026-08-29. Both are now `--legacy`.*

**Tracking.** Design source for 🎯T150 (parent), children T150.1–T150.9,
and 🎯T150.10 (multi-source pre-images). Product intent: an
**all-encompassing forensics and recovery** tool — every available
source of file content is enlisted before giving up on a path.

---

## TL;DR

Transcript file replay reconstructs **what agents wrote to disk** into a
**disposable quarantine tree**. Provider tool signals become a globally
ordered `{write, patch, delete}` timeline. **Before** patches apply,
missing pre-images are filled from a forensics ladder (explicit seed →
git worktree/commit/stash → provider snapshots → stitched Read results).
Only then does `patch_no_base` fire.

Shell-only mutations remain out of MVP fidelity (skip+warn).

---

## Judged rebuild (2026-12-24)

On 2026-12-24 a home folder was deleted and restored from a backup a day
old. Two attempts to recover the day's changes from mnemo found that
`replay-files` did not run at all (it never loaded the compression
dictionaries), and that the engine above, once it ran, said nothing
about whether a file it wrote was the file that had been on disk. One
file was staged as complete after a single logged command was replayed
onto a base nobody had observed; applying it would have deleted twelve
of its fourteen lines.

`replay-files` now runs the **judged rebuild** by default
(`internal/replay/evidence.go`, `collect_evidence.go`, `shell.go`). The
op engine described in the rest of this note remains behind `--legacy`.

### What it does

Every tool call that says something about a file becomes one piece of
evidence, ordered by when the tool finished:

| Evidence | From |
|----------|------|
| full | A structured Claude Write, a whole text Read, the pre-image of a verified Edit, or an operator seed |
| delta | A structured Claude Edit whose hunks explain the entire transition |
| candidate | Proposed bytes from a request, heredoc, Codex Add or unconfirmed result, for comparison only |
| check | A partial Read or a comparison from another spelling or session |
| opaque | A shell command, unresolved path, unsupported patch or failed or unanswered call |

| Verdict | Meaning |
|---------|---------|
| `complete` | a full image, then only deltas that applied cleanly and agreed with every check. Byte-exact as of the time shown |
| `complete-text` | the text is complete. A Write update, whole Read or verified Edit pre-image can differ from disk in encoding, byte-order mark or line endings |
| `partial` | content was produced and something is unaccounted for; the reasons are listed |
| `seed-only` | the operator's seed with nothing recorded after it |
| `none` | the file is mentioned but no full image of it is recorded |

### The rule

The certification table in [confirm.go](../../internal/replay/confirm.go)
lists the three transcript operations that can establish a base: a
structured Write, an Edit with a verified pre-image, and a whole Read.
The operator's timestamped seed is a fourth way to establish a base.
Adding a record or widening a schema requires review. A call needs one matching
result from the same session, the same operation and path, and an
unambiguous structured success. For an Edit, old and new text and the
replace-all setting must agree. Applying every hunk in order, including
the unchanged prefix, gaps and tail, must account for the entire new file.
An omitted or empty pre-image needs an earlier base. Claude omits a
pre-image over about 10,000 characters. The exact Write and Edit success
lines may carry Claude's file-state-in-context suffix.

A Write update can establish complete text. Its record holds the
requested text and a diff, with no indication of how the existing file
was encoded or which line endings the write used.

A matching whole Read or pre-image leaves the representation unchanged,
including a byte-order mark and CRLF. Doubt never changes which bytes a
Read matches. A differing whole Read starts a new text image. Partial
reads never join into a full image.

Replay first judges only confirmed content. If unconfirmed candidates
remain, a second pass builds a comparison copy capped at `partial`.
This copy can include a rejected request. It cannot influence how the
first pass interprets later evidence. Every shell call casts doubt,
including a command that looks like an inspection. An extra result path
casts doubt on that file too.

A later whole image supersedes gaps only when its request follows their
known finish. Ties, overlapping calls and calls spanning a cutoff lower
confidence. An unanswered writer has no known finish. A read that found
no file casts doubt on a previously rebuilt image. Transcript evidence
does not produce a deletion verdict. Use an empty quarantine directory.
Existing files are never replaced.

### Historical measurements before the review fixes

These counts describe the initial implementation. The stricter verdict
rules below have not been measured against this corpus.

Test set: 1,524 files in 148 work trees, each as committed between
2026-12-22T13:00Z and 2026-12-24T13:00Z, with git as the truth
(`cmd/replay-eval`). "Seeded" supplies the file as of the previous commit
that touched it; "unseeded" supplies nothing.

| | Exact | Produced but not exact | Nothing |
|---|---|---|---|
| As shipped (v0.121.0) | 0: the command failed on the dictionary | | |
| Op engine, dictionary fixed, seeded (n=1,472) | 23 (1.6%) | 38, none flagged | 1,411 |
| Op engine, dictionary fixed, unseeded (n=1,524) | 17 (1.1%) | 185, none flagged | 1,322 |
| Judged rebuild, seeded | 45 (3.1%) | 1,350, all flagged | 77 |
| Judged rebuild, unseeded | 33 (2.2%) | 259, all flagged | 1,232 |

Every file the judged rebuild called `complete` or `complete-text` was
byte-exact (18 of 18 seeded, 14 of 14 unseeded). It called a further 27
and 19 exact files `partial`, which is the cautious direction.

The low ceiling is not a replay defect. Of the 1,472 seeded files, 86.8%
were changed only by shell commands (mostly inline scripts), 7.1% by
file tools and shell, 0.9% by file tools alone, and 5.1% by nothing that
names the file. In those two days Claude sessions ran about 27,000 shell
commands against 337 `Write` and `Edit` calls. A transcript records that
a script ran, not what it wrote.

### Limits

- A program that changes a file without a tool call or command naming it
  leaves no trace. `complete` means consistent with everything recorded.
- Shell commands can affect any path,
  even across worktrees. This sacrifices coverage. Consecutive unknown
  commands are represented by the last one between observations.
  Measured on 2026-12-23 (24 hours, 513 files, 16,489 `Bash` calls): 0
  `complete`, 236 `partial` with content, 277 `none`. On a machine
  where agents run commands all day, work from the `partial` rows.
- `Read` is the right text, not always the right bytes (`complete-text`):
  carriage returns and a byte-order mark are not recorded.
- Two spellings of one path are matched only for letter case and macOS's
  `/private` links. Other symlinks are not visible in a transcript.
- A call that began before `--since` and never got a result is not
  considered. Start the window early enough to include it.
- Codex updates and moves lower confidence for each affected path.
  The legacy parser loses context and hunk boundaries. Judged replay
  offers literal additions for comparison only when the summary agrees.
- Grok `read_file` results can contradict content but never serve as a
  base: they carry no line total and no final newline. Grok also numbers
  every tenth line, and only the first number is removed, so a read of
  ten lines or more can mark a correct file `partial`.

### What to record going forward (proposed, not built)

Transcripts cannot say what a shell command wrote, so mnemo has to look
at the file. The proposal is **snapshot on touch**: when the daemon
ingests a tool result live, it reads each file the call names (the
file-tool path; for a shell command, `ShellScan.NamedPaths` and heredoc
targets), and stores the content, zstd-compressed and keyed by SHA-256,
in a new `file_snapshots` table with the path, the time mnemo read it,
its mtime and the prompting tool call. Files over 1 MiB and files that
no longer exist are skipped. Replay reads snapshots as full evidence at
the time they were taken.

Cost, measured on the same two days (43 hours): 3,968 snapshot events
over 1,730 distinct paths; 193 MB raw, 80 MB compressed if every event
were stored, and at least 36 MB with one copy per distinct content. That
is 20 to 45 MB a day against a 67 GB database, and 2.5 s of reading and
hashing in total.

Expected gain: at least 83.5% of the seeded test files (1,229 of 1,472)
were named by a tool call or a writing command in their window, so a
snapshot would have been taken after it; today 3.1% rebuild exactly.
That is an upper bound on exact recovery, since the snapshot holds the
file as it was after the last command that named it. The rest were
changed only by programs that name no file: 5.1% by nothing recorded at
all, the remainder by git and formatters. For those, a snapshot of the
work tree's changed files after such a command is the next step.

Two conditions for it to be worth having: snapshots must be taken at
live ingest only (a backfill would record today's content against old
tool calls), and the database must not live only under the home folder
it is meant to help recover. `~/.mnemo/mnemo.db` is inside `$HOME`.

---

## Problem

Agents mutate files through tool calls. Edits (`search_replace`, `Edit`,
Codex `Update File`) are **deltas**, not full images — they need a base.
When the live tree is gone (deleted untracked WIP, reset checkout),
recovery must pull pre-images from wherever they still exist: git,
provider sidecars, and Read tool results in the index.

Witness (2026-08-23 jevons): Grok session `01a013f8` held ~1090
`search_replace`s and almost no full `write`s for `ui/`. Write-only
replay recovered ~12 files. Successful manual recovery used Read
tool_results + Grok `rewind_points.jsonl` + git stash — sources the
MVP ignored.

---

## Forensics pre-image ladder (🎯T150.10)

For each absolute path touched by an in-scope op, resolve a base in
order. **First successful source wins**; the run report records
`source`, `captured_at`, and `detail` per seed.

| Priority | Source | Timestamp rule |
|----------|--------|----------------|
| 1 | In-timeline `write` / `Write` / Codex Add File | N/A (op itself) |
| 2 | `--seed-from` (directory, git rev, or `stash@{n}`) | Operator-chosen |
| 3 | Git **worktree** file if present | Skip if mtime ≫ first op (+1h) — likely post-loss rebuild |
| 4 | Git **commit** at/before first op (`rev-list --before`) then `HEAD` | Commit time ≤ first op when possible |
| 5 | Git **stash** newest with commit time ≤ first op, else newest | Stash `committer` time |
| 6 | Provider snapshot: Grok `rewind_points.jsonl` `file_snapshots` / `after_snapshots` | Prefer latest snapshot ≤ first op; else latest |
| 7 | Claude `~/.claude/file-history/<session>/` | Basename match |
| 8 | Stitched `read_file` / `Read` **tool_results** (skip SearchReplace ack JSON; merge `N→` chunks) | Prefer coverage ≤ first op; else fattest stitch |
| 9 | None → patches get `patch_no_base` | — |

Reads are not privileged — they are one rung when git/sidecars lack the
path (untracked trees never committed). Timestamps prevent seeding a
post-edit image and then re-applying the same patches.

Default CLI behaviour enables rungs 3–8. `--no-seed` restores Write/patch-only MVP. `--seed-from` forces rung 2 first.

---

## Quarantine model

### Default output root

Real runs write **only** under an explicit quarantine directory:

```
~/.mnemo/replay/<run-id>/          # default when --out omitted
/tmp/mnemo-replay-<run-id>/        # acceptable override
<any-user-path>/                   # via --out; subject to safety checks below
```

`<run-id>` is a UTC timestamp + short random suffix (e.g.
`20260826T095012Z-a1b2c3`) so concurrent replays never collide.

### Never the session cwd by default

The session's `cwd` from `session_meta` is **context for path
resolution**, not the write target. Default `--out` must not equal any
indexed session cwd or git worktree root.

### Git worktree guard

Before creating files, the engine checks whether the quarantine root
**is or contains** a git repository's working tree (presence of `.git`
file or directory anywhere at or above the target path, or the target
path is inside a known repo root from the index).

| Condition | MVP behaviour |
|-----------|---------------|
| `--out` resolves inside a git work tree | **hard-fail** with message naming the repo root and suggesting `~/.mnemo/replay/…` |
| `--out` is a fresh empty directory outside any repo | **apply** |
| `--allow-live-tree` flag set (exact name for T150.8 CLI) | **apply** with a one-line stderr warning: `writing into live tree; quarantine contract waived` |

The override flag name is deliberately verbose; there is no short alias.

### Quarantine layout

Resolved file paths map under the quarantine root preserving **repo-relative**
structure when `session_meta.repo` is known and the absolute path lies
inside that repo:

```
<quarantine>/<repo-slug>/<path-relative-to-repo-root>
```

When repo is unknown or the path is outside the repo boundary, fall back
to **cwd-relative** layout:

```
<quarantine>/by-cwd/<sha256(cwd)[:8]>/<path-relative-to-cwd>
```

`<repo-slug>` is the `session_meta.repo` string with `/` → `--` (same
convention as elsewhere in mnemo). This keeps multi-session replay from
colliding when two sessions in different repos edit similarly named
relative paths.

### Permissions and symlinks

- Created directories: `0755`; created files: `0644`.
- The engine **never follows symlinks** when creating or modifying paths.
  If a path component under the quarantine root is an existing symlink,
  the op **hard-fails** for that path (partial-run rules apply).
- New symlinks are **never created** by replay.

---

## Normalised op timeline

Provider adapters emit a stream of normalised ops consumed by the shared
engine (🎯T150.2):

```go
// Conceptual shape — exact Go types land in T150.2.
type ReplayOp struct {
    Timestamp  time.Time // UTC; global sort key
    SessionID  string
    Source     string    // claude | codex | grok | cursor
    ToolUseID  string    // for audit trail; may be empty
    Path       string    // absolute path from transcript (pre-resolution)
    CWD        string    // session cwd at op time (for fallback layout)
    Repo       string    // session_meta.repo when known
    Kind       string    // write | patch | delete
    Body       []byte    // full content for write
    OldString  string    // patch: search anchor (Edit / search_replace / StrReplace)
    NewString  string    // patch: replacement text
    PatchText  string    // codex apply_patch raw hunk (engine parses)
}
```

### Global ordering

1. Collect ops matching scope (🎯T150.7).
2. Sort by `(timestamp ASC, session_id ASC, source ASC, tool_use_id ASC)`.
   Tie-breakers are stable but arbitrary — documented so tests can lock
   behaviour.
3. Apply sequentially to the quarantine virtual filesystem state.

### Last-writer-wins

For a given **quarantine-relative key** (after path resolution), later
ops supersede earlier ones:

| Kind | Effect on quarantine key |
|------|--------------------------|
| `write` | Replace entire file content |
| `patch` | Transform current quarantine content (see matrix for missing base) |
| `delete` | Remove file; later `write` recreates it |

**Conflict reporting:** when two ops in the **same replay run** target
the same quarantine key at the **same timestamp** (after normalisation
to millisecond precision), the engine applies the tie-break order above
and emits a **warning** in the run report (`conflict_same_ts: <key>`).
No interactive merge UI in MVP.

Cross-session duplicate paths are expected and resolve by last-writer-wins
— not an error.

---

## Scope selectors

The selector API (🎯T150.7) chooses which `tool_use` rows become ops.

| Shape | Parameters | Semantics |
|-------|------------|-----------|
| Single session | `session_id` | All file ops in that session, timestamp order |
| Intra-session window | `session_id`, `since`, `until` | Ops whose `messages.timestamp ∈ [since, until]` (inclusive) |
| Multi-session window | `since`, `until` | Ops across all sessions in range, merged into one global timeline |
| Filters (optional) | `repo`, `source` | Restrict to matching `session_meta.repo` / `session_meta.source` |

`source` filter values: `claude`, `codex`, `grok`, `cursor` (exact match
on `session_meta.source`).

**Tool inclusion:** only `tool_use` rows whose `tool_name` maps to a
replay kind (see provider table below). Paired `tool_result` rows inform
error/truncation policy but do not emit ops themselves.

**Out of scope rows:** `is_noise=1` messages are excluded.

---

## Path resolution and safety

### Input paths

Transcript paths arrive as absolute (`/Users/…/repo/foo.go`) or
occasionally relative. Adapters pass the path recorded in
`tool_file_path` or parsed from patch headers unchanged; the engine
resolves.

### Resolution algorithm

1. If path is relative, absolutise against session `cwd`.
2. Clean with `filepath.Clean` (platform-aware in engine; tests use
   forward slashes in reports for stability).
3. If absolutised path is under repo root → quarantine key
   `<repo-slug>/<rel-to-repo>`.
4. Else if under session cwd → quarantine key
   `by-cwd/<cwd-hash>/<rel-to-cwd>`.
5. Else → **skip+warn** (`path_outside_scope: <absolute-path>`).

### Escape refusal

After mapping to quarantine key, the engine joins `quarantineRoot + key`
and verifies the result is **strictly under** `quarantineRoot` using
`filepath.Rel` (reject `..` segments and drive-letter tricks on Windows).
Violations → **hard-fail** for that op (partial-run rules apply).

Absolute paths that traverse symlinks **outside** the quarantine root are
not followed; resolution uses the literal path string from the transcript.

---

## Provider signal sources

| Source | `tool_name` | Normalised kind | Payload location |
|--------|-------------|-----------------|------------------|
| Claude | `Write` | `write` | `tool_input.content` or `tool_input.file_text` |
| Claude | `Edit` | `patch` | `tool_input.old_string`, `tool_input.new_string`, `tool_file_path` |
| Claude | `StrReplace` | `patch` | same as Edit (if present in corpus) |
| Claude | `NotebookEdit` | — | **skip+warn** in MVP (`notebook_not_supported`) |
| Codex | `apply_patch` | `write` / `patch` / `delete` | `messages.text` (patch grammar); `tool_input` often nil |
| Grok | `write` | `write` | `tool_input` (normalised path + content fields) |
| Grok | `search_replace` | `patch` | `tool_input.old_string` / `new_string` or Grok aliases |
| Cursor | `Write` | `write` | `tool_input` |
| Cursor | `StrReplace` | `patch` | `tool_input` |
| Cursor | `Delete` | `delete` | `tool_file_path` |
| All | `Bash`, `shell`, `exec_command`, `run_terminal_command`, … | — | **skip+warn** (`shell_mutation_not_reconstructed`) |

Codex `apply_patch` grammar (MVP parser subset):

```
*** Begin Patch
*** Add File: <path>
+<line>
*** Update File: <path>
-<old>
+<new>
*** Delete File: <path>
*** End Patch
```

---

## Edge-case policy matrix

Each row states MVP behaviour: **apply**, **skip+warn**, or **hard-fail**.
The run report lists every skip/fail with the reason code cited here.
🎯T150.9 table-driven tests map one-to-one to these rows; forensics
ladder properties live in `disaster_test.go` (see implementation map).

| # | Edge case | MVP behaviour | Reason code |
|---|-----------|---------------|-------------|
| E1 | `Edit` / `search_replace` / … with no base after forensics ladder | **skip+warn** | `patch_no_base` |
| E2 | Patch op when base exists but `old_string` / deletion hunk not found in quarantine content | **skip+warn** | `patch_anchor_missing` |
| E3 | `tool_use` paired with `tool_result.is_error = 1` | **skip+warn** (do not emit op) | `tool_use_failed` |
| E4 | `tool_use` with no `tool_result` yet / missing pairing | **apply** (transcript-only reconstruction; warn once per session) | `tool_result_missing` |
| E5 | Truncated tool payload (empty `content`, patch text ends mid-hunk, JSON truncated in `tool_input`) | **skip+warn** | `truncated_payload` |
| E6 | Duplicate paths across sessions (same quarantine key) | **apply** (last-writer-wins) | — (info only: `supersedes_prior`) |
| E7 | `Delete` / Codex **Delete File** for path with no quarantine file | **apply** (no-op success) | `delete_missing` |
| E8 | Rename / move if a provider expresses it (Claude none; Codex none in MVP grammar; Cursor none) | **skip+warn** if encountered | `rename_not_supported` |
| E9 | Binary content (NUL bytes in write body, or `file` magic heuristic on decoded text) | **skip+warn** | `binary_not_supported` |
| E10 | Huge file (write body > 32 MiB after decode) | **skip+warn** | `file_too_large` |
| E11 | Bash / exec / shell-only writes (content never in structured tool) | **skip+warn** | `shell_mutation_not_reconstructed` |
| E12 | Claude file-history / Grok rewind | **On by default** in forensics mode (rungs 6–7); `--no-seed` disables | `file_history_miss` / seed source in report |
| E13 | Dry-run (`--dry-run`) | **apply** to in-memory plan only; zero filesystem mutations; report lists would-be outcomes | — |
| E14 | Partial failure mid-run (earlier ops applied, later op hard-fails) | **Stop or continue?** → **continue**; earlier writes stand; run exits non-zero if any hard-fail; report lists applied/skipped/failed per op | `partial_run` |
| E15 | Path escape (resolved quarantine path would leave root) | **hard-fail** for that op | `path_escape` |
| E16 | Path outside repo/cwd scope (see resolution §) | **skip+warn** | `path_outside_scope` |
| E17 | `--out` inside git worktree without `--allow-live-tree` | **hard-fail** (before any op) | `live_tree_refused` |
| E18 | Codex **Add File** with malformed patch (no `+` lines) | **skip+warn** | `malformed_patch` |
| E19 | Codex **Update File** / **Delete File** on path not yet in quarantine | **skip+warn** (same as E1 for update) | `patch_no_base` / `delete_no_base` |
| E20 | NotebookEdit / provider-specific unsupported tools | **skip+warn** | `tool_not_supported` |
| E21 | Quarantine path component is an existing symlink | **hard-fail** for that op | `symlink_in_path` |
| E22 | Same timestamp collision on same key | **apply** with tie-break order; emit warning | `conflict_same_ts` |

### Patch-without-base rationale (E1)

Edits are deltas. After the forensics ladder (🎯T150.10) exhausts git,
provider snapshots, and Read tool_results, **skip+warn** remains honest
— inventing an empty base would silently corrupt content.

### Failed tool_use rationale (E3)

`is_error=1` on the paired result means the tool did not succeed in the
original session; replaying its payload would fabricate changes that never
landed. Skip the op; include the tool name and id in the report.

### Dry-run vs apply (E13)

Dry-run executes the full pipeline — scope selection, adapter normalisation,
path resolution, patch simulation — but the engine's filesystem mutator is
a no-op. The report shows `would_apply`, `would_skip`, `would_fail` with
the same reason codes as a real run.

---

## Claude file-history enrichment (optional)

Claude Code copies touched files to:

```
~/.claude/file-history/<session-id>/<hash>/<filename>
```

Claude file-history is a default forensics rung. `SeedConfig.UseFileHist == nil` means enabled (`internal/replay/seed.go`). `--no-seed` turns it off with the other seed sources. There is no `--file-history` flag. When the rung is on:

1. For each `Write` whose transcript body is empty or truncated, look up
   the sidecar by matching basename and session id.
2. On match, use sidecar bytes as `Body`.
3. Sidecars are **never** copied blindly across mismatched absolute paths
   — basename match only when transcript path ends with the sidecar
   filename and the session id matches.
4. Missing sidecar → transcript-only path; may hit E5.

Replay must not **require** file-history for basic Write-only cases
(acceptance 🎯T150.3).

---

## Run report

Every CLI / API invocation emits a machine-readable summary (JSON to
stdout or sibling `.report.json` — exact surface in 🎯T150.8):

```json
{
  "run_id": "20260826T095012Z-a1b2c3",
  "quarantine_root": "/Users/me/.mnemo/replay/20260826T095012Z-a1b2c3",
  "dry_run": false,
  "ops_planned": 120,
  "ops_applied": 98,
  "ops_skipped": 20,
  "ops_failed": 2,
  "files_written": 45,
  "warnings": [{"code": "patch_no_base", "path": "…", "tool_use_id": "…"}],
  "failures": [{"code": "path_escape", "path": "…"}]
}
```

Exit code: `0` if no hard-fails; `1` if any `ops_failed > 0` or
`live_tree_refused`.

---

## Product surface (preview)

🎯T150.8 lands the user-facing entrypoint. Shapes assumed here:

```bash
# Single session, default quarantine
mnemo replay-files --session <id>

# Multi-session window, dry-run
mnemo replay-files --since 2026-08-01T00:00:00Z --until 2026-08-26T00:00:00Z \
  --source cursor --dry-run

# Explicit output. File-history is on unless --no-seed.
mnemo replay-files --session <id> --out ~/.mnemo/replay/manual-run
```

MCP exposure is optional and secondary; filesystem mutation prefers CLI.

---

## Implementation map

| Target | Owns |
|--------|------|
| 🎯T150.1 | This document |
| 🎯T150.2 | Shared replay engine (`internal/replay` or similar) |
| 🎯T150.3 | Claude adapter + optional file-history |
| 🎯T150.4 | Grok adapter |
| 🎯T150.5 | Codex `apply_patch` parser |
| 🎯T150.6 | Cursor adapter |
| 🎯T150.7 | Scope selector over `messages` / `session_meta` |
| 🎯T150.8 | CLI (+ optional MCP) |
| 🎯T150.9 | Fixture + matrix oracle tests |
| 🎯T150.10 | Forensics pre-image ladder (see above) |

### Forensics test strategy (T150.9 + T150.10)

Do **not** enumerate lost-laptop stories. Manufacture disasters and assert
load-bearing properties:

1. **Policy matrix** — `TestMatrixOracle` locks E-row skip/fail behaviour.
2. **Ladder units** — stitch / ack / path-match / commit-at-t0 / mtime guard.
3. **Disaster generator** (`disaster_test.go`) — plant known `T0`, destroy
   sources, recover:
   - perfect-base twin (explicit `--seed-from` / live tree) vs git-only
   - no silent invention (`DisableAll` → only `patch_no_base`)
   - source ablation shrinks coverage, never invents new paths
   - provenance order (CLI > worktree > git)
   - dry-run outcome parity; shuffle-stable quarantine bytes
   - miniaturised jevons-shaped rewind golden (`cockpit.css`)
   - mutation drill: corrupt seed must diverge from twin

Real incident corpses (scrubbed) accrete as goldens when recovery escapes.

---

## Out of scope (MVP)

- Reconstructing shell-induced mutations (E11).
- Rename/move ops not expressed in provider tool grammar (E8).
- Binary / huge files (E9, E10).
- NotebookEdit.
- Applying replay directly into live checkouts without `--allow-live-tree`.
- Three-way merge or interactive conflict resolution.
- Watching quarantine for re-ingest into mnemo.

---

## Cross-references

- Parent target: 🎯T150 in `bullseye.yaml`
- Ingest formats: `docs/design/codex-ingest.md`, `docs/design/grok-ingest.md`,
  `docs/design/cursor-ingest.md`
- Tool path normalisation: `internal/store/tool_input.go`
- Indexed columns: `messages.tool_name`, `tool_file_path`, `tool_input`,
  `is_error`, `session_meta.cwd`, `session_meta.repo`, `session_meta.source`
