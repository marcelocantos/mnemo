// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSameSecondRewriteIsReportedChronologically(t *testing.T) {
	base := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name          string
		before, after time.Time
		want          int
	}{
		{"later fraction", base, base.Add(500 * time.Millisecond), 1},
		{"earlier whole second", base.Add(500 * time.Millisecond), base, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := writeJSONL(t, dir, "proj", "sess-subsecond", []map[string]any{
				msg("user", "original rewrite marker", base.Format(time.RFC3339)),
			})
			setMtime := func(stamp time.Time) {
				t.Helper()
				if err := os.Chtimes(path, stamp, stamp); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if !info.ModTime().Equal(stamp) {
					t.Skipf("filesystem rounded mtime from %s to %s", stamp, info.ModTime())
				}
			}
			setMtime(tc.before)
			s := newTestStore(t, dir)
			if err := s.IngestAll(); err != nil {
				t.Fatal(err)
			}
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			writeLines(t, path, strings.Replace(string(original), "original", "modified", 1))
			setMtime(tc.after)
			if got := s.SourceDrift().Rewritten; got != tc.want {
				t.Errorf("same-size rewrite report count = %d, want %d", got, tc.want)
			}
			if got, err := s.ReconcileSourceState(base.Add(time.Minute)); got != tc.want || err != nil {
				t.Errorf("same-size rewrite reconciliation = %d, %v, want %d, nil", got, err, tc.want)
			}
			expectOnce(t, s, "original rewrite marker")
		})
	}
}

func TestSourceTagAdvancesItsTimestampOnClassChange(t *testing.T) {
	dir := t.TempDir()
	path := readerClaudeBatch.pathFor(t, dir)
	writeLines(t, path, readerClaudeBatch.line("source history must remain"))
	s := newTestStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 4, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	assertTag := func(stamp time.Time, class string, wantChanges int) {
		t.Helper()
		if n, err := s.ReconcileSourceState(stamp); n != wantChanges || err != nil {
			t.Fatalf("reconciled %d source tags, err %v, want %d", n, err, wantChanges)
		}
		var status, stateAt string
		if err := s.readDB.QueryRow(`SELECT source_status, source_state_at FROM session_meta
			WHERE session_id = 'sess-jsonl'`).Scan(&status, &stateAt); err != nil {
			t.Fatal(err)
		}
		if status != class+"="+stamp.Format(time.RFC3339) || stateAt != stamp.Format(time.RFC3339) {
			t.Fatalf("source status = %q, source_state_at = %q, want %s at %s", status, stateAt, class, stamp)
		}
	}
	assertTag(first, "truncated_at", 1)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	assertTag(first.Add(time.Hour), "deleted_at", 1)
	expectOnce(t, s, "source history must remain")
}

func TestIngestCursorRecordsFractionalMtime(t *testing.T) {
	dir := t.TempDir()
	path := readerClaudeBatch.pathFor(t, dir)
	writeLines(t, path, readerClaudeBatch.line("fractional mtime fixture"))
	stamp := time.Date(2026, 4, 1, 10, 0, 0, 250_000_000, time.UTC)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().Equal(stamp) {
		t.Skipf("filesystem rounded mtime from %s to %s", stamp, info.ModTime())
	}
	s := newTestStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := s.readDB.QueryRow(`SELECT recorded_mtime FROM ingest_state WHERE path = ?`, path).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if want := stamp.Format(time.RFC3339Nano); stored != want {
		t.Fatalf("cursor mtime = %q, want %q", stored, want)
	}
}

