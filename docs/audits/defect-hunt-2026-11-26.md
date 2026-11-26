# Defect hunt — mnemo (2026-11-26)

Read-only hunt on `filler/defect-hunt-2026-11-26` at `adcb6ed` (local
`master`). The brief's report path is this filename. Product code and
the existing tests were not changed. Reproductions used temporary
directories and `MNEMO_HOME` pointed at a scratch directory. The
installed daemon, port 19419, and `~/.mnemo` were not opened.
`TestCursorWALUpdateReachesIndexViaWatcher` was not run.

Evidence is Pueue task 1940 (`defect-hunt`, one slot,
`GOWORK=off GOMAXPROCS=2 go test -tags sqlite_fts5 -p 2 -count=1 -timeout 20m -v -run TestHunt ./internal/upgrade/ ./internal/backup/ ./internal/store/`).
The run failed. Each failure line is quoted under the defect it proves.
The tests were deleted after the run; this file is the only change on
the branch.

The 2026-11-20 hunt's six defects, and 🎯T223 / 🎯T224, were not
re-opened. `TestHuntVacuumIntoSeesUncheckpointedCommit` passed: a
`VACUUM INTO` of a WAL database with `wal_autocheckpoint=0` and the
writer connection still open contained the committed row.

## Confirmed defects

### 1. A compression backfill never writes a row from bytes it did not re-read in the write transaction

**Severity:** High. The packer and the file watcher run in the same
daemon. A Grok usage snapshot or a Cursor tool-result projection is a
mutable slot (`refresh: true` in `grok.go` and `cursor_store.go`).
While that row is still plain — the historical backlog the auto
packer exists to clear — a refresh that lands during the encode window
is replaced by the old text. Search keeps the new terms. Reading the
message returns the old text, and the new text is not searchable.

**Mechanism:** `CompressBackfill` selects `z IS NULL` rows, zstd-encodes
them outside the write transaction, then updates by id only. The
comment at `compress.go:1131` says the transaction contains only the
updates, so a foreground write can land in between. The update sets
the plain column back to the sentinel and `text_z` to the frame of the
bytes from the select. It does not require `text_z IS NULL` and it
does not compare the current text. `refreshSidecarMessage` has already
rewritten the row and rebuilt `messages_fts` (insert-only triggers, so
the refresh deletes and reinserts the FTS row itself). The packer does
not touch FTS. The same format string builds the update for
`docs.content`, `entries.raw`, and `tool_outputs.text`. The run below
demonstrates `messages.text`. `entries.raw` has the same window via
`refreshSidecarEntry`; that variant was not run separately.

**Where:** `internal/store/compress.go:1088` (the update) and
`:1151` (encode) through `:1217` (commit). The refresh is
`internal/store/store.go:4420`.

**Smallest fix:** In the write transaction, update only when the plain
column is still the bytes that were encoded (`AND text_z IS NULL AND
text = ?`, and the entries equivalent on `raw`). Leave a row that
changed for the next pass.

**Reproduction:**

