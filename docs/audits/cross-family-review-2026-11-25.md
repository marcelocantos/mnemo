# mnemo cross family review

Reviewed branch: `filler/t115-session-param`. Frozen base: `f4b6cc0df23f84081e7d95ed9ca79636807b9fa1`, the merge base at review start. The working tree was clean. Local master advanced independently to `59bcb40412ed1a570cbb71a8475432175db2eaf6` during this review; no master integration was performed.

The reviewed behavior is confirmed except for actual Codex session adoption. Session compatibility defects were repaired. Continuation added independently tested local fixes, and left the remaining frontier open with explicit scope/design reasons.

## Verdicts on the maker's targets

| Target | Verdict | Deciding evidence |
|---|---|---|
| 🎯T115 | Repaired | Handler/resolver undo failed in Pueue 1574. New fail-first checks found required `session_id` blocking alias-only schema calls, wildcard ID prefixes, lost CLI positional syntax, missing optional metadata, and swallowed DB errors. `TestSessionSchemaAcceptsEitherName`, `TestSessionReferencePrefixIsLiteral`, `TestSessionCLIKeepsPositionalReference`, `TestLegacySessionReadWithoutMetadata`, `TestSessionProjectReferenceWithoutMetadata`, and `TestSessionReferencePreservesDatabaseErrors` pass. The real daemon/CLI test `TestSessionAndQueryContracts` passes in final Pueue 1602. |
| 🎯T128 | Not achieved | `TestCodexResumeUsesVerifiedCLI` fails without the Codex case. Removing the executable-availability guard fails `TestOpenNamesMissingResumeBinary`; the test is isolated from terminal side effects. `codex --version` reports `codex-cli 0.167.1`; `codex resume --help` independently confirms UUID/session-name syntax. No indexed Desktop/IDE session was actually adopted by the CLI. Reopened in the ledger. |
| 🎯T161 | Confirmed | Undoing the main bind diagnostics makes `TestRefusedListenNamesHoldingPID` print only address-in-use without the PID (1574). A real daemon subprocess similarly fails `TestDaemonBindFailureNamesHolder` under undo (1583). Restored final subprocess check passes (1602). Identity, missing-holder and bounded-probe unit tests pass. |
| 🎯T157 | Confirmed | Undo gives `query error = <nil>, want a truncation marker; got 100 rows` in `TestAdHocQueryCapsResultsAtOneHundred`, and the tool result looks complete (1574). Final real MCP test proves 100 rows are unmarked and 101 natural rows return 100 plus `[truncated]` (1602). In-tree callers retain capped data or declare their bound; dead template APIs were later removed. |
| 🎯T148.9 | Confirmed | Extractor undo gives empty cwd/branch/topic (1574). `TestMetadataBackfillReadsPastScannerCap` additionally fails under undo with empty stored cwd/repo/topic (1583), then passes restored. ENT-009 is closed in the original audit. |

`0d97fb2` changes target context only. Its open-target choices do not claim implemented behavior and have no behavior to undo. Those targets remain open.

## Verification commands and results

The full gate was run exactly once, without changing Pueue settings:

```sh
pueue add --group default --label 'mnemo cross-family review gate' -- \
  env GOMAXPROCS=2 GOFLAGS=-p=2 make bullseye
pueue wait 1572
```

Result: exit 0, `✓ fmt`, `✓ vet`, `✓ build`, `✓ tests`, `✓ clean tree`.
This gate preceded continuation changes. The backup test did not recur, so the conditional master reproduction/flake-target step was not triggered.

Undo batches: 1574 and 1583 both exited 0 because every selected mutation failed for its intended behavior, and originals were restored. Additional fail-first tests and registry/plugin mutations are described in the target attestations. An initial daemon-test submission (1579) had a shell argument-quoting error; corrected submission 1581 passed. It is not counted as product evidence.

Fresh checks after continuation:

```sh
env GOWORK=off GOMAXPROCS=2 GOFLAGS=-p=2 \
  go test -tags sqlite_fts5 -count=1 ./internal/store
# Pueue 1599: ok internal/store 62.884s
# The subsequent resolver changes passed focused resolver/store/tool checks.

env GOWORK=off GOMAXPROCS=2 GOFLAGS=-p=2 \
  go test -tags sqlite_fts5 -count=1 . ./internal/tools ./internal/api \
  ./internal/registry ./internal/plugin ./internal/sessiongo
# Pueue 1601: every listed package ok

env GOWORK=off GOMAXPROCS=2 GOFLAGS=-p=2 MNEMO_E2E=1 \
  go test -tags sqlite_fts5 -count=1 -v \
  -run 'TestSessionAndQueryContracts|TestDaemonBindFailureNamesHolder|TestImageDescriptionDisabledIsDeliberate|TestTranscriptExclusionsApplyToLiveIngest' \
  ./internal/e2e
# Pueue 1602:
# --- PASS: TestSessionAndQueryContracts
# --- PASS: TestDaemonBindFailureNamesHolder
# --- PASS: TestImageDescriptionDisabledIsDeliberate
# --- PASS: TestTranscriptExclusionsApplyToLiveIngest
# PASS

env GOWORK=off GOMAXPROCS=2 go vet -p=2 -tags sqlite_fts5 \
  ./internal/api ./internal/sessiongo ./internal/tools ./internal/store \
  ./internal/registry ./internal/plugin .
# exit 0
```

Formatting and `git diff --check` pass. Ledger validation has no errors; advisory unfinished-family warnings remain. A final convergence scan used `skip_invariants=true` to avoid repeating the full gate. Its release suggestion was not executed because releases are forbidden by this brief.

Existing caller compatibility: the original tool names and parameter types remain. `session_id`, `role`, `offset`, `limit`, and `addenda_limit` remain usable. The individually required `session_id` restriction was removed so its new alias can be used alone; the handler still rejects missing/disagreeing references. Legacy positional CLI reads and metadata-free exact/prefix reads are exercised against the isolated product.

## Continuation verdicts

