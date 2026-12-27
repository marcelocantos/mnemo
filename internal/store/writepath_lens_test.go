// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package store

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Synthetic ingest workload. One unit is one JSONL line. Text sessions and
// tool sessions are ingested as separate stages so their write shares sum
// with schema open, compression backfill, and the close checkpoint.
const (
	lensTextSessions = 4
	lensTextLines    = 100
	lensToolSessions = 2
	lensToolPairs    = 20
	lensToolBody     = 2048
	lensRuns         = 3

	// WAL counts are the write set from cv job 575 (interval did not
	// fire): 37 commit frames, 742 frames. Exact in both directions.
	//
	// The byte gate is the sum of successful pwrite and write calls
	// SQLite makes through its unix VFS syscall table. On this workload
	// write() is 0 and pwrite is the WAL frames, the close checkpoint,
	// and the statement journals. ri_logical_writes is not that number:
	// it also counts kernel writeback of the mmap'd WAL index and of
	// the directory updates for statement journals, which are created
	// and deleted per statement. That writeback moves with memory
	// pressure. cv job 615 set a band of 45,256,504–45,485,880 from ten
	// runs of ri_logical_writes; cv job 895 (a full make test) failed
	// it at 45,539,128 with the WAL counts still exact. On 2026-12-12
	// twenty runs of this test, ten of them at load average 51–63,
	// kept the pwrite total at 43,907,764 while ri_logical_writes
	// spanned 45,285,176–45,510,456 (one of those quiet runs was
	// 45,510,456, already over the old ceiling). The same total then
	// held for twenty full make test runs with the test cache disabled
	// (GOFLAGS=-count=1), each paired with another of those runs, cv
	// jobs 2237–2256. The pwrite total is exact in both directions. A
	// cheaper write path lowers it on purpose; do not widen it.
	writePathSQLiteIssued = 43_907_764
	writePathCommitExact  = 37
	writePathFrameExact   = 742
	writePathTextBytes    = 232_200
	writePathSidecarBytes = 81_920
	writePathLines        = lensTextSessions*lensTextLines + lensToolSessions*lensToolPairs*2
)