```go
func TestHuntCompressBackfillDropsRefresh(t *testing.T) {
	isolateConfig(t)
	s := newTestStore(t, t.TempDir())
	if !s.CompressionReady() {
		t.Fatal("compression codec not ready")
	}
	if _, err := s.writeDB.Exec(`DELETE FROM compression_gc WHERE family = ?`, FamilyMessagesText); err != nil {
		t.Fatal(err)
	}
	oldText := strings.Repeat("OLDTOKEN ", 80)
	newText := strings.Repeat("NEWTOKEN ", 80)
	raw := `{"uuid":"hunt-compress-1","type":"user","timestamp":"2026-04-01T10:00:00Z","message":{"role":"user","content":"seed"}}`
	ws, err := s.newWriterState()
	if err != nil {
		t.Fatal(err)
	}
	res, err := ws.insertEntry("sess-hunt", "proj", "user", "2026-04-01T10:00:00Z", raw)
	if err != nil {
		t.Fatal(err)
	}
	entryID, err := res.LastInsertId()
	if err != nil || entryID == 0 {
		t.Fatalf("entry id %d: %v", entryID, err)
	}
	if err := s.commitIngest(ws); err != nil {
		t.Fatal(err)
	}
	tx, err := s.writeDB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ins, err := tx.Prepare(messageInsertLegacySQL)
	if err != nil {
		t.Fatal(err)
	}
	msgRes, err := ins.Exec(entryID, "sess-hunt", "proj", "user", oldText, "2026-04-01T10:00:00Z", "user", 0,
		"tool_result", "Bash", "tu-hunt", nil, 0)
	ins.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	msgID, _ := msgRes.LastInsertId()
	hold, err := s.newWriterState()
	if err != nil {
		t.Fatal(err)
	}
	baseWait := s.writeDB.Stats().WaitCount
	outCh := make(chan struct{ res BackfillResult; err error }, 1)
	go func() {
		r, e := s.CompressBackfill(context.Background(), FamilyMessagesText)
		outCh <- struct{ res BackfillResult; err error }{r, e}
	}()
	deadline := time.Now().Add(20 * time.Second)
	for s.writeDB.Stats().WaitCount == baseWait {
		select {
		case out := <-outCh:
			t.Fatalf("backfill finished without waiting: %+v %v", out.res, out.err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("backfill never blocked on the writer")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := hold.refreshSidecarMessage(entryID, parsedMessage{
		text: newText, contentType: "tool_result", toolName: "Bash", toolUseID: "tu-hunt",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.commitIngest(hold); err != nil {
		t.Fatal(err)
	}
	out := <-outCh
	if out.err != nil {
		t.Fatal(out.err)
	}
	var body string
	if err := s.readDB.QueryRow(`SELECT mnemo_text(text, text_z) FROM messages WHERE id = ?`, msgID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	var newHits, oldHits int
	if err := s.readDB.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'NEWTOKEN'`).Scan(&newHits); err != nil {
		t.Fatal(err)
	}
	if err := s.readDB.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'OLDTOKEN'`).Scan(&oldHits); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "NEWTOKEN") || strings.Contains(body, "OLDTOKEN") || newHits != 1 || oldHits != 0 {
		t.Fatalf("refreshed message body is %q; backfill result %+v; fts NEWTOKEN=%d OLDTOKEN=%d", body, out.res, newHits, oldHits)
	}
}
```

Observed: `refreshed message body is "OLDTOKEN OLDTOKEN ..."; backfill result {Family:messages.text Rows:1 Compressed:1 Saved:688 Skipped:0 Done:true}; fts NEWTOKEN=1 OLDTOKEN=0`.

The writer connection is `SetMaxOpenConns(1)`. `WaitCount` increments when `BeginTx` starts waiting (`database/sql` increments it before the wait), which is after the select and the encode. The refresh then committed on that connection, and the packer wrote the frame of `OLDTOKEN`.

### 2. Decompress never removes a database that was already at the destination

**Severity:** High. `backup.Decompress` is the restore path in
`docs/design/backup-compression.md`. It truncates `destPath` before it
knows the archive can be read. A corrupt archive, or a reader error
halfway through, deletes the file that was there. Restoring onto
`mnemo.db` to replace a bad copy can leave no database at all.

**Mechanism:** `os.Create` truncates an existing file. The decoder
then streams into that handle. On any error the function closes the
handle and `os.Remove`s `destPath`. There is no temporary file and no
rename.

**Where:** `internal/backup/backup.go:350`.

**Smallest fix:** Decode into `destPath + ".tmp"` on the same
directory, fsync, and `os.Rename` onto `destPath` only after the byte
count checks out. On failure, remove the temporary file.

**Reproduction:**

```go
func TestHuntDecompressFailureDeletesExistingDatabase(t *testing.T) {
	dir := t.TempDir()
	live := huntSQLite(t, dir, "mnemo.db", "LIVEDB")
	bad := filepath.Join(dir, "bad.db.zst")
	if err := os.WriteFile(bad, []byte("this is not zstd"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Decompress(bad, live); err == nil {
		t.Fatal("expected decompress of a corrupt archive to fail")
	}
	if _, err := os.Stat(live); err != nil {
		t.Fatalf("failed Decompress removed the database that was already at destPath: %v", err)
	}
}
```

`huntSQLite` creates a one-row SQLite file whose `t.val` is the marker.
Observed: `failed Decompress removed the database that was already at destPath`.

### 3. A backup attempt never replaces or deletes a snapshot already stored at its destination path

