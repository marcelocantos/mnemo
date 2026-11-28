# Test honesty, 2026-11-28

Read-only audit of whether the suite and the gates can fail when the
product is wrong. Every finding is by reading. No test was run. There
is no `.github` workflow. The required gates are `make bullseye`
([Makefile](../../Makefile)) and `scripts/win-validate.sh`. Both run
`go test -tags sqlite_fts5`. `make test-scale` and `make e2e` are
optional and are not gates.

Scope for this pass: ingest (Codex, Grok, Cursor, Oh My Pi, JSONL
resume), query (`Store.Query`, `mnemo_query`, unified search), and
provider selection (summariser CLI resolution, Voyage embeddings,
Anthropic labels). There is no Go package with those names; the code
lives in `internal/store`, `internal/tools`, and `internal/cluster`.

Confirm any finding by running the command in that section. Leave the
product code as it is until the new assertion fails for the reason the
section names.

## An Omp replay whose stamped model changed keeps one row

Severity: high. A green run of the test named for invariant D6 leaves
a second `mnemo-replay:` row possible. Duplicate transcript rows are
what the replay key exists to prevent.

File: [internal/store/omp_replay_model_test.go](../../internal/store/omp_replay_model_test.go) lines 16–39.
Product: [internal/store/jsonl_lines.go](../../internal/store/jsonl_lines.go) lines 717–738 (`dropStampedModel` on `message.model`).
Stamp site: [internal/store/omp.go](../../internal/store/omp.go) lines 467–470.

By reading. The comment says a record is first stored with no model,
then replayed with a `model_change` in the batch. The body writes
`synthetic-model` on every generation (`model+first`, then
`model+first+tail`, then the same bytes after `Rename`). `readerOmp.line`
always sets `"id":"m-"+marker` ([jsonl_resume_test.go](../../internal/store/jsonl_resume_test.go) line 328), so
`ompEntryUUID` is stable. The hash of a record whose model never
changes matches with or without `dropStampedModel`. Deleting both
`dropStampedModel` calls still leaves `countText(...) == 1`.

The Codex twin does change the stamp, from `model-one` to `model-two`,
and is the shape this test should have
([jsonl_resume_test.go](../../internal/store/jsonl_resume_test.go) lines 54–70).

Smallest honest change: replace the body of `TestOmpReplayIgnoresStampedModel`.

```go
func TestOmpReplayIgnoresStampedModel(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MNEMO_HOME", root)
	path := readerOmp.pathFor(t, root)
	const modelFmt = `{"type":"model_change","id":"model1","model":"%s","timestamp":"2026-04-01T10:00:00Z"}` + "\n"
	first := readerOmp.line("synthetic omp prefix")
	tail := readerOmp.line("synthetic omp tail")
	writeLines(t, path, fmt.Sprintf(modelFmt, "model-one")+first+tail)
	s := newReaderStore(t, readerOmp, root)
	readerOmp.prepare(t, s, root, path)
	readerOmp.ingest(t, s, path)

	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	writeLines(t, path, fmt.Sprintf(modelFmt, "model-two")+first+tail)
	readerOmp.ingest(t, s, path)

	expectOnce(t, s, "synthetic omp tail")
	var uuid, raw string
	err := s.readDB.QueryRow(`
		SELECT e.uuid, e.raw FROM entries_v e
		JOIN messages_v m ON m.entry_id = e.id
		WHERE m.text LIKE ?`, "%synthetic omp tail%").Scan(&uuid, &raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(uuid, replayUUIDPrefix) {
		t.Fatalf("replay allocated %s", uuid)
	}
	if !strings.Contains(raw, "model-two") {
		t.Fatalf("stored raw has no second stamp: %s", raw)
	}
}
```

Unrun:

```bash
# After the replacement above, this must fail if dropStampedModel is deleted.
GOWORK=off go test -tags sqlite_fts5 -count=1 -run 'TestOmpReplayIgnoresStampedModel|TestReplayIgnoresModelStampedByCodexParser' ./internal/store/
```

## A tail read that starts past the header still carries the header's model and project

Severity: high. Invariant D5 is the case the comment names, and both
tests accept a parser that never looks before the offset.

Files: [internal/store/codex_tail_header_test.go](../../internal/store/codex_tail_header_test.go) lines 17–51;
[internal/store/omp_tail_header_test.go](../../internal/store/omp_tail_header_test.go) lines 12–48.
Product: header recovery runs only when `offset > 0`
([codex.go](../../internal/store/codex.go) lines 322–331,
[omp.go](../../internal/store/omp.go) lines 188–205).

By reading. Each test appends to a file that still contains the header,
then calls `reader*.ingest`. Nothing reads `ingest_state.offset`. An
ingest that always reparses from byte 0 still sees `turn_context` /
`session` / `model_change` in the batch, dedups, and satisfies the
model and count checks. `TestCodexTailBatchKeepsModel` does anchor the
model to the literal `synthetic-model` (line 45) and the count to 41
(line 49). That catches a tail entry stored with an empty model when
the cursor really is past the header. It does not catch the cursor
staying at 0.