// TestWritePathLens is the make test gate (🎯T289, 🎯T298). One run of
// the 480-line workload. WAL commit frames and WAL frames must equal
// the recorded write set. The bytes SQLite issues through pwrite/write
// must equal the recorded total. ri_logical_writes is logged and not
// gated: it counts kernel writeback that moves with load (see the
// constants above). A miss above the recorded total is a regression.
// A miss below it means the next edit lowers the recorded total on
// purpose.
func TestWritePathLens(t *testing.T) {
	if writePathLines != 480 {
		t.Fatalf("workload lines = %d, want 480", writePathLines)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	run, err := measureWritePath(t, home, false, false)
	if err != nil {
		t.Fatal(err)
	}
	got := run.Total.LogicalWrites
	// write() is part of the same syscall table. It is 0 on the recorded
	// runs; folding it in means a build that switches the unix VFS off
	// pwrite still fails closed instead of reporting a silent zero.
	issued := run.Total.SQLitePwrite + run.Total.SQLiteWrite
	wrote := run.Total.SQLiteWrite
	commits := run.Total.WALCommits
	frames := run.Total.WALFrames
	t.Logf("logical_writes=%d sqlite_issued=%d sqlite_pwrite=%d sqlite_write=%d wal_commit_frames=%d wal_frames=%d text_bytes=%d tool_jsonl=%d sidecar=%d messages=%d",
		got, issued, run.Total.SQLitePwrite, wrote, commits, frames, run.TextJSONL, run.ToolJSONL, run.SidecarBytes, run.Messages)
	for _, name := range []string{"open", "ingest_text", "ingest_tool", "compress", "close"} {
		st := run.Stages[name]
		t.Logf("stage %s logical=%d pwrite=%d write=%d commits=%d frames=%d wal_bytes=%d",
			name, st.LogicalWrites, st.SQLitePwrite, st.SQLiteWrite, st.WALCommits, st.WALFrames, st.WALBytes)
	}
	// Tool JSONL embeds the sidecar's absolute path, so the lens record's
	// 347,420 source-byte total moves with the temp directory. Text and
	// sidecar sizes do not.
	if run.TextJSONL != writePathTextBytes {
		t.Fatalf("text jsonl bytes = %d, want %d", run.TextJSONL, writePathTextBytes)
	}
	if run.SidecarBytes != writePathSidecarBytes {
		t.Fatalf("sidecar bytes = %d, want %d", run.SidecarBytes, writePathSidecarBytes)
	}
	if run.Messages != writePathLines {
		t.Fatalf("messages = %d, want %d", run.Messages, writePathLines)
	}
	// WAL counts are exact and move when a line writes another page.
	// ri_logical_writes is the load-sensitive counter; it is logged
	// above and deliberately not compared to a band (🎯T298).
	if commits != writePathCommitExact {
		t.Fatalf("WAL commit frames %d, want %d. The count is exact in both directions. Do not widen it.", commits, writePathCommitExact)
	}
	if frames != writePathFrameExact {
		t.Fatalf("WAL frames %d, want %d. The count is exact in both directions. Do not widen it.", frames, writePathFrameExact)
	}
	if issued != writePathSQLiteIssued {
		t.Fatalf("sqlite issued bytes %d, want %d. The count is the bytes SQLite passed to pwrite and write, exact in both directions. Do not widen it. ri_logical_writes was %d and is not the gate.",
			issued, writePathSQLiteIssued, got)
	}
}

const lensLeftOut = "daemon watch loop, hours materialiser, backup snapshots, compaction LLM, image description, docs/memory/skill ingest, and a populated multi-GB index (this is a fresh store; no trained compression dictionary below dictAutoTrainMinRow)"

type lensReport struct {
	Unit          string      `json:"unit"`
	TextSessions  int         `json:"text_sessions"`
	TextLines     int         `json:"text_lines"`
	ToolSessions  int         `json:"tool_sessions"`
	ToolLines     int         `json:"tool_lines"`
	ToolBodyBytes int         `json:"tool_body_bytes"`
	Synchronous   string      `json:"synchronous"`
	LeftOut       string      `json:"left_out"`
	Calibration   lensCal     `json:"calibration"`
	Runs          []lensRun   `json:"runs"`
	Attribute     *lensAttrib `json:"attribute,omitempty"`
	TempMemory    *lensRun    `json:"temp_memory_probe,omitempty"`
}

type lensCal struct {
	Wrote        uint64 `json:"wrote_bytes"`
	LogicalDelta uint64 `json:"logical_writes_delta"`
	DiskioDelta  uint64 `json:"diskio_byteswritten_delta"`
}

type lensRun struct {
	LogicalBytes int64               `json:"logical_bytes"`
	JSONLBytes   int64               `json:"jsonl_bytes"`
	TextJSONL    int64               `json:"text_jsonl_bytes"`
	ToolJSONL    int64               `json:"tool_jsonl_bytes"`
	SidecarBytes int64               `json:"sidecar_bytes"`
	Files        []lensFile          `json:"files"`
	Messages     int                 `json:"messages"`
	Entries      int                 `json:"entries"`
	ToolOutputs  int                 `json:"tool_outputs"`
	Segments     int                 `json:"segments"`
	DBBytes      int64               `json:"db_bytes"`
	WALBytes     int64               `json:"wal_bytes_at_close"`
	PageSize     int                 `json:"page_size"`
	Stages       map[string]lensStep `json:"stages"`
	Total        lensStep            `json:"total"`
	Attribute    *lensAttrib         `json:"attribute,omitempty"`
}

type lensStep struct {
	LogicalWrites uint64 `json:"logical_writes"`
	SQLitePwrite  uint64 `json:"sqlite_pwrite"`
	SQLiteWrite   uint64 `json:"sqlite_write"`
	DiskioWritten uint64 `json:"diskio_byteswritten"`
	Commits       int64  `json:"commits"`
	WALFrames     int64  `json:"wal_frames"`
	WALCommits    int64  `json:"wal_commit_frames"`
	Checkpoints   int64  `json:"checkpoints"`
	DBBytes       int64  `json:"db_bytes"`
	WALBytes      int64  `json:"wal_bytes"`
	SHMBytes      int64  `json:"shm_bytes"`
}

type lensFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type lensAttrib struct {
	WALFrames  int64       `json:"wal_frames"`
	WALCommits int64       `json:"wal_commit_frames"`
	PageSize   int         `json:"page_size"`
	FrameBytes int64       `json:"frame_bytes"`
	Unmapped   int64       `json:"unmapped_frames"`
	Tables     []lensTable `json:"tables"`
	Note       string      `json:"note"`
}

type lensTable struct {
	Name   string `json:"name"`
	Frames int64  `json:"frames"`
	Bytes  int64  `json:"bytes"`
}

type workloadFiles struct {
	textPaths  []string
	toolPaths  []string
	textBytes  int64
	toolBytes  int64
	jsonlBytes int64
	sideBytes  int64
}

// shippedCommitInterval tells measureWritePathAt to leave
// ingestCommitInterval at the value the product ships.
const shippedCommitInterval = time.Duration(-1)

func measureWritePath(t *testing.T, realHome string, attribute, tempMemory bool) (lensRun, error) {
	t.Helper()
	return measureWritePathAt(t, realHome, time.Hour, attribute, tempMemory)
}

// measureWritePathAt runs the lens workload with ingestCommitInterval
// set to interval for this process (restored on cleanup), or left as
// shipped when interval is shippedCommitInterval.
func measureWritePathAt(t *testing.T, realHome string, interval time.Duration, attribute, tempMemory bool) (lensRun, error) {
	t.Helper()
	// The production interval is 200ms. When one file's ingest takes
	// longer, the interval commits mid-file and the same hot pages are
	// written again, so WAL commit frames and WAL frames move with
	// load. On 2026-12-08 at load average 30–41 (16 cores) ten runs
	// with the interval left on spanned 37–41 commit frames and
	// 742–903 WAL frames (cv job 613). The recorded write set is the
	// regime the lens measured, where the interval does not fire: one
	// ingest transaction per file, then the segment commit and, for
	// text, the decision watermark. Hold the interval off for this
	// process so the gate locks that write set. No store test uses
	// t.Parallel, and this is restored before the test returns.
	if interval != shippedCommitInterval {
		savedInterval := ingestCommitInterval
		ingestCommitInterval = interval
		t.Cleanup(func() { ingestCommitInterval = savedInterval })
	}
	if err := installSQLiteIssuedCounter(); err != nil {
		return lensRun{}, err
	}

	root := t.TempDir()
	if err := os.Setenv("MNEMO_HOME", root); err != nil {
		return lensRun{}, err
	}
	t.Cleanup(func() { os.Unsetenv("MNEMO_HOME") })
	if root == realHome || strings.Contains(root, filepath.Join(realHome, ".mnemo")) {
		return lensRun{}, fmt.Errorf("temp home %s collides with the real store", root)
	}
	dbPath := filepath.Join(root, "mnemo.db")
	if strings.HasPrefix(dbPath, filepath.Join(realHome, ".mnemo")) {
		return lensRun{}, fmt.Errorf("db path %s is inside the real store", dbPath)
	}
	projectDir := filepath.Join(root, "projects")
	files, err := writeLensWorkload(root, projectDir)
	if err != nil {
		return lensRun{}, err
	}

	watch := newWALWatch(dbPath + "-wal")
	watch.Start()
	defer watch.Stop()

	mark := func() (lensMark, error) {
		c, err := readDiskCounters()
		if err != nil {
			return lensMark{}, err
		}
		w := watch.Snapshot()
		issued := readSQLiteIssued()
		return lensMark{
			c: c, w: w,
			pwrite: issued.Pwrite,
			write:  issued.Write,
			db:     lensFileSize(dbPath),
			wal:    lensFileSize(dbPath + "-wal"),
			shm:    lensFileSize(dbPath + "-shm"),
		}, nil
	}
	m0, err := mark()
	if err != nil {
		return lensRun{}, err
	}

	s, err := New(dbPath, projectDir)
	if err != nil {
		return lensRun{}, err
	}
	s.AwaitStartup()
	var pageSize int
	var syncMode string
	if err := s.writeDB.QueryRow("PRAGMA page_size").Scan(&pageSize); err != nil {
		s.Close()
		return lensRun{}, err
	}
	if err := s.writeDB.QueryRow("PRAGMA synchronous").Scan(&syncMode); err != nil {
		s.Close()
		return lensRun{}, err
	}
	if syncMode != "1" { // NORMAL == 1
		s.Close()
		return lensRun{}, fmt.Errorf("PRAGMA synchronous = %s, want 1 (NORMAL)", syncMode)
	}
	mOpen, err := mark()
	if err != nil {
		s.Close()
		return lensRun{}, err
	}

	if tempMemory {
		// Probe only. Baseline runs keep SQLite's default temp store,
		// which is where statement journals land.
		if _, err := s.writeDB.Exec("PRAGMA temp_store = MEMORY"); err != nil {
			s.Close()
			return lensRun{}, err
		}
	}
	if attribute {
		// Drop the schema WAL before ingest so frame attribution is the
		// ingest write, not CREATE TABLE. Baseline runs do not do this.
		ck, err := s.Checkpoint()
		if err != nil {
			s.Close()
			return lensRun{}, err
		}
		if ck.Busy != 0 {
			s.Close()
			return lensRun{}, fmt.Errorf("schema checkpoint busy: %+v", ck)
		}
		if _, err := s.writeDB.Exec("PRAGMA wal_autocheckpoint = 0"); err != nil {
			s.Close()
			return lensRun{}, err
		}
	}

	for _, p := range files.textPaths {
		if err := s.ingestFile(p); err != nil {
			s.Close()
			return lensRun{}, fmt.Errorf("ingest %s: %w", p, err)
		}
	}
	mText, err := mark()
	if err != nil {
		s.Close()
		return lensRun{}, err
	}

	for _, p := range files.toolPaths {
		if err := s.ingestFile(p); err != nil {
			s.Close()
			return lensRun{}, fmt.Errorf("ingest %s: %w", p, err)
		}
	}
	mTool, err := mark()
	if err != nil {
		s.Close()
		return lensRun{}, err
	}

	var attrib *lensAttrib
	if attribute {
		attrib, err = attributeWAL(s, dbPath, pageSize)
		if err != nil {
			s.Close()
			return lensRun{}, err
		}
	}

	ctx := context.Background()
	for _, family := range CompressionFamilies() {
		if _, err := s.CompressBackfill(ctx, family); err != nil {
			s.Close()
			return lensRun{}, fmt.Errorf("compress %s: %w", family, err)
		}
	}
	mCompress, err := mark()
	if err != nil {
		s.Close()
		return lensRun{}, err
	}

	var messages, entries, tools, segments int
	_ = s.readDB.QueryRow("SELECT COUNT(*) FROM messages").Scan(&messages)
	_ = s.readDB.QueryRow("SELECT COUNT(*) FROM entries").Scan(&entries)
	_ = s.readDB.QueryRow("SELECT COUNT(*) FROM tool_outputs").Scan(&tools)
	_ = s.readDB.QueryRow("SELECT COUNT(*) FROM topic_segments").Scan(&segments)
	wantMsg := lensTextSessions*lensTextLines + lensToolSessions*lensToolPairs*2
	if messages != wantMsg || entries != wantMsg {
		s.Close()
		return lensRun{}, fmt.Errorf("indexed messages=%d entries=%d, want %d", messages, entries, wantMsg)
	}
	wantTools := lensToolSessions * lensToolPairs
	if tools != wantTools {
		s.Close()
		return lensRun{}, fmt.Errorf("tool_outputs=%d, want %d", tools, wantTools)
	}

	if err := s.Close(); err != nil {
		return lensRun{}, err
	}
	mClose, err := mark()
	if err != nil {
		return lensRun{}, err
	}
	closeStep := stepDelta(mCompress, mClose)
	// Close calls Checkpoint TRUNCATE. The WAL header is gone afterwards,
	// so the header sequence cannot record it. A wal that existed and is
	// now empty is that one checkpoint.
	if mCompress.wal > 0 && mClose.wal == 0 {
		closeStep.Checkpoints++
	}
	filesOnDisk, err := lensFiles(root)
	if err != nil {
		return lensRun{}, err
	}
	run := lensRun{
		LogicalBytes: files.jsonlBytes + files.sideBytes,
		JSONLBytes:   files.jsonlBytes,
		TextJSONL:    files.textBytes,
		ToolJSONL:    files.toolBytes,
		SidecarBytes: files.sideBytes,
		Files:        filesOnDisk,
		Messages:     messages,
		Entries:      entries,
		ToolOutputs:  tools,
		Segments:     segments,
		DBBytes:      mClose.db,
		WALBytes:     mClose.wal,
		PageSize:     pageSize,
		Stages: map[string]lensStep{
			"open":        stepDelta(m0, mOpen),
			"ingest_text": stepDelta(mOpen, mText),
			"ingest_tool": stepDelta(mText, mTool),
			"compress":    stepDelta(mTool, mCompress),
			"close":       closeStep,
		},
		Total:     stepDelta(m0, mClose),
		Attribute: attrib,
	}
	run.Total.Checkpoints = 0
	for _, st := range run.Stages {
		run.Total.Checkpoints += st.Checkpoints
	}
	return run, nil
}

func calibrateLogicalWrites(dir string) (lensCal, error) {
	const n = 1 << 20
	before, err := readDiskCounters()
	if err != nil {
		return lensCal{}, err
	}
	buf := make([]byte, n)
	for i := range buf {
		buf[i] = byte(i)
	}
	if err := os.WriteFile(filepath.Join(dir, "cal.bin"), buf, 0o644); err != nil {
		return lensCal{}, err
	}
	after, err := readDiskCounters()
	if err != nil {
		return lensCal{}, err
	}
	return lensCal{
		Wrote:        n,
		LogicalDelta: subU(after.LogicalWrites, before.LogicalWrites),
		DiskioDelta:  subU(after.DiskioWritten, before.DiskioWritten),
	}, nil
}

func lensFiles(root string) ([]lensFile, error) {
	var out []lensFile
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out = append(out, lensFile{Path: rel, Size: info.Size()})
		return nil
	})
	return out, err
}