**Severity:** High. The nightly path and `backup_now` go through
`CreateAndRetain`, which calls `uniqueDest` so two snapshots in the
same second do not share a name. The pre-migration snapshot does not.
It is the copy taken before a schema change, and a failed backup does
not stop the migration (`store.go:1469`). A second attempt that reuses
the name destroys the first. If verification of the new bytes fails,
neither file remains.

**Mechanism:** `compressFile` writes `destPath.tmp` and `os.Rename`s it
onto `destPath` before `verifyCompressed`. Rename replaces an existing
file. `backupWith` then removes `destPath` when verification fails.
`uniqueDest` (`worker.go:684`) documents this overwrite and avoids it
for `CreateAndRetain`. `upgradeSchemaWithGate` builds the path with
`backup.Filename(backup.TagPreMigration, time.Now())` and passes it to
`preMigrationBackup`, which is `BackupWith`.

**Where:** `internal/backup/backup.go:319` (rename) and `:234` (remove
after a failed verify). The caller that skips `uniqueDest` is
`internal/store/store.go:1453`.

**Smallest fix:** Verify the temporary file, then rename. Point the
pre-migration caller at `CreateAndRetain` (or `uniqueDest`) so a
same-second retry does not pick a path that already holds a snapshot.

**Reproduction:**

```go
func TestHuntSamePathBackupReplacesThenVerifyFailureDeletes(t *testing.T) {
	dir := t.TempDir()
	first := huntSQLite(t, dir, "first.db", "KEEPME")
	second := huntSQLite(t, dir, "second.db", "OTHER")
	dest := filepath.Join(dir, Filename(TagPreMigration, time.Unix(1_700_000_000, 0).UTC()))
	if _, err := BackupWith(first, dest, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := BackupWith(second, dest, nil); err != nil {
		t.Fatal(err)
	}
	if got := huntMarker(t, dest); got != "KEEPME" {
		t.Fatalf("second backup onto the same path left marker %q; the first snapshot is gone", got)
	}
}

func TestHuntVerifyFailureDeletesPreviousSnapshot(t *testing.T) {
	dir := t.TempDir()
	src := huntSQLite(t, dir, "src.db", "KEEPME")
	dest := filepath.Join(dir, Filename(TagPreMigration, time.Unix(1_700_000_010, 0).UTC()))
	if _, err := BackupWith(src, dest, nil); err != nil {
		t.Fatal(err)
	}
	orig := compressFileFn
	t.Cleanup(func() { compressFileFn = orig })
	compressFileFn = func(srcPath, destPath string) (int64, error) {
		tmp := destPath + ".tmp"
		if err := os.WriteFile(tmp, []byte("not-a-zstd-frame"), 0o644); err != nil {
			return 0, err
		}
		return 16, os.Rename(tmp, destPath)
	}
	if _, err := BackupWith(src, dest, nil); err == nil {
		t.Fatal("corrupt compress should fail verification")
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("failed verify destroyed the snapshot already at dest: %v", err)
	}
}
```

Observed: `second backup onto the same path left marker "OTHER"; the first snapshot is gone`. Then `failed verify destroyed the snapshot already at dest: stat .../mnemo-pre-migration-20231114T221330Z.db.zst: no such file or directory`.

The second test uses the `compressFileFn` seam to return a bad frame after the rename. Production `compressFile` does the same rename before verification; the seam only supplies bytes that fail the check.

### 4. A tool-output sidecar that appears after the preview was indexed is still stored

**Severity:** Medium. The preview in `messages` stays searchable. The
body past that preview does not. Claude stores large tool results in a
sidecar and a `<persisted-output>` preview in the transcript. If the
JSONL line is ingested while the sidecar is missing — the watcher
fires on the JSONL first, or the file is not on disk yet — the stored
body is the short `toolUseResult` leaves, or `source = 'none'`. Later
backfill passes do not look at that message again.

**Mechanism:** `insertToolOutput` is `INSERT OR IGNORE` on
`UNIQUE(message_id)`. `ToolOutputBackfill` selects previews that have
no `tool_outputs` row (`NOT EXISTS`). The schema comment on
`tool_outputs` says a `source = 'none'` row exists so the backfill
does not re-examine the preview. That rule also freezes a
`tool_use_result` fallback that was taken because the sidecar open
failed. `writeParsedFile` logs and ignores an insert error
(`store.go:4805`); that path leaves no row, so backfill can retry it.
The permanent miss is the successful insert of the fallback.

