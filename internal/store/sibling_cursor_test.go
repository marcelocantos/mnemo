// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"os"
	"path/filepath"
	"testing"
)

// Cursors stored by the pre-fix daemon use both spellings of one file:
// the configured path and its EvalSymlinks result. The configured
// spelling is the key a new process resumes. It has to start from the
// furthest cursor whose prefix still matches, and a stale absolute write
// of the configured key must not move that cursor backwards.

func TestResolvedCursorAloneIsNotReread(t *testing.T) {
	s, linkPath := reopenDualSpelling(t, false)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if n := countText(t, s, "anon-tail-marker"); n != 1 {
		t.Errorf("anonymous tail stored %d times, want 1", n)
	}
	if n := countText(t, s, "already stored"); n != 1 {
		t.Errorf("uuid record stored %d times, want 1", n)
	}
	iaAppendLine(t, linkPath, readerClaudeWatch.line("appended after adopt"))
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if n := countText(t, s, "appended after adopt"); n != 1 {
		t.Errorf("append stored %d times, want 1", n)
	}
	if n := countText(t, s, "anon-tail-marker"); n != 1 {
		t.Errorf("anonymous tail stored %d times after append, want 1", n)
	}
}

func TestSiblingCursorFloorsStaleAbsoluteWrite(t *testing.T) {
	s, linkPath := reopenDualSpelling(t, true)
	full := fileSize(t, linkPath)
	summaryEnd := int64(len(dualSummaryLine))

	pf, err := parseFile(linkPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := s.newWriterState()
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.putIngestCursor(linkPath, summaryEnd, true, pf.snapshot, ""); err != nil {
		_ = ws.tx.Rollback()
		t.Fatal(err)
	}
	if err := s.commitIngest(ws); err != nil {
		t.Fatal(err)
	}
	if off := storedCursorOffset(t, s, linkPath); off != full {
		t.Errorf("configured cursor = %d, want %d from the resolved sibling", off, full)
	}
	s.mu.Lock()
	mem := s.offsets[linkPath]
	s.mu.Unlock()
	if mem != full {
		t.Errorf("published cursor = %d, want %d", mem, full)
	}

	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if n := countText(t, s, "anon-tail-marker"); n != 1 {
		t.Errorf("anonymous tail stored %d times, want 1", n)
	}
}

const dualSummaryLine = `{"type":"summary","summary":"anonymous summary marker","leafUuid":"leaf-1"}` + "\n"

// reopenDualSpelling ingests a transcript under its resolved directory,
// so the cursor row is the EvalSymlinks spelling, then reopens the same
// database with the symlink spelling as the project root. behind also
// leaves a configured-spelling cursor at offset 0.
func reopenDualSpelling(t *testing.T, behind bool) (s *Store, linkPath string) {
	t.Helper()
	t.Setenv("MNEMO_HOME", t.TempDir())
	base := t.TempDir()
	real, link := symlinkedDir(t, base, "real-dot-claude", "dot-claude")
	if err := os.MkdirAll(filepath.Join(real, "projects", "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	realPath := filepath.Join(real, "projects", "proj", "sess-dual.jsonl")
	linkPath = filepath.Join(link, "projects", "proj", "sess-dual.jsonl")
	body := dualSummaryLine + readerClaudeWatch.line("already stored") +
		`{"type":"user","timestamp":"2026-11-20T00:00:00Z","message":{"content":"anon-tail-marker"}}` + "\n"
	writeLines(t, realPath, body)

	dbPath := filepath.Join(t.TempDir(), "test.db")
	installTestRateCard(t, testRateCard())
	first, err := New(dbPath, filepath.Join(real, "projects"))
	if err != nil {
		t.Fatal(err)
	}
	first.AwaitStartup()
	if err := first.IngestAll(); err != nil {
		first.Close()
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(linkPath)
	if err != nil {
		first.Close()
		t.Fatal(err)
	}
	if resolved != realPath {
		first.Close()
		t.Fatalf("link %s resolves to %s, ingested path is %s", linkPath, resolved, realPath)
	}
	if keys := cursorKeys(t, first, "sess-dual.jsonl"); len(keys) != 1 || keys[0] != realPath {
		first.Close()
		t.Fatalf("resolved ingest cursors = %v, want [%s]", keys, realPath)
	}
	if behind {
		if _, err := first.writeDB.Exec(`INSERT INTO ingest_state (path, offset) VALUES (?, 0)`, linkPath); err != nil {
			first.Close()
			t.Fatal(err)
		}
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = New(dbPath, filepath.Join(link, "projects"))
	if err != nil {
		t.Fatal(err)
	}
	s.AwaitStartup()
	t.Cleanup(func() { s.Close() })
	return s, linkPath
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}
