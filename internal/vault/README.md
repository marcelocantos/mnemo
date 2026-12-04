# Vault export (Obsidian / Logseq)

## Why

mnemo's knowledge graph is *wide but shallow*: it captures everything
automatically but understands nothing. A human knowledge graph is the
reverse — *deep but narrow*: well-understood, but only what you chose
to write down.

The vault bridges them. When `vault_path` is set, mnemo continuously
materialises its SQLite graph as Markdown files. You annotate, connect,
and extend the notes in Obsidian or Logseq. Those additions are indexed
by mnemo's FTS5 engine within ~2 seconds of saving — so every
`mnemo_search` query searches both automated and human content together.

Concrete gains:

- **Context that survives sessions** — decisions, tradeoffs, and
  lessons learned accumulate in one place, readable without querying
  mnemo
- **Serendipitous cross-linking** — annotate a session note in one
  repo; a future search in a *different* repo surfaces it
- **Correcting AI blind spots** — mnemo's automated extraction misses
  nuance. Add context below the fence; it becomes searchable immediately
- **Human insight amplifies automated signal** — the generated graph
  grows by itself with every session; you only annotate the parts that
  matter, with zero maintenance burden on the rest

## What gets exported

New vaults use the v2 layout (default since v0.49.0; an empty
`vault_layout` resolves to v2). Decisions, memories, patterns, and
themes land under `_mnemo/`, beside the wing's `index.md` and
`README.md`. The root `index.md`, plans, targets, skills, and configs
are written at the vault root on every layout. Session, CI, PR, and
repo notes are written only when `vault_layout` is `v1` or `both`, also
at the vault root (`internal/vault/names.go`, `vault.go`, `wing.go`).

```
<vault_path>/
├── index.md                   — root index (repos + total sessions)
├── plans/                     — implementation plans (vault root)
├── targets/                   — convergence targets (vault root)
├── skills/                    — skill procedures (vault root)
├── configs/                   — CLAUDE.md notes (vault root)
└── _mnemo/
    ├── index.md               — wing index
    ├── README.md              — what the wing holds
    ├── decisions/<repo>/      — detected proposal + outcome pairs
    ├── memories/              — project memory files
    ├── patterns/              — recurring workarounds + _index.md hub
    │                            (≥ 3 occurrences across ≥ 2 sessions)
    └── themes/                — document-level clusters
```

`v1` and `both` also write `sessions/`, `repos/`, `ci/`, and `prs/`
at the vault root. They are not under `_mnemo/`.

The `_mnemo/` prefix keeps generated content in one fenced subtree so your
own vault notes coexist cleanly without namespace collisions.

## Migrating an existing vault (v1 → v2)

If you set `vault_path` before v0.49.0, your vault is in v1 layout (files at
the vault root). Use the `vault_layout` config key to migrate:

```json
{ "vault_layout": "both" }
```

`"both"` writes to both the old root layout and the new `_mnemo/` namespace
simultaneously. Once you're happy with the new layout (typically after a few
days of normal use), switch to `"v2"` and remove the old root-level dirs:

```json
{ "vault_layout": "v2" }
```

mnemo emits a warning if `vault_layout="both"` has been soaking for more than
30 days (`vault_layout_soak_warn_after` is configurable). New vaults default
to `"v2"` and need no migration. Valid values: `"v1"`, `"both"`, `"v2"`.

Each note includes YAML frontmatter (tags, aliases, wikilinks) and a
`<!-- mnemo:generated -->` fence. Everything above the fence is
rewritten on each sync; everything below is **yours and is never
touched**.

## How to enable

Two paths, both equivalent. Pick whichever is more convenient.

**Live (no restart)** — edit `~/.mnemo/config.json` and set
`vault_path`:

```json
{ "vault_path": "~/Documents/mnemo-vault" }
```

The daemon watches the file, validates the change, stops the old vault
workers (if any), and starts new ones against the new path. There is no
config tool: since 🎯T156 the file is the only writer. Run
`mnemo --help-config` for the schema.
An initial sync kicks off in the background. Setting `vault_path` back
to `""` disables vault export the same way.

**Edit-and-restart** — add `vault_path` to `~/.mnemo/config.json`
directly:

```json
{
  "vault_path": "~/Documents/mnemo-vault"
}
```

Then restart:

```bash
brew services restart mnemo
```

`~` expands to your home directory. The directory is created on first
startup — you don't need to create it manually.

**Verify it's working** — in any Claude Code session, ask Claude to
call `mnemo_vault` with `op=status`. It will report the vault path and the number
of Markdown files written. A freshly populated vault of 200 sessions
takes under 10 seconds; 5,000 sessions under 2 minutes. Subsequent
daemon restarts are near-instant because mnemo embeds the entity
timestamp in each note and skips files that are already up to date.

Then open the directory in Obsidian (`Open folder as vault`) or Logseq
(`Add a local graph`). No plugins required — the vault uses only core
features: YAML frontmatter, `[[wikilinks]]`, and standard Markdown.
Subsequent syncs run every 5 minutes in the background.

## Adding human knowledge

Two ways to flow content into mnemo's index:

**Annotate generated notes** — edit below the fence:

```markdown
# My session

*Generated content above — do not edit*

<!-- mnemo:generated -->

## My notes

Worth revisiting — approach has known edge cases with concurrent writes.
```

**Drop standalone `.md` files anywhere in the vault** — files without
a `<!-- mnemo:generated -->` fence (your own Obsidian/Logseq notes,
reading lists, design sketches, …) are indexed in full. mnemo never
overwrites them; only the directories it creates carry generated content.

Either way, mnemo picks up changes within ~2 seconds (OS-native file
watcher) and the new content becomes searchable via `mnemo_search`
results tagged `[vault]`. Deleting a file (or moving it out of the
vault) removes its index entry on the next sync.

## Manual sync

In any Claude Code session, ask Claude to call the vault tools:

- `mnemo_vault` `op=sync` — triggers an immediate full sync (writes all
  changed notes; skips unchanged files)
- `mnemo_vault` `op=status` — shows vault path and current file count

## Performance

When `vault_path` is **not set**, vault code is entirely inactive — no
goroutines, no file I/O, zero overhead.

When enabled, the cost is:

- **Initial sync**: scans all indexed entities on startup; an entity
  timestamp embedded in each note (just above the fence) makes
  restarts near-instant by skipping unchanged files
- **Periodic sync**: one `Sync()` call every 5 minutes, writing only
  changed files
- **File watcher**: FSEvents on macOS and fsnotify on other systems
  (`internal/store/fswatch`). CPU overhead is ~zero when the vault is
  idle; fires only on file changes
