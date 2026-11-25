# Reviewed branch port onto master

Source: `filler/t115-session-param` at
`b0a6d27cdd60a6e9fe16b536fe27883ad39b31f7`.
Merge base with master: `f4b6cc0df23f84081e7d95ed9ca79636807b9fa1`.
Destination: `filler/t115-on-master`, starting at local master
`59bcb40412ed1a570cbb71a8475432175db2eaf6`.

All 35 source commits were applied in chronological order with
`git cherry-pick`. No merge or rebase was used; the reviewed branch and
local master were left in place.

## Conflict decisions

The 34 commits that changed `bullseye.yaml` each conflicted only in its
generated `content_hash` comment. Every resolution retained the destination
checksum temporarily and the automatically merged target records, including
master's achieved backup targets 🎯T223 and 🎯T224 and the reviewed target
updates. The one commit without a ledger change (`ff5cec1`) applied cleanly.
Bullseye's `rehash` operation regenerated the combined ledger checksum with
an audit reason after all picks. Ledger validation reports no errors; its
unfinished-family advisories remain.

No code conflicts occurred. The automatic merges in `CLAUDE.md` preserved
master's backup deadline and hung-destination documentation and the reviewed
tool/config documentation. The automatic merge in
`internal/registry/diagchecks.go` preserved master's hung-destination warning
and added the reviewed image-description diagnostic. The complete
`internal/backup` tree and `internal/registry/backup_hang_darwin_test.go` are
identical to the destination master commit. 🎯T128 remains `identified`;
actual Codex session adoption is still unverified.

## Verification

Undo tests use the pre-change functions from master `59bcb40`, retaining all
unrelated reviewed changes so each mutation remains buildable. Every test
command uses `GOWORK=off go test -tags sqlite_fts5 -count=1 -timeout=3m`;
daemon checks additionally set `MNEMO_E2E=1`. Their daemons and CLI clients use
temporary homes and ephemeral ports, with explicit `MNEMO_ADDR` routing.
Sources are restored after each target, including on failure. Temporary
mutation sources and raw logs live outside the repository under
`scratch-root` and are removed after the results are recorded.

Harness corrections: Pueue 1732 stopped on a Ruby text-encoding mismatch
before running any test. Pueue 1733 caught the 🎯T115 undo, then rejected a
🎯T161 mutation that restored too much of `main.go` and therefore failed to
compile against the reviewed API interface. Neither harness error counts as
an expected product failure. The corrected 🎯T161 mutation restores only
`openLocalListeners` and `openDefaultLoopbackListeners`. Pueue 1735 continues
with the remaining targets and restored checks; the already-caught 🎯T115
undo was not repeated.

| Target | Change undone | Deciding failure | Restored evidence |
|---|---|---|---|
| 🎯T115 | Original `readSession` and `compactedSession` handlers | `TestSessionParameterLoadsByContent` rejects repo/latest/alias behavior; `TestSessionAndQueryContracts` rejects the alias-only call with `session_id is required` (1733). | Focused session, schema, legacy metadata-free, prefix/error-propagation and positional CLI checks pass (1735). Final real daemon MCP/CLI contract passes (1738). |
| 🎯T161 | Original `openLocalListeners` and `openDefaultLoopbackListeners` | `TestRefusedListenNamesHoldingPID` reports only address-in-use for explicit/implicit loopback; `TestDaemonBindFailureNamesHolder` omits the holder PID (1735). | Focused holder/timeout/listener tests pass (1735); real daemon bind failure test passes (1735 and 1738). |
| 🎯T157 | Original store `Query` and tool `query` | `TestAdHocQueryCapsResultsAtOneHundred`: nil error with 100 rows; `TestQueryResultMarksTruncation`: capped output looks complete (1735). After the fixture wait repair, real MCP returns 100 rows for 101 natural rows without `[truncated]` (1738). | Under-cap/exact-cap and over-cap focused tests pass (1735); real MCP 100/101 boundary passes (1738). |
| 🎯T148.9 | Original `extractMetaFromFile`, including its 1 MiB scanner limit | `TestExtractMetaFromFileReadsPastScannerCap` loses cwd/branch/topic; `TestMetadataBackfillReadsPastScannerCap` loses stored cwd/repo/topic (1735). | Both focused tests pass with the extractor restored (1735). |

Pueue 1735 is **not** an overall passing job: its restored focused tests
passed, but its final `TestSessionAndQueryContracts` failed before reaching
the contract assertions because the fixture had not finished ingesting. Its
first 🎯T157 product undo failed for that same adjacent reason and is **not**
counted as truncation evidence.

The listener-readiness check in `internal/e2e/e2e.go` only waits for TCP;
`Registry.startWorkers` starts cold ingest in a goroutine. The reviewed test
had assumed that connecting meant its fixture sessions were already indexed.
The port therefore adds a bounded, context-cancellable poll for both fixture
sessions and the cwd needed for path resolution. The original contract
assertions remain unchanged. With that repair, Pueue 1738 exits 0: the
truncation mutation fails at the intended 101-row assertion, then both
`TestSessionAndQueryContracts` and `TestDaemonBindFailureNamesHolder` pass
fresh on restored source. This is the only source change beyond the picks.

