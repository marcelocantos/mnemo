// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"os"
	"testing"
)

func storedCursorOffset(t *testing.T, s *Store, path string) int64 {
	t.Helper()
	var off int64
	if err := s.readDB.QueryRow(`SELECT offset FROM ingest_state WHERE path = ?`, path).Scan(&off); err != nil {
		t.Fatal(err)
	}
	return off
}

// TestStaleRestartedBatchKeepsTheCursor is ingest-invariants-2026-11-22 D2
// in the order of its trace. IngestAll's walk and the watcher both decide
// "restarted" for a replaced rollout; the worker parses the replacement;
// the producer appends; the watcher reads the whole replacement and
// commits at its end. The batch writer then commits its older restarted
// parse. That write is absolute, and moved the cursor back over records
// already stored; the next read reached their offset keys again and, the
// session being tagged rewritten_at, stored them a second time.
func TestStaleRestartedBatchKeepsTheCursor(t *testing.T) {
	root := t.TempDir()
	s := newReaderStore(t, readerCodex, root)
	path := readerCodex.pathFor(t, root)
	readerCodex.prepare(t, s, root, path)
	writeLines(t, path, readerCodex.line("original generation record"))
	if err := s.ingestCodexFile(path); err != nil {
		t.Fatal(err)
	}

	x, y, z := readerCodex.line("replacement x"), readerCodex.line("replacement y"), readerCodex.line("appended z marker")
	iaRotateFile(t, path, x+y)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	d := s.jsonlResume(path, info) // IngestAll consider()
	if !d.restarted {
		t.Fatalf("walk decision = %+v, want restarted", d)
	}
	pfB, err := parseCodexFile(path, 0) // IngestAll worker
	if err != nil {
		t.Fatal(err)
	}
	pfB.restarted, pfB.sourceClass = true, d.statusClass

	iaAppendLine(t, path, z)
	if err := s.ingestCodexFile(path); err != nil { // the watcher, restarted
		t.Fatal(err)
	}
	want := int64(len(x + y + z))
	if off := storedCursorOffset(t, s, path); off != want {
		t.Fatalf("watcher cursor = %d, want %d", off, want)
	}

	ws, err := s.newWriterState() // runWriter writes the older parse
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeParsedFile(ws, pfB); err != nil {
		t.Fatal(err)
	}
	if err := s.commitIngest(ws); err != nil {
		t.Fatal(err)
	}
	if off := storedCursorOffset(t, s, path); off != want {
		t.Errorf("cursor moved back from %d to %d for the same generation", want, off)
	}
	s.mu.Lock()
	mem := s.offsets[path]
	s.mu.Unlock()
	if mem != want {
		t.Errorf("published cursor = %d, want %d", mem, want)
	}
	if err := s.ingestCodexFile(path); err != nil { // next event or poll
		t.Fatal(err)
	}
	if n := countText(t, s, "appended z marker"); n != 1 {
		t.Errorf("appended record stored %d times, want 1", n)
	}
}

// TestRestartedWriteStillReplacesAnotherGeneration: the guard above must
// not keep a cursor that belongs to a generation the file no longer is —
// a restarted read of a shorter replacement still replaces it.
func TestRestartedWriteStillReplacesAnotherGeneration(t *testing.T) {
	root := t.TempDir()
	s := newReaderStore(t, readerCodex, root)
	path := readerCodex.pathFor(t, root)
	readerCodex.prepare(t, s, root, path)
	long := readerCodex.line("original generation record, long enough to be longer")
	writeLines(t, path, long+long)
	if err := s.ingestCodexFile(path); err != nil {
		t.Fatal(err)
	}
	short := readerCodex.line("short replacement")
	iaRotateFile(t, path, short)
	if err := s.ingestCodexFile(path); err != nil {
		t.Fatal(err)
	}
	if off := storedCursorOffset(t, s, path); off != int64(len(short)) {
		t.Errorf("cursor after a shorter replacement = %d, want %d", off, len(short))
	}
	if n := countText(t, s, "short replacement"); n != 1 {
		t.Errorf("replacement record stored %d times, want 1", n)
	}
}
