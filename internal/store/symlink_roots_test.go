// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Regression tests for ingest-invariants-2026-11-22 D3: the startup walk
// and the watcher must reach a transcript under one spelling. The watcher
// canonicalises every event path with EvalSymlinks; the walk used the
// configured roots as given, so a symlinked root was never descended and
// a symlinked parent gave one file two cursors.

func symlinkedDir(t *testing.T, base, realName, linkName string) (real, link string) {
	t.Helper()
	real = filepath.Join(base, realName)
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link = filepath.Join(base, linkName)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	// t.TempDir is itself under a symlink on macOS (/var → /private/var),
	// so the canonical spelling is resolved, not merely real.
	canon, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	return canon, link
}

func cursorKeys(t *testing.T, s *Store, suffix string) []string {
	t.Helper()
	rows, err := s.readDB.Query(`SELECT path FROM ingest_state WHERE path LIKE ?`, "%"+suffix)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, p)
	}
	return keys
}

// D3a: a configured root that is itself a symlink is walked.
func TestSymlinkedProjectRootIsWalked(t *testing.T) {
	real, link := symlinkedDir(t, t.TempDir(), "real-projects", "projects")
	if err := os.MkdirAll(filepath.Join(real, "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeLines(t, filepath.Join(real, "proj", "sess-a.jsonl"), readerClaudeWatch.line("symlink root catchup marker"))
	s := newTestStore(t, link)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if n := countText(t, s, "symlink root catchup marker"); n != 1 {
		t.Errorf("startup catch-up under a symlinked root indexed %d records, want 1", n)
	}
}

// D3b: under a symlinked parent, IngestAll and the watcher's spelling
// (EvalSymlinks) share one cursor, so an anonymous record is stored once.
func TestSymlinkedParentGivesOneCursor(t *testing.T) {
	realHome, linkHome := symlinkedDir(t, t.TempDir(), "real-dot-claude", "dot-claude")
	if err := os.MkdirAll(filepath.Join(realHome, "projects", "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	realPath := filepath.Join(realHome, "projects", "proj", "sess-b.jsonl")
	summary := `{"type":"summary","summary":"anonymous summary marker","leafUuid":"leaf-1"}` + "\n"
	writeLines(t, realPath, summary+readerClaudeWatch.line("before watch"))

	s := newTestStore(t, filepath.Join(linkHome, "projects"))
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	iaAppendLine(t, realPath, readerClaudeWatch.line("appended after watch"))
	watchKey := watchPathKey(s.projectDirs())(realPath) // the watcher's spelling of an event
	if err := s.ingestFile(watchKey); err != nil {
		t.Fatal(err)
	}
	if err := s.IngestAll(); err != nil { // next start
		t.Fatal(err)
	}
	if keys := cursorKeys(t, s, "sess-b.jsonl"); len(keys) != 1 {
		t.Errorf("one transcript has %d cursors, want 1: %v", len(keys), keys)
	}
	var summaries int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM entries_v WHERE session_id = 'sess-b' AND type = 'summary'`).
		Scan(&summaries); err != nil {
		t.Fatal(err)
	}
	if summaries != 1 {
		t.Errorf("anonymous summary record stored %d times, want 1", summaries)
	}
	if n := countText(t, s, "appended after watch"); n != 1 {
		t.Errorf("append stored %d times, want 1", n)
	}
}

// D3b end to end: IngestAll, then the real watcher (FSEvents reports the
// resolved path) on an append. One cursor, the anonymous record once.
func TestSymlinkedParentWatchSharesTheWalkCursor(t *testing.T) {
	realHome, linkHome := symlinkedDir(t, t.TempDir(), "real-dot-claude", "dot-claude")
	if err := os.MkdirAll(filepath.Join(realHome, "projects", "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	realPath := filepath.Join(realHome, "projects", "proj", "sess-w.jsonl")
	summary := `{"type":"summary","summary":"anonymous summary marker","leafUuid":"leaf-1"}` + "\n"
	writeLines(t, realPath, summary+readerClaudeWatch.line("before watch"))

	s := newTestStore(t, filepath.Join(linkHome, "projects"))
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Watch(ctx) }()
	defer func() {
		cancel()
		<-done
	}()
	time.Sleep(1500 * time.Millisecond) // event stream start
	iaAppendLine(t, realPath, readerClaudeWatch.line("appended after watch"))

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) && countText(t, s, "appended after watch") == 0 {
		time.Sleep(100 * time.Millisecond)
	}
	if countText(t, s, "appended after watch") == 0 {
		t.Skip("watcher did not deliver an event in 20s on this volume")
	}
	if keys := cursorKeys(t, s, "sess-w.jsonl"); len(keys) != 1 {
		t.Errorf("one transcript has %d cursors, want 1: %v", len(keys), keys)
	}
	var summaries int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM entries_v WHERE session_id = 'sess-w' AND type = 'summary'`).
		Scan(&summaries); err != nil {
		t.Fatal(err)
	}
	if summaries != 1 {
		t.Errorf("anonymous summary record stored %d times, want 1", summaries)
	}
}

// D3c: a Codex rollout under a symlinked parent, rewritten and then
// appended to, stores the append once when the walk (IngestAll) and the
// watcher (canonical spelling) both read it.
func TestSymlinkedParentCodexAppendStoredOnce(t *testing.T) {
	realHome, linkHome := symlinkedDir(t, t.TempDir(), "real-dot-codex", "dot-codex")
	if err := os.MkdirAll(filepath.Join(realHome, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	name := "rollout-2026-06-30T10-00-00-019ee2a8-189f-7540-a035-1cc6ee7bd02f.jsonl"
	realPath := filepath.Join(realHome, "sessions", name)
	s := newTestStore(t, t.TempDir())
	s.SetCodexRoots([]string{filepath.Join(linkHome, "sessions")})
	watchKey := watchPathKey(s.codexDirs())(realPath) // the watcher's spelling of an event

	writeLines(t, realPath, readerCodex.line("first generation"))
	for _, step := range []func() error{s.IngestAll, func() error { return s.ingestCodexFile(watchKey) }} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	iaRotateFile(t, realPath, readerCodex.line("second generation, longer first line"))
	for _, step := range []func() error{func() error { return s.ingestCodexFile(watchKey) }, s.IngestAll} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	iaAppendLine(t, realPath, readerCodex.line("append after rewrite"))
	for _, step := range []func() error{func() error { return s.ingestCodexFile(watchKey) }, s.IngestAll} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if n := countText(t, s, "append after rewrite"); n != 1 {
		t.Errorf("append stored %d times through two spellings of one file, want 1", n)
	}
	if keys := cursorKeys(t, s, name); len(keys) != 1 {
		t.Errorf("one rollout has %d cursors, want 1: %v", len(keys), keys)
	}
}

// iaRotateFile renames a new file over path (a new inode).
func iaRotateFile(t *testing.T, path, body string) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func iaAppendLine(t *testing.T, path, body string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(body); err != nil {
		t.Fatal(err)
	}
}