**Where:** `internal/store/tooloutputs.go:246` and `:287`. The candidate
query is `toolOutputCandidatesSQL`.

**Smallest fix:** When the sidecar reads successfully, `INSERT ... ON
CONFLICT(message_id) DO UPDATE` if the existing source is not
`sidecar`. Keep `source = 'none'` as a negative cache only until the
path's file exists.

**Reproduction:**

```go
func TestHuntSidecarArrivingLaterIsNeverIndexed(t *testing.T) {
	isolateConfig(t)
	projectDir := t.TempDir()
	dir := sidecarDir(t)
	body := bigBody("zqxlatehuntneedle")
	missing := filepath.Join(dir, "tu-late.txt")
	nonePath := filepath.Join(dir, "tu-none.txt")
	s := newTestStore(t, projectDir)
	p := writeJSONL(t, projectDir, "proj", "sess-late", []map[string]any{
		msg("user", "run it", "2026-04-01T10:00:00Z"),
		toolUseMsg("2026-04-01T10:00:01Z", "Bash", "tu-late", map[string]any{"command": "make"}),
		previewEntry("2026-04-01T10:00:02Z", "tu-late", previewFor(missing, body),
			map[string]any{"stdout": "only the short leaf", "persistedOutputPath": missing}),
		toolUseMsg("2026-04-01T10:00:03Z", "Bash", "tu-none", map[string]any{"command": "true"}),
		previewEntry("2026-04-01T10:00:04Z", "tu-none", previewFor(nonePath, body),
			map[string]any{"persistedOutputPath": nonePath}),
	})
	if err := s.ingestFile(p); err != nil {
		t.Fatal(err)
	}
	writeSidecar(t, dir, "tu-late.txt", body)
	writeSidecar(t, dir, "tu-none.txt", body)
	if _, err := s.ToolOutputBackfill(context.Background()); err != nil {
		t.Fatal(err)
	}
	lateSrc, lateLen, _ := toolOutputRow(t, s, "tu-late")
	noneSrc, noneLen, _ := toolOutputRow(t, s, "tu-none")
	hits := toolOutputHits(t, s, "zqxlatehuntneedle", UnifiedOpts{})
	if lateSrc != ToolOutputSourceSidecar || noneSrc != ToolOutputSourceSidecar || len(hits) != 2 {
		t.Fatalf("sidecar still not stored after it appeared: late=%s/%d none=%s/%d hits=%d",
			lateSrc, lateLen, noneSrc, noneLen, len(hits))
	}
}
```

Observed: `sidecar still not stored after it appeared: late=tool_use_result/19 none=none/0 hits=0`. The needle sits past the 2 KB preview, so a hit can only come from the sidecar body.

### 5. A process that still has background workers running never keeps them after another process steals its lease

**Severity:** Medium. The lease is a 2s heartbeat file, not `flock`.
A holder whose heartbeat goroutine does not run for one TTL is treated
as dead. The other process's one-second retry acquires the lease and
starts `Watch` and `IngestAll`. The first process notices on its next
heartbeat and clears `held`, and does not stop the workers it already
started. This hunt did not open two `Store`s on one file, so it does
not claim torn pages or duplicate transcript rows. Claude entry insert
is `INSERT OR IGNORE` on `(session_id, uuid)`. The hole that is proven
is the control plane: two daemons can both believe they should be the
background writer. `hours_agent_minutes` adds with `n = n + excluded.n`
(`hours.go:408`); two processes applying one batch would double those
counts. That second step was not run.

**Mechanism:** `TryAcquire` steals when `now.Sub(heartbeat) >= TTL`.
`Heartbeat` sets `held = false` when the file's holder id is no longer
ours, and leaves `runningBG` as it was. `RunHeartbeatLoop` only calls
`Heartbeat`. `startWorkers` checks `Held()` once, at start, and then
sets `RunningBackground(true)`. Nothing in the heartbeat path calls
back into the registry. `main.go:996` starts workers on the process
that acquires.

