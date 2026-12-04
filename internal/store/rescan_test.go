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

// TestRescanSkipsUnchangedCursorStore verifies that dropped-event rescans do
// not re-nominate caught-up Cursor store.db files whose size and fingerprint
// have not changed, while still nominating modified ones.
func TestRescanSkipsUnchangedCursorStore(t *testing.T) {
	cursorHome := t.TempDir()
	t.Setenv("CURSOR_HOME", cursorHome)
	chatsRoot := filepath.Join(cursorHome, "chats")
	chatDir := filepath.Join(chatsRoot, "ws-hash", cursorSessUUID)
	if err := os.MkdirAll(chatDir, 0o755); err != nil {
		t.Fatal(err)
	}
	storeDB := filepath.Join(chatDir, "store.db")
	writeCursorStoreFixture(t, storeDB, "first-marker", "/Users/dev/work/github.com/acme/webapp")

	s := newTestStore(t, t.TempDir())
	s.SetCursorChatRoots([]string{chatsRoot})
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	roots := []string{chatsRoot}
	var got []string
	n := s.rescanTranscripts(chatsRoot, roots, func(p string) { got = append(got, p) })
	if n != 0 || len(got) != 0 {
		t.Fatalf("unchanged Cursor store.db nominated %d times (%v), want 0", n, got)
	}

	// Mutating the store.db must cause rescan to nominate it again.
	if err := os.Remove(storeDB); err != nil {
		t.Fatal(err)
	}
	writeCursorStoreFixture(t, storeDB, "second-marker-longer-payload", "/Users/dev/work/github.com/acme/webapp")
	got = nil
	n = s.rescanTranscripts(chatsRoot, roots, func(p string) { got = append(got, p) })
	if n != 1 || len(got) != 1 || got[0] != storeDB {
		t.Fatalf("modified Cursor store.db nominated %d (%v), want [%s]", n, got, storeDB)
	}
}