| Target | Verdict | Evidence |
|---|---|---|
| 🎯T148.1 | Repaired | `TestHTTPBackendSurface` failed at the 73-method dependency. HTTP now consumes nine methods, its fake implements only those, and affected API/session/root tests and vet pass. |
| 🎯T148.3 | Repaired | `TestReadmeToolLedger` first reported missing `mnemo_hours`; it now compares README tables with the tool ledger in both directions and passes. |
| 🎯T148.4 | Repaired | TODO watch interest and config/setter absence checks fail before/under undo and pass after removing inert config, reload and watch wiring. Historical tables remain. |
| 🎯T148.5 | Repaired | `TestExpandedSearchKeepsUnifiedRankingAndCorpora` first failed on legacy backend dispatch. Expanded search now enriches unified hits, retaining other corpora and ranking; real MCP check passes. |
| 🎯T148.8 | Repaired | `TestRetiredQueryAPIsAbsent` first found all four dead exports. They and obsolete interface/fake requirements are gone; historical tables remain. |
| 🎯T148.11 | Confirmed | The actual plugin host/proxy denies `os.Open` of a private sentinel. Injecting that capability makes the test return the sentinel and fail. This is a capability-boundary check, not OS process isolation. |
| 🎯T180 | Repaired | Registry coverage derives compressed/generated-column inventory from the shipped schema. Removing the tool-output registration fails read, schema and GC checks. GC round-trip and real MCP routing pass. The registry also generates entries materialisation and supported GC families. |
| 🎯T182.1 | Repaired | Config/matcher checks cover raw cwd, encoded project paths, directory trees, negation, live changes and invalid config; matcher mutation fails. |
| 🎯T182.2 | Repaired | Before: excluded files wrote two entries. After: no entries/summary/meta/cursor rows and no phantom backlog. A live daemon watcher observes a newly excluded transcript after config change and leaves it out of the index. |
| 🎯T186 | Repaired | Disabled startup/forward/claimed-batch work stays unclaimed or releases its claim; toggling works without restart. Real daemon diagnostics distinguish deliberate disablement. Provider-path controls are audited in CLAUDE.md. No hosted call was made to test a no-spend guard. |
| 🎯T171 | Not achieved | CLI/op coverage and budget/egress documentation are repaired and ratcheted. Changing the documented historical outbound defaults to satisfy the blanket opt-in premise still needs a policy decision. |
| 🎯T64 | Not achieved | Umbrella dependency validation repaired; lessons/cross-repo children remain open. |
| 🎯T150 | Not achieved | Umbrella dependency validation repaired; replay design/implementation remain open. |
| 🎯T210 | Confirmed | Fresh acceptance tests: `TestUnifiedMessageChannelKeepsForeignIDSpaces`, `TestHitsResolveToTheirOwnRows`. |
| 🎯T211 | Confirmed | Fresh acceptance tests: `TestCodexTailBatchKeepsModel`, `TestCodexHeaderOnlyBatchKeepsSubagent`. |
| 🎯T212 | Confirmed | Fresh acceptance tests: symlinked-root walk, shared cursor, real Watch, and Codex append deduplication. |
| 🎯T213 | Confirmed | `TestOmpReplayIgnoresStampedModel` passed fresh. |
| 🎯T214 | Confirmed | `TestCursorTimestampKeepsUTCOffset` passed fresh. |
| 🎯T215 | Confirmed | `TestStaleRestartedBatchKeepsTheCursor` and `TestRestartedWriteStillReplacesAnotherGeneration` passed fresh. |
| 🎯T216 | Confirmed | Both `TestZeroOffset*Rewrite*` acceptance cases passed fresh. |
| 🎯T217 | Confirmed | `TestMustScanSubDirsIsDeliveredAsRescan` and `TestRescanNominatesTranscriptsWithoutEvents` passed fresh on darwin. |
| 🎯T218 | Confirmed | Cursor/Omp tail timestamp and bounded-lookback acceptance tests passed fresh. |
| 🎯T219 | Confirmed | Both deleted-row and noise-flip stem-backfill acceptance cases passed fresh. |

The 🎯T210–🎯T219 implementations were already in the frozen base. Their commits here correct target state after fresh tests; they add no behavior. Their full acceptance test names are preserved in ledger attestations. The fresh command used `go test -p=2 -tags sqlite_fts5 -count=1 -v -run <those names> ./internal/store ./internal/store/fswatch`; both packages reported PASS.

## Local commits added

- `e6abeff` Repair session aliases and verify the reviewed product paths
- `a3b933a` Restore replay umbrella dependencies (🎯T150)
- `67f37cb` Restore vault umbrella dependencies (🎯T64)
- `2e941a2` Record verified ingest acceptance (🎯T210)
- `bbe6555` Record verified ingest acceptance (🎯T211)
- `fe819e5` Record verified ingest acceptance (🎯T212)
- `fb43dac` Record verified ingest acceptance (🎯T213)
- `40c3ac5` Record verified ingest acceptance (🎯T214)
- `1c52b33` Record verified ingest acceptance (🎯T215)
- `0645fc4` Record verified ingest acceptance (🎯T216)
- `c6c6d5b` Record verified ingest acceptance (🎯T217)
- `ff4775c` Record verified ingest acceptance (🎯T218)
- `5d4706b` Record verified ingest acceptance (🎯T219)
- `4ae69ad` Narrow the HTTP store dependency (🎯T148.1)
- `0668a31` Keep published tools aligned with the ledger (🎯T148.3)
- `c535d06` Retire inert TODO index wiring (🎯T148.4)
- `5ac6faa` Expand spans after unified search (🎯T148.5)
- `04abf78` Remove APIs left behind by retired tools (🎯T148.8)
- `74d5f46` Lock the plugin filesystem capability boundary (🎯T148.11)
- `16236a2` Preserve positional session reads with aliases (🎯T115)
- `d807dbc` Give image description an owner stop switch (🎯T186)
- `ff5cec1` Add live transcript exclusion matching (🎯T182.1)
- `990c920` Verify exclusion config failure and tree semantics (🎯T182.1)
- `d3b68ec` Enforce transcript exclusions without phantom backlog (🎯T182.2)
- `73b260e` Document subsystem controls and ratchet the command guide (🎯T171)
- `bcf48b0` Share column deprecation contracts with the packer (🎯T180)
- `03b737f` Keep legacy reads independent of optional metadata (🎯T115)
- `614234c` Make the missing-resume-binary undo check safe (🎯T128)