`TestOmpTailBatchKeepsHeader` compares the tail project with the first
batch's project and rejects only the literal `"omp"` (lines 46–48).
`extractRepo` of `/work/github.com/acme/webapp` is `acme/webapp`
([store.go](../../internal/store/store.go) lines 7476–7486). A stable
wrong project such as `webapp` passes. The model half of that test is
anchored (`synthetic-model`, line 43).

`tail_timestamp_test.go` already calls `parseCursorFile` and
`parseOmpFile` at a non-zero offset, for the timestamp only.

Smallest honest change, after the first ingest in `TestOmpTailBatchKeepsHeader`
and before the tail is appended:

```go
var off int64
if err := s.readDB.QueryRow(
	`SELECT offset FROM ingest_state WHERE path = ?`, path).Scan(&off); err != nil {
	t.Fatal(err)
}
headerEnd := int64(len(session + model))
if off <= headerEnd {
	t.Fatalf("offset %d has not passed the header (%d)", off, headerEnd)
}
```

After the tail is appended, call the parser at that same offset and
require the literal project. Keep the ingest assertion too.

```go
pf, err := parseOmpFile(path, off)
if err != nil {
	t.Fatal(err)
}
if pf.model != "synthetic-model" || pf.project != "acme/webapp" {
	t.Fatalf("tail parse model=%q project=%q, want synthetic-model and acme/webapp", pf.model, pf.project)
}
```

Same offset assertion in `TestCodexTailBatchKeepsModel`, with
`headerEnd := int64(len(first))` and `parseCodexFile(path, off)`
required to carry `synthetic-model` on the tail entry.

Unrun:

```bash
GOWORK=off go test -tags sqlite_fts5 -count=1 -run 'TestCodexTailBatchKeepsModel|TestOmpTailBatchKeepsHeader' ./internal/store/
```

## Voyage placements follow the response index when the payload is not in input order

Severity: high. A swapped vector is a wrong embedding stored against
the wrong document, and the only test returns vectors already in order.

File: [internal/cluster/voyage_test.go](../../internal/cluster/voyage_test.go) lines 28–36 and 60–61.
Product: [internal/cluster/voyage.go](../../internal/cluster/voyage.go) lines 179–193. The comment
says Voyage may return `data` unordered and the client places by `Index`.

By reading. The handler sets `Index: i` and `Embedding[0] == i+1` in
request order. `vecs[0][0] == 1` and `vecs[1][0] == 2` hold for a client
that ignores `Index` and copies the array in order. An empty embedding
is rejected (voyage.go line 188). A non-empty vector of the wrong
dimension is kept (lines 185–191). HTTP status, the API error object,
a missing index, and a batch larger than the client limit have no test.
`TestPackUnpackRoundTrip` and `TestVoyageRequiresKey` do fail when
their own code is wrong. `TestAnthropicLabeler` checks that the label
string is parsed; it does not check a non-200 response or a refusal.

Smallest honest change: build the fake payload out of order.

```go
data := []item{
	{Embedding: []float32{2, 0.5}, Index: 1},
	{Embedding: []float32{1, 0.5}, Index: 0},
}
```

Leave the assertions at lines 60–61 as they are. Add a second request
whose first embedding is `[]float32{9}` (non-empty, wrong dim) and
require `Embed` to return an error if that is the contract. Today the
product accepts it, so that extra assertion fails until voyage.go
rejects the mismatch. That failure is the finding.

Unrun:

```bash
GOWORK=off go test -tags sqlite_fts5 -count=1 -run 'TestVoyageEmbed' ./internal/cluster/
```

## Omitting `kinds` on `mnemo_search` searches the default corpus set

Severity: high. The test that names this acceptance criterion never
calls the handler. Restoring the old message-only branch leaves it green.

File: [internal/tools/search_unified_test.go](../../internal/tools/search_unified_test.go) lines 143–166
(`TestSearchDefaultsToTheUnifiedSet`) and lines 67–101
(`TestSearchToolDeclaresKinds`).
Product: [internal/tools/tools.go](../../internal/tools/tools.go) lines 536–548 always calls
`unifiedSearch`. An empty `kinds` string becomes a nil slice
([search_unified.go](../../internal/tools/search_unified.go) lines 25–30), and a nil slice
is the default set ([internal/store/search_unified.go](../../internal/store/search_unified.go) lines 455–463).

By reading. Both tool tests read `tool.Description` and
`InputSchema.Required`. The store test
`TestDefaultCorpusSetExcludesNonDefault`
([search_correctness_test.go](../../internal/store/search_correctness_test.go) lines 94–108)
does call `UnifiedSearch(..., nil, ...)` and rejects `plan`, `config`,
`skill`, and `audit`. That locks `resolveCorpora`. It does not lock
`callHandler.search`. The comment on the tool test (lines 134–142)
describes a regression in which unified search ran only when `kinds`
was passed. Putting that branch back satisfies every assertion in the
tool file.

