// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"strings"
	"testing"
)

// Regression tests for ingest-invariants-2026-11-22 D5: a Codex tail
// batch (a read that starts past the header) keeps the attributes the
// header lines give the session — the subagent flag from session_meta and
// the model from the latest turn_context.

func TestCodexTailBatchKeepsModel(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MNEMO_HOME", root)
	path := readerCodex.pathFor(t, root)
	first := `{"timestamp":"2026-04-01T10:00:00Z","type":"turn_context","payload":{"model":"synthetic-model"}}` + "\n"
	writeLines(t, path, first)
	s := newReaderStore(t, readerCodex, root)
	readerCodex.prepare(t, s, root, path)
	readerCodex.ingest(t, s, path)
	// A long turn between the turn_context and the tail batch.
	filler := strings.Repeat(readerCodex.line(strings.Repeat("x", 4000)), 40)
	writeLines(t, path, first+filler)
	readerCodex.ingest(t, s, path)

	var off int64
	if err := s.readDB.QueryRow(
		`SELECT offset FROM ingest_state WHERE path = ?`, path).Scan(&off); err != nil {
		t.Fatal(err)
	}
	headerEnd := int64(len(first))
	if off <= headerEnd {
		t.Fatalf("offset %d has not passed the header (%d)", off, headerEnd)
	}
	writeLines(t, path, first+filler+readerCodex.line("synthetic model tail"))
	// The tail batch starts at the stored cursor, past turn_context.
	// Recovery has to read the header that is no longer in this slice (🎯T259).
	pf, err := parseCodexFile(path, off)
	if err != nil {
		t.Fatal(err)
	}
	var tailRaw string
	for _, e := range pf.entries {
		if strings.Contains(string(e.raw), "synthetic model tail") {
			tailRaw = string(e.raw)
		}
	}
	if !strings.Contains(tailRaw, "synthetic-model") {
		t.Fatalf("tail parse lost the header model: %s", tailRaw)
	}
	readerCodex.ingest(t, s, path)

	rows, err := s.readDB.Query(`SELECT model FROM entries_v WHERE session_id = ?`, codexSessionID(path))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var model sql.NullString
		if err := rows.Scan(&model); err != nil {
			t.Fatal(err)
		}
		n++
		if model.String != "synthetic-model" {
			t.Errorf("entry stored with model %q, want synthetic-model", model.String)
		}
	}
	if n != 41 {
		t.Errorf("stored %d entries, want 41", n)
	}
}

func TestCodexHeaderOnlyBatchKeepsSubagent(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MNEMO_HOME", root)
	path := readerCodex.pathFor(t, root)
	first := `{"timestamp":"2026-04-01T10:00:00Z","type":"session_meta","payload":{"id":"` +
		codexSessionID(path) + `","cwd":"/work/repo","source":{"subagent":"spawn"}}}` + "\n"
	writeLines(t, path, first)
	s := newReaderStore(t, readerCodex, root)
	readerCodex.prepare(t, s, root, path)
	readerCodex.ingest(t, s, path)
	writeLines(t, path, first+readerCodex.line("synthetic subagent response"))
	readerCodex.ingest(t, s, path)
	var got string
	if err := s.readDB.QueryRow(`SELECT session_type FROM session_summary WHERE session_id = ?`,
		codexSessionID(path)).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != "subagent" {
		t.Errorf("header-only first batch: session_type=%s, want subagent", got)
	}
}
