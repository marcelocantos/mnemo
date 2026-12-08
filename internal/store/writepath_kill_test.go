// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package store

import (
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// writePathKillAtLine is inside the open ingest transaction. The commit
// check runs only every ingestLineCheckInterval lines, so a kill here is
// still the current file: nothing in that file is committed, and the
// segment and decision commits that follow the file have not run.
const writePathKillAtLine = 40

func TestWritePathKillMidFile(t *testing.T) {
	if os.Getenv("MNEMO_WRITEPATH_KILL_CHILD") == "1" {
		writePathKillChild()
		return
	}
	if writePathKillAtLine >= ingestLineCheckInterval {
		t.Fatalf("kill at line %d is past the %d-line commit check; it would not be mid-file",
			writePathKillAtLine, ingestLineCheckInterval)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if root == home || strings.Contains(root, filepath.Join(home, ".mnemo")) {
		t.Fatalf("temp home %s collides with the real store", root)
	}
	t.Setenv("MNEMO_HOME", root)

	cmd := exec.Command(os.Args[0], "-test.run=^TestWritePathKillMidFile$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(),
		"MNEMO_WRITEPATH_KILL_CHILD=1",
		fmt.Sprintf("MNEMO_WRITEPATH_KILL_LINE=%d", writePathKillAtLine),
		"MNEMO_WRITEPATH_KILL_ROOT="+root,
		"MNEMO_HOME="+root,
	)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatalf("child did not start: %v\n%s", err, out)
	}
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("child did not die by SIGKILL (err=%v state=%v)\n%s", err, cmd.ProcessState, out)
	}
	marker := filepath.Join(root, "file1-committed")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("child died before the first file committed: %v", err)
	}

	dbPath := filepath.Join(root, "mnemo.db")
	projectDir := filepath.Join(root, "projects")
	committed := filepath.Join(projectDir, "lens-text", "lens-text-00.jsonl")
	killed := filepath.Join(projectDir, "lens-text", "lens-text-01.jsonl")

	s, err := New(dbPath, projectDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AwaitStartup()

	// The committed file is whole. The killed file, including the
	// segment and decision commits that would have followed it, is absent.
	assertSessionLines(t, s, "lens-text-00", lensTextLines)
	assertSessionLines(t, s, "lens-text-01", 0)
	assertFollowers(t, s, "lens-text-00", true)
	assertFollowers(t, s, "lens-text-01", false)
	assertCursor(t, s, committed, true)
	assertCursor(t, s, killed, false)

	// Restart continues: the committed lines stay once, the killed file lands once.
	if err := s.ingestFile(committed); err != nil {
		t.Fatal(err)
	}
	if err := s.ingestFile(killed); err != nil {
		t.Fatal(err)
	}
	assertSessionLines(t, s, "lens-text-00", lensTextLines)
	assertSessionLines(t, s, "lens-text-01", lensTextLines)
	assertNoDuplicateEntries(t, s)
	assertFollowers(t, s, "lens-text-00", true)
	assertFollowers(t, s, "lens-text-01", true)
}