This audit/disposition commit follows those commits. No push, PR, release, install, deploy, master merge or service restart was performed. No subagents were spawned.

## Remaining frontier dispositions

Each remaining leaf was reviewed against the brief's exclusions and left open, not deferred or achieved. Dependent replay/exclusion/affordability targets remain blocked by their prerequisites. These classifications exhaust the remaining frontier for this run; they are design/scope judgments, not claims that the desired states are satisfied.

| Target | Verdict | Reason not continued |
|---|---|---|
| 🎯T150.1 | Not achieved | Needs replay policy decisions for missing bases, conflicts, failed/truncated tools, symlinks and partial failure; the brief excludes design decisions. Its dependent replay targets remain blocked. |
| 🎯T182.3 | Not achieved | Acceptance explicitly requires probing the live index/backlog. The review forbids installed mnemo/database access. No claim is made that already-indexed sessions stop being compaction candidates. |
| 🎯T183.1 | Not achieved | Requires reproducing the September cost figures from the live index, forbidden here. |
| 🎯T183.2 | Not achieved | Needs the provider/model C_call calibration and W_est/tokenless fallback policy recorded in T183.1, plus a real summariser affordability check. No estimates or policy thresholds were invented in this review. |
| 🎯T183.3 | Not achieved | Missing-usage charging must use the same C_call model and accounting units as T183.1/T183.2; those are not established here. No fabricated charge is written. |
| 🎯T183.4 | Not achieved | Depends on the same W/O/tokenless accounting definition and acceptance against the running daemon. Live-index verification is outside this review. |
| 🎯T64.12 | Not achieved | Needs a choice of non-theme cross-repo signal, a false-positive policy and a product surface; these are design decisions, not a mechanical theme-engine change. |
| 🎯T64.9 | Not achieved | Needs lesson promotion/clustering quality and legacy annotation-retention policy to be settled before expanding the destructive GC surface. No real vault or owner annotations were touched. |
| 🎯T108 | Not achieved | Needs owner-facing attribution/proxy definitions for the four p cost terms; kept open as a product/design decision. |
| 🎯T128 | Not achieved | Local command generation, missing-binary behavior and codex-cli 0.167.1 help are verified; actual adoption of an indexed Desktop/IDE session is not. Requires a live CLI/terminal/provider check outside the review limits. |
| 🎯T133 | Not achieved | Requires semantic supersession judgments and the motivating cross-session corpus/provider evaluation; no live index or model calls are allowed here. |
| 🎯T134 | Not achieved | Recording provenance is partly present already, but acceptance includes incremental redraw quality/cost and replacement coverage. That needs an agreed current-best derivation and provider/corpus validation. |
| 🎯T138 | Not achieved | Requires a larger gold corpus and live model sweep with independently judged label/boundary quality. |
| 🎯T148.10 | Not achieved | Requires a CI policy/job and remote CI evidence; this repo deliberately has no CI and the review forbids Ship/remote-service work. |
| 🎯T148.12 | Not achieved | Requires changing the no-CI delivery policy or its CI acceptance; no CI was invented in a local review. |
| 🎯T148.2 | Not achieved | Standalone dependency build was tried with a modfile removing the sibling replace. Published sqldeep v0.23.0 fails with fatal error: sqldeep.h file not found (native artifacts live outside the Go module). A packaging fix or approved vendoring strategy is needed; no sibling repo was changed. |
| 🎯T148.6 | Not achieved | Formatting is clean and locally enforced; the remaining acceptance requires a CI job, conflicting with the repository's deliberate no-CI policy. |
| 🎯T148.7 | Not achieved | Local darwin and isolated daemon MCP evidence pass; the remaining acceptance requires PR CI/macOS matrix policy, excluded here. |
| 🎯T171 | Not achieved | README command/op ratchets and subsystem documentation are repaired. The blanket all-hosted-features-opt-in premise still contradicts historical enabled model-worker/GitHub defaults; changing those defaults needs an owner policy decision. |
| 🎯T175 | Not achieved | Acceptance requires remeasuring accumulated CPU time on the real daemon/corpus after refusal/backoff changes. Installed-service access and timing judgments at current machine load are excluded. |
| 🎯T177 | Not achieved | Absolute-WAL warning multiplier/duration and reader-attribution policy are unspecified design decisions; no guessed N/M thresholds were introduced. |
| 🎯T178 | Not achieved | The current gh path reports unresolved-repository GraphQL errors rather than a typed HTTP-404 contract. Quarantine classification/threshold/recheck policy needs a design that separates permanent deletion from auth-scoped invisibility, and a live provider check; neither was guessed. |
| 🎯T179 | Not achieved | Retiring COALESCE requires a decided transition between canonical sqlift view definitions, materialisation readiness and early read availability. The direct-view versus generated-decoder strategy and startup behavior need design before changing this schema contract. |
| 🎯T181 | Not achieved | Local snapshot/index-only machinery already exists, but acceptance explicitly requires measuring the live daemon under normal ingest load; prohibited here. |
| 🎯T184 | Not achieved | Requires retrieval/cost comparison on the real corpus and provider subscription budget, plus an owner re-enablement decision. |
| 🎯T188 | Not achieved | Acceptance explicitly includes re-enabling auto_backfill on the owner's machine and measuring CPU. That installed-service/config operation is forbidden. |
| 🎯T189 | Not achieved | Acceptance explicitly requires cost measurement on the owner's approximately 97k-cursor corpus under normal load, excluded by this review. |
| 🎯T202 | Not achieved | The implementation already records prior copy-based evidence, but the remaining acceptance is the owner's judgment that daily hours are plausible; no owner judgment was fabricated. |
| 🎯T51 | Not achieved | Requires a release soak window, reference-database GC and recovery measurement; releases and the installed/reference store are out of scope. |
| 🎯T54 | Not achieved | Needs an incremental/cached cwd-discovery and root-deprecation design that avoids the documented multi-million-row hot scan. Expanding crawl scope was not attempted without that design and a representative corpus check. |
| 🎯T66 | Not achieved | Requires fresh-context Claude model evaluations and a decision on the generated resource versus always-loaded schema contract; hosted provider work is excluded. |
| 🎯T69 | Not achieved | A dependency upgrade requires checking current released API compatibility and the real compactor/provider path, whose live gate is not available within the no-credentials/no-remote limits. |
| 🎯T86 | Not achieved | Has an explicit human gate selecting popup signals before broad implementation. |
| 🎯T89 | Not achieved | Has an explicit human gate and requires Windows ARM64 VM/native-head work, both outside the review. |

## Limits and deviations

- Actual Codex session adoption, Windows behavior, hosted-model evaluation, live-index performance and owner judgment were not verified.
- The deprecated-column scanner retains its existing SQL-shape and storage-test exemptions. Dynamic SQL and user queries are outside its reach; registry/source-schema agreement is checked independently.
- One early CLI fixture made an unintended read-only `read-session` request to the installed daemon because CLI routing uses `MNEMO_ADDR`, not `MNEMO_HOME`. It returned “no session found.” The fixture now pins the isolated daemon's address. No restart or configuration/LaunchAgent change was performed. Server-side accounting effects of that request were not inspected, to avoid further installed-service access.
- Early daemon fixtures isolated `MNEMO_HOME` but inherited `HOME`; one undo failure exposed a crash-log path under `~/.mnemo/crash`. Fixtures now isolate both. Temporary source mutations were restored and ignored review scripts/modfiles were removed.