type lensMark struct {
	c      diskCounters
	w      walSnap
	pwrite uint64
	write  uint64
	db     int64
	wal    int64
	shm    int64
}

func stepDelta(a, b lensMark) lensStep {
	commits := b.w.Commits - a.w.Commits
	return lensStep{
		LogicalWrites: subU(b.c.LogicalWrites, a.c.LogicalWrites),
		SQLitePwrite:  subU(b.pwrite, a.pwrite),
		SQLiteWrite:   subU(b.write, a.write),
		DiskioWritten: subU(b.c.DiskioWritten, a.c.DiskioWritten),
		Commits:       commits,
		WALFrames:     b.w.Frames - a.w.Frames,
		WALCommits:    commits,
		Checkpoints:   int64(b.w.Checkpoints - a.w.Checkpoints),
		DBBytes:       b.db,
		WALBytes:      b.wal,
		SHMBytes:      b.shm,
	}
}

func subU(b, a uint64) uint64 {
	if b < a {
		return 0
	}
	return b - a
}

func lensFileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

func writeLensWorkload(root, projectDir string) (workloadFiles, error) {
	var out workloadFiles
	textDir := filepath.Join(projectDir, "lens-text")
	if err := os.MkdirAll(textDir, 0o755); err != nil {
		return out, err
	}
	for s := 0; s < lensTextSessions; s++ {
		path := filepath.Join(textDir, fmt.Sprintf("lens-text-%02d.jsonl", s))
		n, err := writeTextSession(path, s)
		if err != nil {
			return out, err
		}
		out.textPaths = append(out.textPaths, path)
		out.textBytes += n
		out.jsonlBytes += n
	}
	toolDir := filepath.Join(projectDir, "lens-tool")
	sideDir := filepath.Join(root, ".claude", "projects", "lens-tool", "tool-results")
	if err := os.MkdirAll(sideDir, 0o755); err != nil {
		return out, err
	}
	for s := 0; s < lensToolSessions; s++ {
		path := filepath.Join(toolDir, fmt.Sprintf("lens-tool-%02d.jsonl", s))
		jn, sn, err := writeToolSession(path, sideDir, s)
		if err != nil {
			return out, err
		}
		out.toolPaths = append(out.toolPaths, path)
		out.toolBytes += jn
		out.jsonlBytes += jn
		out.sideBytes += sn
	}
	return out, nil
}

