// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// TestRescanNominatesTranscriptsWithoutEvents: after dropped events, the
// rescan nominates a transcript created with no event (no cursor) and one
// whose size moved past its cursor, but not a caught-up one, and not a
// file the watcher would not accept (ingest-invariants-2026-11-22 D12).
func TestRescanNominatesTranscriptsWithoutEvents(t *testing.T) {
	root := t.TempDir()
	s := newTestStore(t, root)
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	caught := filepath.Join(proj, "caught.jsonl")
	grown := filepath.Join(proj, "grown.jsonl")
	writeLines(t, caught, readerClaudeWatch.line("caught up"))
	writeLines(t, grown, readerClaudeWatch.line("grown"))
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	iaAppendLine(t, grown, readerClaudeWatch.line("grown more"))
	fresh := filepath.Join(proj, "fresh.jsonl")
	writeLines(t, fresh, readerClaudeWatch.line("created during the overflow"))
	writeLines(t, filepath.Join(proj, "notes.txt"), "not a transcript\n")

	roots := s.projectDirs()
	var got []string
	nominate := func(p string) { got = append(got, p) }

	for _, dir := range []string{proj, root, filepath.Dir(root)} {
		got = nil
		n := s.rescanTranscripts(dir, roots, nominate)
		sort.Strings(got)
		want := []string{fresh, grown}
		if n != len(got) || len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
			t.Errorf("rescan of %s nominated %v (n=%d), want %v", dir, got, n, want)
		}
	}
	got = nil
	if n := s.rescanTranscripts(t.TempDir(), roots, nominate); n != 0 {
		t.Errorf("rescan of an unrelated directory nominated %v", got)
	}

	for _, p := range []string{fresh, grown} {
		s.ingestJSONLPath(p)
	}
	if n := countText(t, s, "created during the overflow"); n != 1 {
		t.Errorf("nominated transcript indexed %d times, want 1", n)
	}
}