Smallest honest change: drive the handler. A recording fake is enough;
the store oracle can stay.

```go
// callHandler.mem is store.Backend. Embedding the interface promotes
// every method; this test only reaches UnifiedSearchOpts, because the
// empty result skips AttachSegmentExpand.
type recordingSearch struct {
	store.Backend
	kinds []string
}

func (r *recordingSearch) UnifiedSearchOpts(query string, opts store.UnifiedOpts, now time.Time) (*store.UnifiedSearchResult, error) {
	r.kinds = append([]string(nil), opts.Kinds...)
	return &store.UnifiedSearchResult{}, nil
}

func TestSearchHandlerOmitsKinds(t *testing.T) {
	rec := &recordingSearch{}
	h := &callHandler{mem: rec}
	_, isErr, err := h.search(map[string]any{"query": "watcher"})
	if err != nil || isErr {
		t.Fatal(err)
	}
	if len(rec.kinds) != 0 {
		t.Fatalf("omitted kinds reached UnifiedSearchOpts as %v", rec.kinds)
	}
}
```

`len(rec.kinds) == 0` is the handler contract. The store test already
defines what an empty kinds slice searches. Keep the description check
in `TestSearchDefaultsToTheUnifiedSet` so a copy edit cannot stand in
for the call.

## Re-ingest idempotency fails when the count query fails

Severity: medium. A `Scan` error leaves the count at 0. Two failed
counts compare equal, so a broken read or a duplicated session looks
idempotent.

By reading. These closures discard the error:

- [internal/store/grok_test.go](../../internal/store/grok_test.go) lines 383–386
- [internal/store/omp_test.go](../../internal/store/omp_test.go) lines 364–367
- [internal/store/cursor_test.go](../../internal/store/cursor_test.go) lines 215–218
- [internal/store/cursor_store_test.go](../../internal/store/cursor_store_test.go) lines 201–204 (model scan: a failed query leaves `model == ""`, and the test then fails the `"default"` check, so this one still fails closed) and lines 231–233 (phantom Claude count: a failed query leaves 0, and 0 is the passing value)

[codex_test.go](../../internal/store/codex_test.go) lines 276–281 and
`entryCountFor` in [reingest_dedup_test.go](../../internal/store/reingest_dedup_test.go)
already `t.Fatal` on `Scan`. Copy that.

`TestCursorIncrementalIngest`
([cursor_coverage_test.go](../../internal/store/cursor_coverage_test.go) lines 137–140)
also ignores `Scan`, but a 0 there fails `before < 1` and `after <= before`.
The hole in that test is different: growth is `after > before`. The
appended text `cursorIncSecond` is never required to be stored.

Smallest honest change, same package, replace each closure:

```go
entryCount := func() int {
	t.Helper()
	var n int
	if err := s.readDB.QueryRow(
		`SELECT count(*) FROM entries_v WHERE session_id = ?`, grokSessUUID,
	).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
```

Use the session id already in each test. For the phantom count, `t.Fatal`
on `Scan` before comparing with 0. For the incremental ingest, after
the append:

```go
var n int
if err := s.readDB.QueryRow(
	`SELECT count(*) FROM messages_v WHERE text LIKE ?`, "%cursorIncSecond%",
).Scan(&n); err != nil || n != 1 {
	t.Fatalf("appended line count = %d, err = %v", n, err)
}
```

## The required gates execute the live Cursor oracles, or those checks exist as hermetic tests that run

Severity: medium. The two tests that read a real Cursor tree never run
under either required gate, and a missing `agent` binary skips the only
resume-command check.

Files:

- [internal/store/cursor_test.go](../../internal/store/cursor_test.go) lines 294–297, `TestCursorLiveCorpus`, skips when `MNEMO_CURSOR_CORPUS` is empty.
- [internal/store/cursor_store_test.go](../../internal/store/cursor_store_test.go) lines 248–251, `TestCursorLiveChatsCorpus`, skips when `MNEMO_CURSOR_CHATS` is empty.
- [internal/store/cursor_coverage_test.go](../../internal/store/cursor_coverage_test.go) lines 320–322, `TestCursorResumeMatchesAgentHelp`, skips when `agent` is not on `PATH`.

By reading. `make bullseye` (Makefile lines 18–33) and `make test`
(lines 56–57) set only `sqlite_fts5`. `scripts/win-validate.sh` lines
1–9 run the same tag on the pushed commit and set neither variable.
`make e2e` (lines 76–81) sets `MNEMO_E2E` only. Nothing in the Makefile
exports `MNEMO_CURSOR_CORPUS`, `MNEMO_CURSOR_CHATS`, or puts `agent` on
`PATH`.

The skip is conditional, so a developer who exports the variable does
run a real ingest. The gate does not. Hermetic coverage of the live
JSONL shape exists (`TestParseCursorLiveShape` and the cursor store
fixtures). The resume line is the one behaviour with no hermetic stand-in.

Other binaries the required gates never compile, by their build tag:

| Tag | File | What stays out of `make bullseye` and `win-validate` |
|---|---|---|
| `scale` | `internal/e2e/scale_test.go` | Tier 3 snapshot invariants. `make test-scale` is optional, and it skips again unless `MNEMO_TEST_SNAPSHOT` is set. |
| (env) | `internal/e2e/main_test.go` lines 17–21 | `TestMain` calls `os.Exit(0)` when `MNEMO_E2E` is empty, so the daemon-subprocess package contributes no tests to the gate. |
| `system_test` | `describer_golden_test.go`, `embeddings_golden_test.go`, `images_golden_test.go`, `forward_path_test.go` | Image description, embeddings, and the forward path. |
| `ccusage` | `ccusage_oracle_test.go`, `agenttree_live_test.go` | The cost oracle named in the token-cost docs. |
| `audit` | `internal/tools/surface_audit_test.go` | Tool-surface ratchet. |
| `compresslive` | `compress_live_test.go` | Live compression. |
| `scanbench` | `scanbench_test.go` | Scan benchmark. |
| `smoke` | `ocr_smoke_test.go` | OCR smoke, also `darwin`. |

`cursor_watch_darwin_test.go` is compiled by `make bullseye` on darwin
and is absent from the Windows gate because of the filename. That is
one platform, not zero gates.

Smallest honest change for the resume check: assert the command string
against the contract the code already returns, and keep the `agent --help`
comparison behind the skip.

```go
got := (SessionRef{Source: "cursor"}).ResumeCommand()
if !strings.Contains(got, "agent --resume") {
	t.Fatalf("ResumeCommand = %q", got)
}
```

The live corpus tests need a frozen fixture tree checked into
`testdata/` and ingested with `SetCursorRoots` / `SetCursorChatRoots`.
Until that exists, the gate cannot see a Cursor tree.

## A sub-second query budget is the budget the error reports

Severity: medium. The timeout test accepts a message that names a
different budget from the one the test set, and it accepts a cancel
fourteen times later than that budget.

File: [internal/store/query_timeout_test.go](../../internal/store/query_timeout_test.go) lines 15–54.
Product: [internal/store/query_timeout.go](../../internal/store/query_timeout.go) lines 42–48.
`secs := int(budget / time.Second)` and then `if secs < 1 { secs = 1 }`,
so a 200ms override is reported as "the 1-second budget".

By reading. The test requires some error containing `"budget"` or
`"exceeded"`, plus `"narrow the query"`, and `elapsed > 3 * time.Second`
as the only timing bound. `"the 1-second budget — narrow the query"`
satisfies the text checks. A cancel at 2.9s satisfies the timing check.
`TestQueryFastPathUnaffected` (lines 57–65) checks `len(rows) == 1` for
`SELECT 42 AS n` and never reads the cell. The sibling
`TestAdHocQueryPassesBoundParameters` ([store_test.go](../../internal/store/store_test.go) lines 710–716)
does pin a bound parameter, so a completely dead `Query` is caught
elsewhere. The fast-path test itself still passes for any one-row map.

Smallest honest change, inside `TestQueryTimeoutCancelsSlowRead` after
the error is known:

```go
if !strings.Contains(err.Error(), "200ms") {
	t.Fatalf("timeout named the wrong budget: %v", err)
}
if elapsed > time.Second {
	t.Fatalf("query took %v under a 200ms budget", elapsed)
}
```

This assertion fails against current `mapQueryTimeout`, which is the
point: the message rounds the budget up to one second. An honest
product change is `budget.Round(time.Millisecond)` or
`budget.String()` in the format string. That product edit is outside
this audit.

And in `TestQueryFastPathUnaffected`:

```go
if rows[0]["n"] != int64(42) {
	t.Fatalf("n = %#v", rows[0]["n"])
}
```

## `mnemo_query` reports the same cap `Store.Query` enforces

Severity: low. The store oracle is already strict. The tool test would
stay green for a formatter that prints a different count.

File: [internal/tools/query_truncation_test.go](../../internal/tools/query_truncation_test.go) lines 14–32.
Store oracle, which does fail: [store_test.go](../../internal/store/store_test.go)
`TestAdHocQueryCapsResultsAtOneHundred` lines 641–652 (`len(rows) == 100`
and `rows[99]["n"] == int64(100)`).
Formatter: [tools.go](../../internal/tools/tools.go) lines 709–713.

By reading. The tool test uses the real store, requires the substring
`[truncated]`, and requires at least 100 newlines. The formatter's own
line is `returned %d rows; the cap is %d` with `len(rows)` and
`QueryRowCap`. Neither number is read. `TestQueryDescriptionSaysHowToPage`
(lines 46–57) requires the description to contain the characters `100`,
which also matches any other sentence that mentions 100.

Smallest honest change, after the `[truncated]` check:

```go
want := fmt.Sprintf("returned %d rows; the cap is %d", store.QueryRowCap, store.QueryRowCap)
if !strings.Contains(over, want) {
	t.Fatalf("truncation line missing %q\n%s", want, over)
}
```