func writePathKillChild() {
	root := os.Getenv("MNEMO_WRITEPATH_KILL_ROOT")
	if root == "" {
		fmt.Fprintln(os.Stderr, "MNEMO_WRITEPATH_KILL_ROOT is empty")
		os.Exit(2)
	}
	if err := os.Setenv("MNEMO_HOME", root); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	projectDir := filepath.Join(root, "projects")
	textDir := filepath.Join(projectDir, "lens-text")
	if err := os.MkdirAll(textDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	committed := filepath.Join(textDir, "lens-text-00.jsonl")
	killed := filepath.Join(textDir, "lens-text-01.jsonl")
	if _, err := writeTextSession(committed, 0); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if _, err := writeTextSession(killed, 1); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	dbPath := filepath.Join(root, "mnemo.db")
	s, err := New(dbPath, projectDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	s.AwaitStartup()
	if err := s.ingestFile(committed); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if err := os.WriteFile(filepath.Join(root, "file1-committed"), []byte(committed), 0o644); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	killLine := writePathKillAtLine
	if v := os.Getenv("MNEMO_WRITEPATH_KILL_LINE"); v != "" {
		if _, err := fmt.Sscanf(v, "%d", &killLine); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
	}
	if os.Getenv("MNEMO_WRITEPATH_KILL_EVERY_CHECKPOINT") == "1" {
		ingestCommitInterval = 0
	}
	testAfterJSONLLine = func(path string, lines int) {
		if path == killed && lines == killLine {
			p, err := os.FindProcess(os.Getpid())
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			_ = p.Kill()
			time.Sleep(30 * time.Second)
			os.Exit(3)
		}
	}
	if err := s.ingestFile(killed); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	fmt.Fprintln(os.Stderr, "ingest of the killed file returned; SIGKILL did not fire")
	os.Exit(4)
}

func assertSessionLines(t *testing.T, s *Store, session string, want int) {
	t.Helper()
	var entries, messages int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM entries_v WHERE session_id = ?`, session).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM messages_v WHERE session_id = ?`, session).Scan(&messages); err != nil {
		t.Fatal(err)
	}
	if entries != want || messages != want {
		t.Fatalf("session %s entries=%d messages=%d, want %d", session, entries, messages, want)
	}
	if want == 0 {
		return
	}
	rows, err := s.readDB.Query(`SELECT uuid FROM entries_v WHERE session_id = ?`, session)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]struct{}{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		if _, dup := got[id]; dup {
			t.Fatalf("session %s duplicate uuid %s", session, id)
		}
		got[id] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	sessionN := 0
	if session == "lens-text-01" {
		sessionN = 1
	}
	for i := 0; i < want; i++ {
		id := fmt.Sprintf("text-%02d-%04d", sessionN, i)
		if _, ok := got[id]; !ok {
			t.Fatalf("session %s missing committed line %s", session, id)
		}
	}
}

func assertFollowers(t *testing.T, s *Store, session string, want bool) {
	t.Helper()
	var decisions, segments, segState int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM decision_scan_state WHERE session_id = ?`, session).Scan(&decisions); err != nil {
		t.Fatal(err)
	}
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM topic_segments WHERE session_id = ?`, session).Scan(&segments); err != nil {
		t.Fatal(err)
	}
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM segment_scan_state WHERE session_id = ?`, session).Scan(&segState); err != nil {
		t.Fatal(err)
	}
	got := decisions > 0 && segState > 0 && segments > 0
	if got != want {
		t.Fatalf("session %s followers decision_scan=%d segment_scan=%d topic_segments=%d, want present=%v",
			session, decisions, segState, segments, want)
	}
}

func assertCursor(t *testing.T, s *Store, path string, want bool) {
	t.Helper()
	var off int64
	err := s.readDB.QueryRow(`SELECT offset FROM ingest_state WHERE path = ?`, path).Scan(&off)
	if want {
		if err != nil {
			t.Fatalf("cursor for %s: %v", path, err)
		}
		info, statErr := os.Stat(path)
		if statErr != nil {
			t.Fatal(statErr)
		}
		if off != info.Size() {
			t.Fatalf("cursor for %s = %d, want file size %d", path, off, info.Size())
		}
		return
	}
	if err == nil {
		t.Fatalf("killed file %s has a committed cursor at %d", path, off)
	}
	if err != sql.ErrNoRows {
		t.Fatal(err)
	}
}

func assertNoDuplicateEntries(t *testing.T, s *Store) {
	t.Helper()
	var n int
	err := s.readDB.QueryRow(`
		SELECT COUNT(*) FROM (
			SELECT uuid FROM entries_v GROUP BY uuid HAVING COUNT(*) > 1
		)`).Scan(&n)
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("%d uuids are duplicated", n)
	}
}

// writePathKillAfterCommitLine is past the first commit checkpoint
// (line ingestLineCheckInterval) and before the second.
func writePathKillAfterCommitLine() int { return ingestLineCheckInterval + 25 }

// TestWritePathKillAfterMidStreamCommit kills the process after a
// mid-file commit (interval forced to zero so the checkpoint commits).
// The committed prefix must survive once, the uncommitted tail must be
// absent, and the restart must finish the file with no duplicate row and
// no missing line.
func TestWritePathKillAfterMidStreamCommit(t *testing.T) {
	if os.Getenv("MNEMO_WRITEPATH_KILL_CHILD") == "1" {
		writePathKillChild()
		return
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if root == home || strings.Contains(root, filepath.Join(home, ".mnemo")) {
		t.Fatalf("temp home %s collides with the real store", root)
	}
	t.Setenv("MNEMO_HOME", root)

	cmd := exec.Command(os.Args[0], "-test.run=^TestWritePathKillAfterMidStreamCommit$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(),
		"MNEMO_WRITEPATH_KILL_CHILD=1",
		fmt.Sprintf("MNEMO_WRITEPATH_KILL_LINE=%d", writePathKillAfterCommitLine()),
		"MNEMO_WRITEPATH_KILL_EVERY_CHECKPOINT=1",
		"MNEMO_WRITEPATH_KILL_ROOT="+root,
		"MNEMO_HOME="+root,
	)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatalf("child did not start: %v\n%s", err, out)
	}
	status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("child did not die by SIGKILL (err=%v state=%v)\n%s", err, cmd.ProcessState, out)
	}
	if _, err := os.Stat(filepath.Join(root, "file1-committed")); err != nil {
		t.Fatalf("child died before the first file committed: %v", err)
	}

	projectDir := filepath.Join(root, "projects")
	committed := filepath.Join(projectDir, "lens-text", "lens-text-00.jsonl")
	killed := filepath.Join(projectDir, "lens-text", "lens-text-01.jsonl")
	s, err := New(filepath.Join(root, "mnemo.db"), projectDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AwaitStartup()

	// The first file is whole. The killed file holds exactly the lines
	// before the checkpoint; the 25 lines after it, and the segment and
	// decision commits that follow the file, are gone.
	assertSessionLines(t, s, "lens-text-00", lensTextLines)
	assertSessionLines(t, s, "lens-text-01", ingestLineCheckInterval)
	assertFollowers(t, s, "lens-text-01", false)
	var off int64
	if err := s.readDB.QueryRow(`SELECT offset FROM ingest_state WHERE path = ?`, killed).Scan(&off); err != nil {
		t.Fatalf("killed file has no mid-stream cursor: %v", err)
	}
	if info, err := os.Stat(killed); err != nil || off <= 0 || off >= info.Size() {
		t.Fatalf("mid-stream cursor %d, want inside (0, %d) (stat err %v)", off, info.Size(), err)
	}

	// Restart resumes from the cursor: the prefix stays once, the tail lands once.
	if err := s.ingestFile(committed); err != nil {
		t.Fatal(err)
	}
	if err := s.ingestFile(killed); err != nil {
		t.Fatal(err)
	}
	assertSessionLines(t, s, "lens-text-00", lensTextLines)
	assertSessionLines(t, s, "lens-text-01", lensTextLines)
	assertNoDuplicateEntries(t, s)
	assertFollowers(t, s, "lens-text-01", true)
}