func writeTextSession(path string, session int) (int64, error) {
	var b strings.Builder
	for i := 0; i < lensTextLines; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		line := map[string]any{
			"type":      role,
			"uuid":      fmt.Sprintf("text-%02d-%04d", session, i),
			"timestamp": fmt.Sprintf("2026-01-01T00:%02d:%02dZ", session, i%60),
			"cwd":       "/tmp/writepath-lens/repo",
			"gitBranch": "master",
			"message": map[string]any{
				"content": lensText(session, i),
			},
		}
		if i == 0 {
			line["timestamp"] = "2026-01-01T00:00:00Z"
		}
		raw, err := json.Marshal(line)
		if err != nil {
			return 0, err
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return 0, err
	}
	return int64(b.Len()), nil
}

func lensText(session, i int) string {
	var b strings.Builder
	b.Grow(480)
	for k := 0; k < 40; k++ {
		fmt.Fprintf(&b, "tok%d_%d_%d ", session, i, k)
	}
	return b.String()
}

func writeToolSession(path, sideDir string, session int) (int64, int64, error) {
	var b strings.Builder
	var side int64
	for i := 0; i < lensToolPairs; i++ {
		id := fmt.Sprintf("toolu_%02d_%02d", session, i)
		sidePath := filepath.Join(sideDir, fmt.Sprintf("body-%02d-%02d.txt", session, i))
		body := lensToolBodyText(session, i)
		if err := os.WriteFile(sidePath, []byte(body), 0o644); err != nil {
			return 0, 0, err
		}
		side += int64(len(body))
		use := map[string]any{
			"type":      "assistant",
			"uuid":      fmt.Sprintf("tool-use-%02d-%02d", session, i),
			"timestamp": fmt.Sprintf("2026-01-02T00:%02d:%02dZ", session, i%60),
			"cwd":       "/tmp/writepath-lens/repo",
			"gitBranch": "master",
			"message": map[string]any{
				"content": []any{map[string]any{
					"type":  "tool_use",
					"id":    id,
					"name":  "Read",
					"input": map[string]any{"file_path": fmt.Sprintf("f-%d-%d.txt", session, i)},
				}},
			},
		}
		preview := "<persisted-output>\nFull output saved to: " + sidePath + "\n"
		result := map[string]any{
			"type":      "user",
			"uuid":      fmt.Sprintf("tool-result-%02d-%02d", session, i),
			"timestamp": fmt.Sprintf("2026-01-02T00:%02d:%02dZ", session, (i+1)%60),
			"cwd":       "/tmp/writepath-lens/repo",
			"gitBranch": "master",
			"message": map[string]any{
				"content": []any{map[string]any{
					"type":        "tool_result",
					"tool_use_id": id,
					"content":     preview,
				}},
			},
			"toolUseResult": map[string]any{"persistedOutputPath": sidePath},
		}
		for _, line := range []any{use, result} {
			raw, err := json.Marshal(line)
			if err != nil {
				return 0, 0, err
			}
			b.Write(raw)
			b.WriteByte('\n')
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return 0, 0, err
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return 0, 0, err
	}
	return int64(b.Len()), side, nil
}

func lensToolBodyText(session, i int) string {
	var b strings.Builder
	b.Grow(lensToolBody)
	for b.Len() < lensToolBody {
		fmt.Fprintf(&b, "body%d_%d_%d ", session, i, b.Len())
	}
	s := b.String()
	if len(s) > lensToolBody {
		s = s[:lensToolBody]
	}
	return s
}

func attributeWAL(s *Store, dbPath string, pageSize int) (*lensAttrib, error) {
	walPath := dbPath + "-wal"
	frames, commits, gotPage, err := parseWALFile(walPath)
	if err != nil {
		return nil, err
	}
	if gotPage != 0 {
		pageSize = gotPage
	}
	// Checkpoint, then ask the sqlite3 CLI for dbstat. go-sqlite3 is built
	// without SQLITE_ENABLE_DBSTAT_VTAB.
	if _, err := s.Checkpoint(); err != nil {
		return nil, err
	}
	names, err := dbstatNames(dbPath)
	if err != nil {
		return &lensAttrib{
			WALFrames:  int64(len(frames)),
			WALCommits: int64(commits),
			PageSize:   pageSize,
			FrameBytes: int64(len(frames)) * int64(pageSize),
			Unmapped:   int64(len(frames)),
			Note:       "dbstat unavailable: " + err.Error(),
		}, nil
	}
	counts := map[string]int64{}
	var unmapped int64
	for _, pg := range frames {
		name, ok := names[pg]
		if !ok || name == "" {
			unmapped++
			continue
		}
		counts[name]++
	}
	tables := make([]lensTable, 0, len(counts))
	for name, n := range counts {
		tables = append(tables, lensTable{Name: name, Frames: n, Bytes: n * int64(pageSize)})
	}
	sortTables(tables)
	return &lensAttrib{
		WALFrames:  int64(len(frames)),
		WALCommits: int64(commits),
		PageSize:   pageSize,
		FrameBytes: int64(len(frames)) * int64(pageSize),
		Unmapped:   unmapped,
		Tables:     tables,
		Note:       "Schema WAL was checkpointed away before ingest. wal_autocheckpoint=0 for this run only, so ingest frames stay in the WAL until one checkpoint. Page numbers are attributed to the table that owns them after that checkpoint. Baseline runs leave autocheckpoint on; it did not fire because the WAL stayed under 1000 frames.",
	}, nil
}

func sortTables(tables []lensTable) {
	for i := 1; i < len(tables); i++ {
		j := i
		for j > 0 && tables[j].Bytes > tables[j-1].Bytes {
			tables[j], tables[j-1] = tables[j-1], tables[j]
			j--
		}
	}
}

func dbstatNames(dbPath string) (map[uint32]string, error) {
	bin, err := exec.LookPath("sqlite3")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, "-readonly", dbPath, "SELECT pageno, name FROM dbstat")
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			return nil, fmt.Errorf("%w: %s", err, ee.Stderr)
		}
		return nil, err
	}
	names := map[uint32]string{}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pageno, name, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		var n uint32
		if _, err := fmt.Sscan(pageno, &n); err != nil {
			continue
		}
		names[n] = name
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("dbstat returned no pages")
	}
	return names, nil
}

