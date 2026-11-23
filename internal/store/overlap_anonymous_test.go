// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"os"
	"path/filepath"
	"testing"
)

// TestOverlappingBatchSkipsAnonymousRecord is ingest-invariants-2026-11-22
// I7. A startup worker parsed the file from byte 0; the watcher then
// committed the same generation. The worker's write must not store a
// uuid-less line that ends at or below the published cursor a second time.
// Lines with a uuid are already ignored by INSERT OR IGNORE.
func TestOverlappingBatchSkipsAnonymousRecord(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MNEMO_HOME", t.TempDir())
	s := newTestStore(t, root)
	dir := filepath.Join(root, "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "overlap.jsonl")
	body := `{"type":"user","timestamp":"2026-11-20T00:00:00Z","message":{"content":"anonymousmarker"}}` + "\n"
	writeLines(t, path, body)

	pf, err := parseFile(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ingestFile(path); err != nil {
		t.Fatal(err)
	}
	if n := countText(t, s, "anonymousmarker"); n != 1 {
		t.Fatalf("first ingest stored the record %d times", n)
	}

	ws, err := s.newWriterState()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeParsedFile(ws, pf); err != nil {
		_ = ws.tx.Rollback()
		t.Fatal(err)
	}
	if err := s.commitIngest(ws); err != nil {
		t.Fatal(err)
	}
	if n := countText(t, s, "anonymousmarker"); n != 1 {
		t.Errorf("anonymous record stored %d times, want 1", n)
	}
	if off := storedCursorOffset(t, s, path); off != int64(len(body)) {
		t.Errorf("cursor = %d, want %d", off, len(body))
	}
}