**Where:** `internal/upgrade/lease.go:149` and `:202`.
`internal/registry/registry.go:550`. `main.go:996`.

**Smallest fix:** When `Heartbeat` finds another holder, cancel the
context that `Watch` and `IngestAll` are using, and clear
`runningBG`. Do not start the new process's workers until that is
observable, or hold a real file lock around the workers.

**Reproduction:**

```go
func TestHuntLiveHolderKeepsWorkersAfterLeaseTheft(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "background.lease")
	var clock time.Time
	now := func() time.Time { return clock }
	clock = time.Unix(1_700_000_000, 0)
	a, err := NewLease(&LeaseArgs{Path: path, HolderID: "holder-a", TTL: time.Second, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewLease(&LeaseArgs{Path: path, HolderID: "holder-b", TTL: time.Second, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := a.TryAcquire(); err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	a.SetRunningBackground(true)
	clock = clock.Add(2 * time.Second)
	if ok, err := b.TryAcquire(); err != nil || !ok {
		t.Fatalf("steal: ok=%v err=%v", ok, err)
	}
	if err := a.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if a.Held() || a.RunningBackground() || !b.Held() {
		t.Fatalf("after theft held=%v runningBG=%v thiefHeld=%v; the live holder must have stopped its workers",
			a.Held(), a.RunningBackground(), b.Held())
	}
}
```

`TestLeaseExclusiveHoldAndHandoff` clears `RunningBackground` on the
old holder before the clock jump, which is the crash it is simulating.
The test above does not. Observed: `after theft held=false runningBG=true thiefHeld=true`.

### 6. Staging retention never deletes a newer snapshot of the same tag

**Severity:** Medium. Staging keeps one snapshot per tag while
`backup.dir` is away, and that file is the only copy not on the
database's volume. `RetainPlaced` removes every other staged file of
the tag, not only older ones. A slower backup that started earlier
finishes last, passes its older path as `written`, and deletes the
newer staged snapshot. The daily worker is single-threaded and does
not overlap itself. Two processes (see defect 5) or any caller that
finishes an older same-tag snapshot after a newer one do.

**Mechanism:** The comment says a staged snapshot "replaces any older
staged snapshot of the same tag". The loop removes every entry with
the same tag whose path is not `written`, and the log line calls the
removed file the one that was waiting. `List` order is not consulted.

**Where:** `internal/backup/staging.go:139`.

**Smallest fix:** Remove a staged sibling only when its timestamp is
before `written`. If `written` is the older file, delete `written`
instead and keep the newer one.

**Reproduction:**

```go
func TestHuntRetainPlacedDeletesNewerSameTag(t *testing.T) {
	dir := t.TempDir()
	older, _ := stageRandom(t, dir, TagDaily, time.Unix(1_700_000_300, 0).UTC(), 128)
	newer, _ := stageRandom(t, dir, TagDaily, time.Unix(1_700_000_400, 0).UTC(), 128)
	removed, err := RetainPlaced(Placement{Dir: dir, Staged: true}, TagDaily, older, Retention{Keep: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(newer); err != nil {
		t.Fatalf("RetainPlaced of the older snapshot removed the newer one (%v); removed=%v", err, removed)
	}
}
```

Observed: `RetainPlaced of the older snapshot removed the newer one (.../mnemo-daily-20231114T222000Z.db.zst: no such file or directory); removed=[.../mnemo-daily-20231114T222000Z.db.zst]`.

### 7. The replicator never deletes a staged snapshot unless the destination file has the same bytes

**Severity:** Medium. This is the recovery path for a snapshot that
could not be written to `backup.dir`. After a verified rename, a crash
before `dropStaged` leaves both copies. The next pass treats "same
name and same size" as success and deletes the staged file. It does
not hash. A destination file of equal length and different bytes — bit
rot, or a writer that left a same-length stand-in — is then the only
copy, and it is the wrong one. A crash that leaves the verified file
untouched is handled correctly by this check; the test flips one byte
and keeps the length.

**Mechanism:** `replicate` stats the final path. On equal size it logs
that the snapshot is already on the destination and calls
`dropStaged`. `verifyCopy` has already hashed every chunk, but only on
the pass that performed the copy.

**Where:** `internal/backup/replicate.go:296`.

