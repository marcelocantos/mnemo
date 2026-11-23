// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"os"
	"testing"
	"time"
)

// Regression tests for ingest-invariants-2026-11-22 D7: an untimed line
// takes the last timestamp before it, and a tail read (one that starts
// past that timestamp) must stamp it the same as a read from byte 0, not
// with the file's mtime.

func TestCursorTailTimestampMatchesFullRead(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MNEMO_HOME", root)
	t.Setenv("CURSOR_HOME", root)
	path := readerCursor.pathFor(t, root)
	first := `{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>2026-04-01T10:00:00Z</timestamp><user_query>synthetic earlier question</user_query>"}]}}` + "\n"
	tail := `{"role":"assistant","message":{"content":[{"type":"text","text":"synthetic later answer"}]}}` + "\n"
	writeLines(t, path, first+tail)
	later := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	full, err := parseCursorFile(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := parseCursorFile(path, int64(len(first)))
	if err != nil {
		t.Fatal(err)
	}
	if len(full.messages) != 2 || len(resumed.messages) != 1 {
		t.Fatalf("fixture did not parse: full=%d tail=%d", len(full.messages), len(resumed.messages))
	}
	if got, want := resumed.messages[0].timestamp, full.messages[1].timestamp; got != want || want != "2026-04-01T10:00:00Z" {
		t.Errorf("tail stamped the answer %s, full read %s, want 2026-04-01T10:00:00Z", got, want)
	}
}

func TestOmpTailTimestampMatchesFullRead(t *testing.T) {
	root := t.TempDir()
	path := readerOmp.pathFor(t, root)
	first := readerOmp.line("synthetic timed question")
	tail := `{"type":"message","id":"m-untimed","message":{"role":"assistant","content":[{"type":"text","text":"synthetic untimed answer"}]}}` + "\n"
	writeLines(t, path, first+tail)
	later := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	full, err := parseOmpFile(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := parseOmpFile(path, int64(len(first)))
	if err != nil {
		t.Fatal(err)
	}
	if len(full.entries) != 2 || len(resumed.entries) != 1 {
		t.Fatalf("fixture did not parse: full=%d tail=%d", len(full.entries), len(resumed.entries))
	}
	if got, want := resumed.entries[0].timestamp, full.entries[1].timestamp; got != want || want != "2026-04-01T10:00:00Z" {
		t.Errorf("tail stamped the answer %s, full read %s, want 2026-04-01T10:00:00Z", got, want)
	}
}

// TestLastLineBeforeHonoursLookback: the search stops at its bound and
// never returns the fragment of a line cut by the window's start.
func TestLastLineBeforeHonoursLookback(t *testing.T) {
	path := t.TempDir() + "/f.jsonl"
	body := "target-early\n" + "xxxxxxxxxxxxxxxxxxxx\n" + "target-late\n" + "plain\n"
	writeLines(t, path, body)
	isTarget := func(l []byte) bool { return len(l) >= 6 && string(l[:6]) == "target" }
	if got := lastLineBefore(path, int64(len(body)), int64(len(body)), isTarget); string(got) != "target-late" {
		t.Errorf("full lookback found %q, want target-late", got)
	}
	short := int64(len("target-late\n" + "plain\n"))
	if got := lastLineBefore(path, int64(len(body)), short-2, isTarget); got != nil {
		t.Errorf("lookback inside target-late found %q, want nothing", got)
	}
	upTo := int64(len("target-early\n" + "xxxxxxxxxxxxxxxxxxxx\n"))
	if got := lastLineBefore(path, upTo, upTo, isTarget); string(got) != "target-early" {
		t.Errorf("search below offset found %q, want target-early", got)
	}
}