// parseWALFile returns each frame's database page number and how many
// frames are commit frames (db-size field nonzero). SQLite stores the
// WAL header and frame headers big-endian.
func parseWALFile(path string) ([]uint32, int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, 0, err
	}
	hdr := make([]byte, 32)
	if _, err := f.Read(hdr); err != nil {
		return nil, 0, 0, err
	}
	magic := binary.BigEndian.Uint32(hdr[0:4])
	if magic != 0x377f0682 && magic != 0x377f0683 {
		return nil, 0, 0, fmt.Errorf("wal magic %x", magic)
	}
	pageSize := int(binary.BigEndian.Uint32(hdr[8:12]))
	if pageSize < 512 || pageSize > 65536 {
		return nil, 0, 0, fmt.Errorf("wal page size %d", pageSize)
	}
	frame := 24 + pageSize
	n := (int(fi.Size()) - 32) / frame
	pages := make([]uint32, 0, n)
	commits := 0
	buf := make([]byte, 24)
	for i := 0; i < n; i++ {
		if _, err := f.Read(buf); err != nil {
			return nil, 0, 0, err
		}
		pg := binary.BigEndian.Uint32(buf[0:4])
		dbSize := binary.BigEndian.Uint32(buf[4:8])
		pages = append(pages, pg)
		if dbSize != 0 {
			commits++
		}
		if _, err := f.Seek(int64(pageSize), 1); err != nil {
			return nil, 0, 0, err
		}
	}
	return pages, commits, pageSize, nil
}