// TestSourceDrift covers 🎯T68.6 detection: a deleted source .jsonl is
// reported as "deleted" and a truncated one as "truncated", while
// intact sources produce no drift.
func TestSourceDrift(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()

	writeJSONL(t, dir, "proj", "sess-del", []map[string]any{
		msg("user", "to be deleted", now.Format(time.RFC3339)),
	})
	writeJSONL(t, dir, "proj", "sess-trunc", []map[string]any{
		msg("user", "to be truncated one", now.Format(time.RFC3339)),
		msg("assistant", "to be truncated two", now.Add(time.Second).Format(time.RFC3339)),
	})
	writeJSONL(t, dir, "proj", "sess-keep", []map[string]any{
		msg("user", "intact", now.Format(time.RFC3339)),
	})

	s := newTestStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatalf("IngestAll: %v", err)
	}

	// Intact corpus → no drift.
	if rep := s.SourceDrift(); rep.Deleted != 0 || rep.Truncated != 0 {
		t.Fatalf("expected no drift on intact corpus, got %+v", rep)
	}

	// Locate the two files under the project dir and mutate them.
	var delPath, truncPath string
	projDir := filepath.Join(dir, "proj")
	entries, _ := os.ReadDir(projDir)
	for _, e := range entries {
		p := filepath.Join(projDir, e.Name())
		switch {
		case strings.Contains(p, "sess-del"):
			delPath = p
		case strings.Contains(p, "sess-trunc"):
			truncPath = p
		}
	}
	if delPath == "" || truncPath == "" {
		t.Fatalf("could not locate ingested files in %s: %v", projDir, entries)
	}

	if err := os.Remove(delPath); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.Truncate(truncPath, 1); err != nil { // shrink below the ingested offset
		t.Fatalf("truncate: %v", err)
	}

	rep := s.SourceDrift()
	if rep.Deleted != 1 {
		t.Errorf("expected 1 deleted, got %d (%+v)", rep.Deleted, rep)
	}
	if rep.Truncated != 1 {
		t.Errorf("expected 1 truncated, got %d (%+v)", rep.Truncated, rep)
	}
}

// TestSourceDriftRewrite verifies the fingerprint cursor (🎯T68.6
// gate 1 second half): a source overwritten in place at the same byte
// count is detected as "rewritten" once the mtime moves past the
// recorded value.
func TestSourceDriftRewrite(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	writeJSONL(t, dir, "p", "sess-rew", []map[string]any{
		msg("user", "original content here yes", now.Format(time.RFC3339)),
	})

	s := newTestStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatalf("IngestAll: %v", err)
	}
	if rep := s.SourceDrift(); rep.Rewritten != 0 {
		t.Fatalf("expected no drift right after ingest, got %+v", rep)
	}

	// Locate the file the ingester wrote.
	projDir := filepath.Join(dir, "p")
	entries, _ := os.ReadDir(projDir)
	var path string
	for _, e := range entries {
		p := filepath.Join(projDir, e.Name())
		if strings.Contains(p, "sess-rew") {
			path = p
			break
		}
	}
	if path == "" {
		t.Fatalf("could not locate ingested file in %s", projDir)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	size := info.Size()

	// Overwrite with same-size different content, then push mtime
	// forward so the comparison against recorded_mtime sees movement
	// even on coarse-resolution filesystems.
	repl := make([]byte, size)
	for i := range repl {
		repl[i] = 'x'
	}
	if err := os.WriteFile(path, repl, 0o644); err != nil {
		t.Fatalf("overwrite: %v", err)
	}
	future := time.Now().Add(2 * time.Second).UTC()
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatalf("chtimes: %v", err)
	}

	rep := s.SourceDrift()
	if rep.Deleted != 0 || rep.Truncated != 0 {
		t.Errorf("expected only rewritten drift, got %+v", rep)
	}
	if rep.Rewritten != 1 {
		t.Errorf("expected rewritten=1, got %d (%+v)", rep.Rewritten, rep)
	}
}