## A unified-search limit of N returns N hits when more matches exist

Severity: low. Empty results satisfy the assertion. Other tests in the
same file require hits, so a search that always returns nothing fails
those. This test alone does not.

File: [internal/store/search_correctness_test.go](../../internal/store/search_correctness_test.go) lines 122–137.

By reading. Forty messages contain `recurring term in every document`.
The check is `len(res.Hits) > limit`. Zero hits pass for limits 1, 5,
and 25. `TestUnifiedSearchFillsLimitAcrossCorpora` just below is the
test that requires the limit to be filled.

Smallest honest change: add, inside the loop,

```go
if len(res.Hits) != limit {
	t.Errorf("limit %d returned %d hits", limit, len(res.Hits))
}
```

## Summariser auto-detect tests cannot see host binaries

Severity: medium. Two tests pass or fail according to whether
`/opt/homebrew/bin/grok` or `/usr/local/bin/{grok,claude}` exists, and
deleting the absolute-candidate branch leaves both green on a machine
where those paths are absent.

File: [internal/store/summariser_provider_test.go](../../internal/store/summariser_provider_test.go) lines 28–39
(`isolateProviderEnv`), 65–83.
Product: [summariser_provider.go](../../internal/store/summariser_provider.go) lines 82–103
(`LookPath` first, then `os.Stat` of candidates) and lines 106–124
(candidates include `/opt/homebrew/bin/grok`, `/usr/local/bin/grok`,
and the same two for `claude`).

By reading. The comment says known-install candidates cannot see host
binaries. `HOME` is the temp dir, so the home-relative candidates are
isolated. `PATH` is the temp dir, so `LookPath` is isolated.
`/opt/homebrew` and `/usr/local` are not. On a machine with
`/opt/homebrew/bin/grok`, `TestResolveSummariserProviderAutoFallsBackToClaude`
resolves grok and fails while the product is behaving as written, and
`TestResolveSummariserProviderNeitherBinary` reports `auto:grok` instead
of `auto:none`. On a machine without those paths, both pass even if
`grokBinCandidates` returns only the home paths.

`TestResolveSummariserProviderExplicit` does not use the filesystem and
is fine. The fakes are the bytes `"fake"` and are never executed, which
matches a resolver that only stats.

Smallest honest change: make the candidate list a variable the test
replaces.

```go
// production
var grokInstallDirs = grokBinCandidates

// test, in isolateProviderEnv
orig := grokInstallDirs
t.Cleanup(func() { grokInstallDirs = orig })
grokInstallDirs = func() []string {
	return []string{filepath.Join(dir, "Library", "Application Support", "grok")}
}
```

Wire `providerBinaryAvailable` through that variable (and the claude
twin). `TestResolveSummariserProviderNeitherBinary` then fails if the
resolver stats a path outside the list. Add one test that points the
variable at a temp dir containing a `grok` file and expects `auto:grok`
with `PATH` empty of `grok`, so the candidate branch is what passed.

## A fusion score depends on rank alone

Severity: low. The first loop of the test compares the function with
itself. The loops under it can fail.

File: [internal/store/fusion_test.go](../../internal/store/fusion_test.go) lines 31–37.
Lines 39–48 compare different ranks and can fail.

By reading. `a, b := rrfScore(rank), rrfScore(rank)` then `a != b`.
Equal inputs to a pure function cannot differ.

Smallest honest change: score the same rank through two call sites that
would diverge if a corpus id were added to the formula. If `rrfScore`
takes only the rank, the property is already pinned by the decreasing
loop. Delete lines 32–37 rather than keep a comparison of a value with
itself.

## Stem backfill resume counts distinct rows

Severity: low. The completion check counts MATCH hits. Six copies of
one row satisfy `n == 6`, and the per-id loop discards every id.

File: [internal/store/stem_test.go](../../internal/store/stem_test.go) lines 182–187.
Lines 167–168 do require a partial index (`0 < n < 6`) after the pause,
which is a real check. The resume half is the weak one.

Smallest honest change: delete the empty loop and require each id.

```go
for _, id := range ids {
	var n int
	if err := s.readDB.QueryRow(
		`SELECT count(*) FROM messages_fts_stem WHERE rowid = ? AND messages_fts_stem MATCH ?`,
		id, "zqxresume",
	).Scan(&n); err != nil || n != 1 {
		t.Fatalf("row %d stem hits = %d, err = %v", id, n, err)
	}
}
```

Confirm the FTS column name against `messages_fts_stem` before pasting.
The MATCH form used by `ftsCount` in this file is the one to copy if
the rowid predicate is not how that table is queried.

## `make bullseye` fails when the tree it just built is dirty

Severity: low. The recipe prints a warning and exits 0. This is
explicit in the echo at Makefile lines 44–45, so it is a declared
choice. Recorded because a gate input the recipe itself produces
(the binaries and test caches it writes) cannot fail the gate.

File: [Makefile](../../Makefile) lines 34–48.

