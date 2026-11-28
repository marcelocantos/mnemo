# Integrator 41 audit intake — 2026-11-28

This is ledger and file work only. No builds, tests, gates, Pueue tasks, merges, daemon operations or remote Git actions ran. Findings are report-backed readings, not fresh reproductions. Unlabelled operational documentation contradictions were classified medium at intake; cosmetic wording and explicitly low findings were not promoted. No target was achieved.

Owner decisions and live-use holds: Existing signing, release and live-use holds stay open; T101/T33 still need owner certificates. No policy choice was made. Context-only verdict notes do not choose those contracts.

The audit branches predate Integrator 40’s ba81dfe. T225–T234 are already achieved on current main, and T235 remains open. Compression, backup and tool-output contradictions repaired there do not justify reopening T151/T201/T192; the older reports remain snapshots.

## Filed findings

| Target | Desired state |
|---|---|
| 🎯T238 | Published documentation accurately states the contract for “A bare mnemo is the daemon, and other invocations are commands” |
| 🎯T239 | Published documentation accurately states the contract for “A UUID Codex session resumes with codex resume” |
| 🎯T240 | Published documentation accurately states the contract for “Retention keeps one daily snapshot and two manual ones” |
| 🎯T241 | Published documentation accurately states the contract for “dedupe-entries and replay-files open the database themselves” |
| 🎯T242 | Published documentation accurately states the contract for “op=restore reads compactions and writes nothing” |
| 🎯T243 | Published documentation accurately states the contract for “The index can be behind the files on disk” |
| 🎯T244 | Published documentation accurately states the contract for “entries_v does not flatten onto the materialised indexes” |
| 🎯T245 | Published documentation accurately states the contract for “Streaming segmentation pins Claudia v0.12.0” |
| 🎯T246 | Published documentation accurately states the contract for “The stability note still fans out nine tools” |
| 🎯T247 | Published documentation accurately states the contract for “Design pages still name tools T143 removed” |
| 🎯T248 | Published documentation accurately states the contract for “Thread edits are the config file, and there is one mnemo_thread tool” |
| 🎯T249 | Published documentation accurately states the contract for “Compaction candidates have no recency floor” |
| 🎯T250 | Published documentation accurately states the contract for “Permission analysis has no caller” |
| 🎯T251 | Published documentation accurately states the contract for “A same-size rewrite is an mtime check, and the tag is per session” |
| 🎯T252 | Published documentation accurately states the contract for “File-history seeding has no --file-history flag” |
| 🎯T253 | Published documentation accurately states the contract for “A finished stem index stems plain words, and the default set is nine” |
| 🎯T254 | Published documentation accurately states the contract for “The stability catalogue's tail still describes an older daemon” |
| 🎯T255 | Published documentation accurately states the contract for “The vault guide names removed tools and a kqueue watcher” |
| 🎯T256 | Published documentation accurately states the contract for “A default vault does not write session, CI, PR, or repo notes” |
| 🎯T257 | Published documentation accurately states the contract for “The convergence report describes the April daemon in the present tense” |
| 🎯T258 | Regression coverage for “An Omp replay whose stamped model changed keeps one row” rejects the cited wrong behavior |
| 🎯T259 | Regression coverage for “A tail read that starts past the header still carries the header's model and project” rejects the cited wrong behavior |
| 🎯T260 | Regression coverage for “Voyage placements follow the response index when the payload is not in input order” rejects the cited wrong behavior |
| 🎯T261 | Published documentation accurately states the contract for “Compaction does not require the claude binary” |
| 🎯T262 | Regression coverage for “Omitting kinds on mnemo_search searches the default corpus set” rejects the cited wrong behavior |
| 🎯T263 | Regression coverage for “Re-ingest idempotency fails when the count query fails” rejects the cited wrong behavior |
| 🎯T264 | Regression coverage for “The required gates execute the live Cursor oracles, or those checks exist as hermetic tests that run” rejects the cited wrong behavior |
| 🎯T265 | Regression coverage for “A sub-second query budget is the budget the error reports” rejects the cited wrong behavior |
| 🎯T266 | Regression coverage for “Summariser auto-detect tests cannot see host binaries” rejects the cited wrong behavior |
| 🎯T267 | Regression coverage for “The Windows gate fails unless the checkout is the commit it was asked to test” rejects the cited wrong behavior |
| 🎯T268 | Regression coverage for “Disabling the summariser stops the summariser workers” rejects the cited wrong behavior |
| 🎯T269 | Regression coverage for “A silent watcher turns the symlink end-to-end check into a skip” rejects the cited wrong behavior |
| 🎯T270 | Published documentation accurately states the contract for “CLIP embeddings are off unless config opts in” |
| 🎯T271 | Published documentation accurately states the contract for “The out-of-scope list still declines sources the daemon ingests” |
| 🎯T272 | Published documentation accurately states the contract for “make bullseye is not a per-PR check, and no tool is named bullseye_convergence” |
| 🎯T273 | Published documentation accurately states the contract for “A Codex record id is the byte offset, and compressed rollouts are not read” |
| 🎯T274 | Published documentation accurately states the contract for “Grok extension lines are indexed, not skipped” |
| 🎯T275 | Published documentation accurately states the contract for “A custom backup destination that is away is staged” |

## Ledger verdicts

Changed existing records: 🎯T148.12, 🎯T148.6, 🎯T148.7, 🎯T51. Stale/duplicate rows already set aside retain that verdict; achieved-in-code rows were not achieved on an unrun check.

## Source reports

- filler/audit-tests-2026-11-28; mcp:launch:beb6090d2852a6586e691d9068549c539f1a86eddf161b8b0b2fdac38655bd33. Reports: `doc-drift-2026-11-28.md`, `test-honesty-2026-11-28.md`. Copied from committed blobs without changing report bytes.
- filler/audit-ledger-2026-11-28; mcp:launch:2e82fceec1669c1d366a220960103c10563eff2182ba919e9d3e305d132a6d8e. Reports: `ledger-2026-11-28.md`. Copied from committed blobs without changing report bytes.

Ledger structural validation completed without errors; advisory graph warnings remain where reported. No command checks were executed.