// TestReconcileSourceState verifies the Law-2 reconciler tags
// session_meta with the current source state without removing rows,
// and is idempotent within a status class.
func TestReconcileSourceState(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()

	writeJSONL(t, dir, "proj", "sess-del", []map[string]any{
		msg("user", "to be deleted", now.Format(time.RFC3339)),
	})
	writeJSONL(t, dir, "proj", "sess-trunc", []map[string]any{
		msg("user", "to be truncated one", now.Format(time.RFC3339)),
		msg("assistant", "to be truncated two", now.Add(time.Second).Format(time.RFC3339)),
	})
	writeJSONL(t, dir, "proj", "sess-keep", []map[string]any{
		msg("user", "intact", now.Format(time.RFC3339)),
	})

	s := newTestStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatalf("IngestAll: %v", err)
	}

	// Find and mutate the source files.
	projDir := filepath.Join(dir, "proj")
	entries, _ := os.ReadDir(projDir)
	for _, e := range entries {
		p := filepath.Join(projDir, e.Name())
		switch {
		case strings.Contains(p, "sess-del"):
			if err := os.Remove(p); err != nil {
				t.Fatalf("remove: %v", err)
			}
		case strings.Contains(p, "sess-trunc"):
			if err := os.Truncate(p, 1); err != nil {
				t.Fatalf("truncate: %v", err)
			}
		}
	}

	tagged, err := s.ReconcileSourceState(now)
	if err != nil {
		t.Fatalf("ReconcileSourceState: %v", err)
	}
	if tagged != 2 {
		t.Errorf("expected 2 sessions tagged (deleted + truncated), got %d", tagged)
	}

	check := func(sessionID, wantClass string) {
		var status string
		err := s.writeDB.QueryRow(
			`SELECT source_status FROM session_meta WHERE session_id = ?`,
			sessionID).Scan(&status)
		if err == sql.ErrNoRows {
			status = "live" // no row → ingest never wrote metadata; effectively live
		} else if err != nil {
			t.Fatalf("read session_meta for %s: %v", sessionID, err)
		}
		if sourceStatusClass(status) != wantClass {
			t.Errorf("session %s: status class %q, want %q (full status=%q)",
				sessionID, sourceStatusClass(status), wantClass, status)
		}
	}
	check("sess-del", "deleted_at")
	check("sess-trunc", "truncated_at")
	check("sess-keep", "live")

	// Idempotent within class: a second pass with the same state must
	// tag zero sessions (no re-write of timestamps).
	if tagged2, err := s.ReconcileSourceState(now.Add(time.Minute)); err != nil {
		t.Fatalf("second reconcile: %v", err)
	} else if tagged2 != 0 {
		t.Errorf("expected idempotent second pass (0 updates), got %d", tagged2)
	}

	// Content rows survive: the deleted session's entries/messages are
	// retained under the durable-tier model. Spot-check the messages
	// table is non-empty for the deleted session.
	var count int
	if err := s.writeDB.QueryRow(
		`SELECT COUNT(*) FROM messages WHERE session_id = ?`, "sess-del").Scan(&count); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if count == 0 {
		t.Errorf("deleted session's content rows must be retained (Law 1: content is durable)")
	}
}

// TestReconcileSourceStateSkipsDeletedAndNonTranscripts verifies that once a
// transcript session is tagged deleted_at, subsequent passes do not re-stat
// its missing path, and non-transcript cursors (docs/skills) are never stat'd.
func TestReconcileSourceStateSkipsDeletedAndNonTranscripts(t *testing.T) {
	proj := t.TempDir()
	livePath := writeJSONL(t, proj, "p", "sess-live", []map[string]any{
		msg("user", "alive", "2026-06-01T10:00:00Z"),
	})
	delPath := writeJSONL(t, proj, "p", "sess-gone", []map[string]any{
		msg("user", "will be pruned", "2026-06-01T10:01:00Z"),
	})
	s := newTestStore(t, proj)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	// Seed a non-transcript cursor (e.g. a doc file) directly into ingest_state.
	docPath := filepath.Join(proj, "README.md")
	if _, err := s.writeDB.Exec(`INSERT INTO ingest_state (path, offset) VALUES (?, 100)`, docPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(delPath); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 6, 2, 12, 0, 0, 0, time.UTC)
	if tagged, err := s.ReconcileSourceState(now); err != nil || tagged != 1 {
		t.Fatalf("first pass: tagged=%d err=%v, want 1", tagged, err)
	}

	stated := map[string]int{}
	s.sourceStateStat = func(p string) (os.FileInfo, error) {
		stated[p]++
		return os.Stat(p)
	}
	t.Cleanup(func() { s.sourceStateStat = nil })

	if tagged, err := s.ReconcileSourceState(now.Add(15 * time.Minute)); err != nil || tagged != 0 {
		t.Fatalf("second pass: tagged=%d err=%v, want 0", tagged, err)
	}
	if stated[docPath] != 0 {
		t.Errorf("non-transcript doc path was stat'd %d times, want 0", stated[docPath])
	}
	if stated[delPath] != 0 {
		t.Errorf("already-deleted transcript was re-stat'd %d times, want 0", stated[delPath])
	}
	if stated[livePath] != 1 {
		t.Errorf("live transcript stat'd %d times, want 1", stated[livePath])
	}
}