By reading. `git status --porcelain` excluding `bullseye.yaml` selects
the branch. The dirty branch prints the warning and does not `exit 1`.
`gofmt`, `go vet`, `go build`, and `go test` above it can fail.

No paste. Changing it to `exit 1` is a product decision the Makefile
has already considered (`warning-only`).

## The Windows gate fails unless the checkout is the commit it was asked to test

Severity: medium. A failed `git checkout` leaves the previous tree in
place. `go test` of that tree can still print `go_test_exit=0`, and
the driver treats that line as PASS.

Files: [scripts/win-validate.ps1](../../scripts/win-validate.ps1) lines
12 and 20–22, and [scripts/win-validate.sh](../../scripts/win-validate.sh)
lines 36–43.

By reading. `$ErrorActionPreference = "Continue"`, and neither
`git fetch` nor `git checkout -f $Sha` is checked. The script prints
`mnemo_head=` and then runs `go test`. The shell driver exits 0 when
the captured output contains `go_test_exit=0`. It does not compare
`mnemo_head` with the SHA it passed. The same gap is on the sqldeep
checkout at lines 28–29: a failed pin still builds whatever tree is
already there, and only the compiler's own exit code is checked.

```powershell
git checkout --quiet -f $Sha
if ($LASTEXITCODE -ne 0) { "win_validate_fail=mnemo_checkout" | Write-Host; exit 15 }
$head = (git rev-parse HEAD).Trim()
if ($head -ne $Sha) { "win_validate_fail=mnemo_head_$head" | Write-Host; exit 16 }
```

The driver should refuse a pass whose `mnemo_head=` is not the short
form of `$sha`.

## Disabling the summariser stops the summariser workers

Severity: medium. The test named for that outcome compares a config
field with the value the test just stored. A registry that starts the
compactor anyway stays green.

File: [internal/registry/summariser_off_test.go](../../internal/registry/summariser_off_test.go) lines 21–44.
Product: the branch that skips the workers is in `startWorkers`
([registry.go](../../internal/registry/registry.go) lines 704–712). `NewRegistry`
([registry.go](../../internal/registry/registry.go) line 142) stores `cfg` and the
workdir and does not start workers. The test never calls `startWorkers`.

By reading. `cfg.Summariser.Disabled = tc.disabled` then
`got := r.cfg.Summariser.Disabled` must equal `tc.wantOff`, which is
the same bool. The workdir check (lines 40–42) only proves the fixture
is non-empty. The second test in the file
(`TestSummariserDisabledIsReportedAsDeliberate`, lines 50–68) does
call `BuildDiagRegistry` and can fail. Its detail check rejects only
`""` and `"compactor not started yet"`. The healthy string the code
returns is `"compaction disabled by config (summariser.disabled)"`
([diagchecks.go](../../internal/registry/diagchecks.go) line 308). Any other non-empty
detail passes.

Smallest honest change for the diagnostic test:

```go
const want = "compaction disabled by config (summariser.disabled)"
if res.Detail != want {
    t.Fatalf("detail = %q, want %q", res.Detail, want)
}
```

For the worker test, the decision at registry.go:704 has to be what
the assertion calls. Extract it and use it from `startWorkers`:

```go
func summariserWorkersEnabled(disabled bool, workDir string) bool {
    return !disabled && workDir != ""
}
```

```go
if summariserWorkersEnabled(tc.disabled, r.summariserWorkDir) != !tc.wantOff {
    t.Fatalf("workers enabled = %v, want off=%v", !tc.wantOff, tc.wantOff)
}
```

`startWorkers` then uses `summariserWorkersEnabled` in place of the
inline `if`. A test that only reads `r.cfg` does not lock that call.

## The Darwin watcher test passes when the allowed file never arrives

`TestWatcherFiltersGrokSidecar` writes `events.jsonl` (denied) and
`updates.jsonl` (allowed). On darwin, seeing neither is a log line.
The required gate is `make bullseye` on macOS, so that is the path
that runs.

Severity: low. The deny arm still fails if `events.jsonl` is
delivered, and `TestInterestTranscriptAllowDeny` locks the predicate.
What this test does not lock is that the live watcher delivers the
allowed file. A loop that drops every event passes here.

File: [internal/store/fswatch/watch_test.go](../../internal/store/fswatch/watch_test.go)
lines 105–112.

Smallest honest change: fail on darwin the same way the fsnotify
arm already fails.

```go
	if sawBad {
		t.Fatal("events.jsonl should be filtered")
	}
	if !sawGood {
		t.Fatalf("updates.jsonl never arrived, backend=%s", w.Backend())
	}
```

## A silent watcher turns the symlink end-to-end check into a skip

`TestSymlinkedParentWatchSharesTheWalkCursor` is the live-watcher
half of ingest invariant D3. If no event arrives in 20 seconds, the
test skips. The other three tests in the file assert counts and
cannot skip.

Severity: medium. The skip is the failure mode the test exists to
catch. On a volume where the watcher stays quiet, `make bullseye`
stays green.