**Smallest fix:** Hash the destination (or decompress it) before
deleting the staged copy. A mismatch is a new copy, not success.

**Reproduction:**

```go
func TestHuntReplicatorSameSizeDropsDifferentBytes(t *testing.T) {
	staging := t.TempDir()
	destDir := t.TempDir()
	staged, good := stageRandom(t, staging, TagDaily, time.Unix(1_700_000_200, 0).UTC(), 4096)
	final := filepath.Join(destDir, filepath.Base(staged))
	flipped := append([]byte(nil), good...)
	flipped[0] ^= 0xff
	if err := os.WriteFile(final, flipped, 0o644); err != nil {
		t.Fatal(err)
	}
	rep := &Replicator{Dest: destDir, StagingDir: staging, Retention: Retention{Keep: 2}}
	if _, err := rep.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(final)
	if err != nil {
		t.Fatal(err)
	}
	_, stagedErr := os.Stat(staged)
	if string(got) != string(good) {
		t.Fatalf("destination differs from the staged snapshot (staged deleted=%v)", os.IsNotExist(stagedErr))
	}
}
```

Observed: `destination differs from the staged snapshot (staged deleted=true)`.

## Unconfirmed suspicions

1. **Hours cursor skips an unparsable timestamp.** `hoursMessagesBatch`
   sets `last = id` and `continue`s when `parseHoursTime` fails
   (`hours.go:347`), so the cursor moves past that message.
   `grokTimestamp` (`grok.go:669`) always returns RFC3339, which
   `parseHoursTime` accepts. No fixture with a bad timestamp was
   ingested, so lost attendance was not shown.

2. **Two stores on one database duplicate or drop transcript rows.**
   Not run. Defect 5 shows the lease flag only. Entry insert is
   `INSERT OR IGNORE` on `(session_id, uuid)`, and `writeDB` uses a
   5s `busy_timeout`. `integrity_check` under two writers was not run.

3. **Shutdown drops a debounced ingest that has not fired.**
   `debouncer.stop` (`debouncer.go:133`) cancels pending timers and
   does not wait for a callback that is already running. The offset
   has not moved for a callback that has not run, so the next
   `IngestAll` should read those bytes. Not crash-tested.

4. **`session_meta` upsert error is ignored** (`store.go:4830`). The
   messages and the offset still commit. The statement was not forced
   to fail.

5. **Restore onto a database path that still has a `-wal` or `-shm`
   sibling.** Not run. The uncheckpointed-WAL backup test passed, so
   `VACUUM INTO` itself is not dropping committed rows. `Decompress`
   does not remove sibling WAL files; whether SQLite then replays a
   mismatched WAL over the restored file was not tried.

## Coverage

Read line by line: `internal/backup/backup.go`, `replicate.go`,
`answer.go`, `staging.go`, `worker.go` (including `CreateAndRetain`,
`uniqueDest`, `GCOldest`); `internal/store/compress.go` from the family
registry through `fillLengths`, `reopenBackfill`, and `compressBackfill`;
`compress_auto.go`; `tooloutputs.go`; `dedupe.go`; `internal/upgrade/lease.go`;
`internal/store/debouncer.go`; `internal/store/fswatch/filter.go`.
`internal/store/store.go` was read at open/schema, `New`, `Close`,
`Watch` through the debouncer, the writer (`insertEntry`,
`refreshSidecarEntry`, `refreshSidecarMessage`, `insertMessage`,
`commitIngest`, `writeParsedFile`), and `ingestFile` / the ingest-state
upsert in `jsonl_lines.go`. `schema.sql` was read for `messages`,
`entries`, `tool_outputs`, and the FTS insert triggers.
`internal/registry/registry.go` was read at `EnsureBackgroundWorkers`
and `startWorkers`. `main.go` was read at the lease acquire/retry loop.
`hours.go` was read at `hoursMessagesBatch` and `parseHoursTime`.

Not read line by line: the rest of `store.go` (per-source parsers,
search, health, mirrors), the FSEvents backend, vault clustering,
federation, the compactor and stream segmentation, GitHub and commit
mirrors, docs/plans/targets ingest, the image pipeline, pricing and
budget, the MCP tool adapters, and the menubar shim. Dictionary
training past the backfill loop was not read.