## Full gate and final disposition

The full gate ran exactly once, plainly in this worktree at checkpoint
`97f30480407a9b582005a58aa1ddb7c78d236f5f`, with no isolation wrapper,
resource overrides or Pueue setting changes:

```sh
pueue add --group default --label 'mnemo reviewed branch port make bullseye on master' -- make bullseye
pueue wait 1739
```

Pueue 1739 exited **0** on 2026-11-26 (03:30:32–03:41:17 AEDT):
formatting, vet, build, tests and clean-tree checks all passed. The store
package passed in 286.334 s. The linker reported its existing duplicate
`-lc++` warning. `TestRunTakesOwedSnapshotWhenDestinationReturns` did not
fail; the conditional master reproduction was therefore not triggered.
The standard gate excludes the opt-in daemon suite; fresh daemon evidence
is the separate passing run 1738 above.

Only this audit result is committed after the measured checkpoint; no code
or target state changes follow the passing gate. 🎯T128 remains open. Local
master and the reviewed branch retain their original tips. No installed
mnemo binary, database or LaunchAgent was accessed or changed, and no
request was sent to its port. No subagents, push, PR, release or Pueue
configuration change were used. Temporary mutation files and the run's
finished Pueue entries were removed after recording their results here.

## Commit correspondence

Every row with a ledger change used the checksum-only resolution described
above; `ff5cec1` was the sole clean pick.

| Reviewed commit | Ported commit | Change |
|---|---|---|
| `fbdf566` | `67cfd14` | Let one session parameter load an id, a repo, or latest (🎯T115) |
| `505b1b2` | `d3a1ea5` | Resume a Codex session with the verified CLI command (🎯T128) |
| `ec7c101` | `fc19cf0` | Name the process that already holds the listen port (🎯T161) |
| `6022b6a` | `a00268b` | Mark a mnemo_query result that hit the row cap (🎯T157) |
| `721c32a` | `e72d745` | Read session metadata past the 1 MiB scanner cap (🎯T148.9) |
| `0d97fb2` | `2456235` | Record frontier choices left open (🎯T148.6, 🎯T148.7, 🎯T108, 🎯T86, 🎯T89, 🎯T150.1, 🎯T183.1) |
| `e6abeff` | `2c9adf6` | Repair session aliases and verify the reviewed product paths |
| `a3b933a` | `9b04fda` | Restore replay umbrella dependencies (🎯T150) |
| `67f37cb` | `85bd757` | Restore vault umbrella dependencies (🎯T64) |
| `2e941a2` | `85ea991` | Record verified ingest acceptance (🎯T210) |
| `bbe6555` | `55165a5` | Record verified ingest acceptance (🎯T211) |
| `fe819e5` | `892720c` | Record verified ingest acceptance (🎯T212) |
| `fb43dac` | `ffea696` | Record verified ingest acceptance (🎯T213) |
| `40c3ac5` | `4bf3ceb` | Record verified ingest acceptance (🎯T214) |
| `1c52b33` | `781b91c` | Record verified ingest acceptance (🎯T215) |
| `0645fc4` | `9d41cc8` | Record verified ingest acceptance (🎯T216) |
| `c6c6d5b` | `af0bf28` | Record verified ingest acceptance (🎯T217) |
| `ff4775c` | `289d44d` | Record verified ingest acceptance (🎯T218) |
| `5d4706b` | `01262b3` | Record verified ingest acceptance (🎯T219) |
| `4ae69ad` | `1c9eee5` | Narrow the HTTP store dependency (🎯T148.1) |
| `0668a31` | `dc8f68a` | Keep published tools aligned with the ledger (🎯T148.3) |
| `c535d06` | `40e7749` | Retire inert TODO index wiring (🎯T148.4) |
| `5ac6faa` | `80fce99` | Expand spans after unified search (🎯T148.5) |
| `04abf78` | `1daa590` | Remove APIs left behind by retired tools (🎯T148.8) |
| `74d5f46` | `17a7c99` | Lock the plugin filesystem capability boundary (🎯T148.11) |
| `16236a2` | `3e6a922` | Preserve positional session reads with aliases (🎯T115) |
| `d807dbc` | `cec2617` | Give image description an owner stop switch (🎯T186) |
| `ff5cec1` | `12007ef` | Add live transcript exclusion matching (🎯T182.1) |
| `990c920` | `f6ab631` | Verify exclusion config failure and tree semantics (🎯T182.1) |
| `d3b68ec` | `1c2d7d4` | Enforce transcript exclusions without phantom backlog (🎯T182.2) |
| `73b260e` | `6906b98` | Document subsystem controls and ratchet the command guide (🎯T171) |
| `bcf48b0` | `24ffa49` | Share column deprecation contracts with the packer (🎯T180) |
| `03b737f` | `bd4230d` | Keep legacy reads independent of optional metadata (🎯T115) |
| `614234c` | `60616f0` | Make the missing-resume-binary undo check safe (🎯T128) |
| `b0a6d27` | `9718108` | Record review evidence and remaining frontier decisions |