File: [internal/store/symlink_roots_test.go](../../internal/store/symlink_roots_test.go)
lines 141–143.

Smallest honest change:

```go
	if countText(t, s, "appended after watch") == 0 {
		t.Fatal("watcher did not index the append within 20s")
	}
```

## The nearest-id span case uses ids that are already in the window

`validateSpans` snaps a cited id to the nearest real message when
the window has gaps (`snap` in
[internal/compact/compact.go](../../internal/compact/compact.go)
lines 477–494). The case named for that uses window ids
`10, 11, 12, 13, 14, 15` and a span `12..13`, which are already
present. Deleting the distance loop still passes this case. The
clamp case only hits the `<= lo` and `>= hi` arms.

Severity: low. Overlap, order, and clamp are asserted. The gap
path is not.

File: [internal/compact/segments_test.go](../../internal/compact/segments_test.go)
lines 65–68.

Smallest honest change, as its own test so the shared id list stays
contiguous for the other cases. Ties keep the earlier id.

```go
func TestValidateSpansSnapsAcrossAGap(t *testing.T) {
	got := validateSpans([]Span{{From: 11, To: 13, Label: "gap"}}, []int64{10, 12, 14})
	if len(got) != 1 || got[0].From != 10 || got[0].To != 12 {
		t.Fatalf("got %+v, want 10..12", got)
	}
}
```

## Notes that are already honest

These were easy to misread. They are not findings.

- `TestIngestBeforeCodecReadyStillSetsUuidM` says in the comment
  ([reingest_dedup_test.go](../../internal/store/reingest_dedup_test.go) lines 92–101) that it
  passes either way for the dedup statement choice, and names
  `TestReingestAfterPackingDoesNotDuplicate` as the test with teeth.
  The packing test checks a count and fails when `packed == 0`.
- `TestAdHocQueryCapsResultsAtOneHundred` pins 100 rows and the last
  value. The cap is tested at the store.
- `TestQueryRejectsAttach` exists at store_test.go line 730 and checks
  that a victim database's secret does not come back.
- `TestAdHocQueryDropsPartialResultsOnIterationError` (store_test.go
  lines 719–727) requires a malformed `json()` step to fail the query
  and return a nil slice. That is `rows.Err()`, not the `rows.Scan`
  `continue` at store.go lines 7318–7320.
- `TestQuery` write cases reject DELETE, DROP, INSERT, UPDATE, and
  `PRAGMA query_only=0` followed by a write, then re-count the rows.
  They check a non-nil error. The surviving row count is what makes a
  swallowed write fail the test.
- Search filter tests in `search_filter_test.go` plant 60 better-matching
  rows of the wrong session type or repo and require the one right row
  under a small limit.
- `TestE2ERankingRecoversKnownRelevance` uses a fixture the test seeds
  and checks head-versus-tail means. The thresholds live in the test.
  The ranker does not write the fixture.
- `TestOneBadCorpusDoesNotFailTheSearch` skips only when `DROP TABLE
  docs_fts` fails. When the drop works, the degraded-corpus assertions run.

## Ranked untested paths

Silent failure first.

1. `Store.Query` drops a row whose `rows.Scan` fails and keeps going
   ([store.go](../../internal/store/store.go) lines 7318–7320). `rows.Columns()`'s error is
   discarded on line 7300. A conversion failure returns a short result
   with a nil error. `TestAdHocQueryDropsPartialResultsOnIterationError`
   covers `rows.Err()` only. High: `mnemo_query` would present the
   short page as complete.
2. Grok and Cursor replay when the sidecar model changes. `dropStampedModel`
   covers `grok` and `cursor` (jsonl_lines.go lines 721–722). The only
   test that changes a stamped model is the Codex one. Grok's model
   comes from `summary.json` / signals ([grok.go](../../internal/store/grok.go) lines 179–230),
   and `parseGrokFile` has no `offset > 0` header recovery. A sidecar
   rewrite followed by a rotation can mint `mnemo-replay:` rows with
   nothing in the suite reading them. High, same failure as the Omp
   finding, for the two sources the Omp test does not stand in for.
3. Voyage: non-200 status, API error object, missing index, empty
   vector, batch above the client limit, non-empty wrong dimension
   (accepted at voyage.go lines 185–191). Wrong-dimension is the one
   the code has decided to allow and no test records. Medium.
4. Codex `exec_command` array form of `cmd`. A comment in `codex_test.go`
   says the fixture covers it. The fixture's `cmd` is a string. A
   parser that only accepts a string stays green. Medium.
5. `TestCursorResumeMatchesAgentHelp` is the only check that
   `SessionRef{Source:"cursor"}.ResumeCommand()` matches `agent --help`,
   and the gate skips it. Medium, also listed above.
6. Omp phantom-session SQL at omp_test.go lines 354–356 is
   `session_id LIKE '%recent-sessions%' OR source = 'claude' AND cwd = ?`.
   `AND` binds tighter, so an `omp` row whose id does not contain
   `recent-sessions` is invisible to the assertion. `TestIsOmpSession`
   covers the path filter. Low.