type walSnap struct {
	Frames      int64
	Commits     int64
	Checkpoints uint32
}

type walWatch struct {
	path string
	stop chan struct{}
	done chan struct{}

	mu          sync.Mutex
	accumFrames int64
	accumCommit int64
	curFrames   int64
	curCommits  int64
	parsed      int64
	ckpt        uint32
	ckptBase    uint32
	haveCkpt    bool
}

func newWALWatch(path string) *walWatch {
	return &walWatch{path: path, stop: make(chan struct{}), done: make(chan struct{})}
}

func (w *walWatch) Start() {
	go func() {
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		defer close(w.done)
		for {
			select {
			case <-w.stop:
				w.poll()
				return
			case <-tick.C:
				w.poll()
			}
		}
	}()
}

func (w *walWatch) Stop() {
	select {
	case <-w.stop:
	default:
		close(w.stop)
	}
	<-w.done
}

func (w *walWatch) Snapshot() walSnap {
	w.poll()
	w.mu.Lock()
	defer w.mu.Unlock()
	return walSnap{
		Frames:      w.accumFrames + w.curFrames,
		Commits:     w.accumCommit + w.curCommits,
		Checkpoints: w.ckpt,
	}
}

func (w *walWatch) poll() {
	w.mu.Lock()
	defer w.mu.Unlock()
	// Snapshot and the ticker must observe file sizes in processing order.
	// A stale smaller size looks like a truncation and counts frames twice.
	fi, err := os.Stat(w.path)
	if err != nil {
		if w.curFrames > 0 || w.parsed > 0 {
			w.accumFrames += w.curFrames
			w.accumCommit += w.curCommits
			w.curFrames, w.curCommits, w.parsed = 0, 0, 0
		}
		return
	}
	size := fi.Size()
	if size < w.parsed {
		w.accumFrames += w.curFrames
		w.accumCommit += w.curCommits
		w.curFrames, w.curCommits, w.parsed = 0, 0, 0
	}
	if size < 32 || size <= w.parsed {
		return
	}
	f, err := os.Open(w.path)
	if err != nil {
		return
	}
	defer f.Close()
	hdr := make([]byte, 32)
	if _, err := f.Read(hdr); err != nil {
		return
	}
	magic := binary.BigEndian.Uint32(hdr[0:4])
	if magic != 0x377f0682 && magic != 0x377f0683 {
		return
	}
	pageSize := int64(binary.BigEndian.Uint32(hdr[8:12]))
	if pageSize < 512 || pageSize > 65536 {
		return
	}
	seq := binary.BigEndian.Uint32(hdr[12:16])
	if !w.haveCkpt {
		w.ckptBase = seq
		w.haveCkpt = true
	} else if seq >= w.ckptBase {
		w.ckpt = seq - w.ckptBase
	}
	frame := 24 + pageSize
	// parsed is the file offset of the next unread frame header.
	if w.parsed < 32 {
		w.parsed = 32
	}
	complete := 32 + ((size - 32) / frame * frame)
	if complete <= w.parsed {
		return
	}
	if _, err := f.Seek(w.parsed, 0); err != nil {
		return
	}
	buf := make([]byte, 24)
	for off := w.parsed; off+frame <= complete; off += frame {
		if _, err := f.Read(buf); err != nil {
			return
		}
		dbSize := binary.BigEndian.Uint32(buf[4:8])
		w.curFrames++
		if dbSize != 0 {
			w.curCommits++
		}
		if _, err := f.Seek(pageSize, 1); err != nil {
			return
		}
	}
	w.parsed = complete
}