7. `TestStemBackfillThroughput` logs a rate and fails only when the
   rate or the disk delta is `<= 0`, or compressed rows are below
   `n/3`. It inserts 800 rows inside the default `sqlite_fts5` binary.
   It is a smoke log, not a budget. Low.

## Coverage

Read in full, this audit: `codex_test.go`, `codex_tail_header_test.go`,
`stale_decision_test.go` (its `parseCodexFile(path, d.offset)` call is
at line 176, and the test requires `d.offset == 0` at line 167, so it
does not exercise header recovery), `stale_restart_test.go`,
`sibling_cursor_test.go`, `transcript_exclusions_test.go`,
`exclusions_test.go`, `stem_unindexed_test.go`,
`internal/registry/summariser_off_test.go`,
`grok_test.go`, `omp_test.go`, `omp_tail_header_test.go`,
`omp_replay_model_test.go`, `jsonl_resume_test.go`,
`tail_timestamp_test.go`, `ingest_batch_test.go`, `watch_ingest_test.go`,
`reingest_dedup_test.go`, `cursor_test.go`, `cursor_timestamp_test.go`,
`cursor_watch_darwin_test.go`, `cursor_coverage_test.go`,
`cursor_store_test.go`, `query_timeout_test.go`, `query_timeout.go`,
`query_truncation_test.go`, `search_correctness_test.go`,
`search_filter_test.go`, `search_merge_test.go`, `search_unified_test.go`
(store, through `seedCorpora`), `fusion_test.go`, `stem_test.go`,
`summariser_provider_test.go`, `summariser_provider.go`,
`summariser_config_test.go`, `voyage_test.go`, `voyage.go` (embed path),
`tools/search_unified_test.go`, `tools/search_unified.go`,
the `search` and `query` handlers in `tools.go`, `Makefile`,
`scripts/win-validate.sh`, `internal/e2e/main_test.go` (the skip),
`internal/e2e/scale_test.go` (the header and skip),
`tooloutputs_test.go`, `startup_scan_test.go`,
`tool_input_test.go`, `tool_result_test.go`, `rescan_test.go`,
`insert_shape_test.go`, `dedupe_test.go`,
`internal/compact/claudia_restriction_test.go`,
`scripts/win-validate.ps1`,
`internal/store/fswatch/filter_test.go`, `poll_test.go`,
`fd_bound_test.go`, `rescan_darwin_test.go`,
`structural_darwin_test.go`, and `watch_test.go`. The first five of those assert the
normalised field, the tool-result body and error flag, the rescan
nomination set, the 0.96 insert-shape probe, and the dedupe counts.
They are not cannot-fail findings. `claudia_restriction_test.go`
checks the Grok default and that the Claude caller sets
`DisallowTools`.

`tooloutputs_test.go` checks source, byte length, the sentinel past
the preview, session filters, the backfill counts, the path guard, and
the 4 MiB cap. `startup_scan_test.go` checks open and read counts,
`expectOnce`, and the persisted offset.
`TestCheapCheckMissesRestoredMtime` locks a known blind spot (a
same-size, same-mtime rewrite is not indexed) and fails if the file
is opened. Neither file is a cannot-fail finding.

Read in part: `store_test.go` (the query, session-read, cap, attach,
and metadata-backfill tests from about line 520 through `TestQueryRejectsAttach`;
the rest of the 3000-line file was not read), `search_e2e_test.go`
(ranking oracles; the seed helpers at the top), `ftsquery.go` (first
80 lines), `codex.go` (header recovery), `omp.go` (project, header,
uuid, enrich), `grok.go` (`parseGrokFile` opening), `jsonl_lines.go`
(replay key), `store.go` (`writeParsedFile` replay, `Query`,
`extractRepo`).

Not reached, so absent from the findings above: the rest of
`store_test.go` outside the query window, and the bodies of the
build-tagged files in the gate table. `internal/compact/compact_test.go`,
`watcher_test.go`, `segments_test.go`, and
`segments_integration_test.go` were read in full. They assert the
payload, the window cursor, the idle gate, and the real-store span
rows. The nearest-id case is the finding above. `runUntil` returns
when its deadline passes, and the caller then fails on the count.
`symlink_roots_test.go` was read in full; three tests assert
counts, and the live-watcher test is the skip finding above.
The fswatch tests were
read in full. `poll_test.go` and `fd_bound_test.go` assert real
candidates, and the FD oracle fails when the delta grows with the
corpus. `TestFDBoundOracle` skips only when `OpenFDCount` is
unavailable. `filter_test.go` compares `Interest` with a fixed
want. `rescan_darwin_test.go` fails unless `MustScanSubDirs`
arrives as `OpRescan`. `structural_darwin_test.go` fails if the
Darwin backend imports fsnotify. `watch_test.go`'s sidecar test
is the finding above; its create/append test fails when neither
event arrives.
The docs audit is a separate report.
