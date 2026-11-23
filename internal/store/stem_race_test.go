// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"strings"
	"testing"
)

// Regression tests for ingest-invariants-2026-11-22 D9: the stem backfill
// reads a batch on the read pool and writes it later. A row deleted or
// flipped to noise in between must not be written into the stemmed index.

func TestStemBackfillSkipsRowDeletedAfterRead(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	root := t.TempDir()
	path := writeJSONL(t, root, "project", "victim-session", []map[string]any{msg("user", "lostneedle", "2026-11-21T00:00:00Z")})
	s := newTestStore(t, root)
	if err := s.ingestFile(path); err != nil {
		t.Fatal(err)
	}
	var victim int64
	if err := s.readDB.QueryRow("SELECT id FROM entries WHERE session_id = ?", "victim-session").Scan(&victim); err != nil {
		t.Fatal(err)
	}
	live := insertPlain(t, s, "live-session", "project", "lostneedle "+strings.Repeat("padding ", 100))
	// Rows predating the porter migration: legacy postings, no stem rows.
	mustExec(t, s, `INSERT INTO messages_fts_stem(messages_fts_stem, rowid, text, role, project, session_id) `+
		`SELECT 'delete', id, mnemo_text(text, text_z), role, project, session_id FROM messages`)
	mustExec(t, s, `UPDATE fts_stem_progress SET status='running',marker_rowid=?,initial_marker=? WHERE corpus='message'`, live+1, live+1)
	job := stemJobs()[0]
	recs, err := s.readStemBatch(context.Background(), job, live+1, 10)
	if err != nil || len(recs) != 2 {
		t.Fatalf("recs=%d err=%v", len(recs), err)
	}
	if _, _, err := s.dedupeDeleteBatch(context.Background(), []int64{victim}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := s.writeStemBatch(context.Background(), job, recs); err != nil {
		t.Fatal(err)
	}
	if err := s.markStemComplete(context.Background(), "message"); err != nil {
		t.Fatal(err)
	}
	if n := ftsCount(t, s, "messages_fts_stem", "lostneedle"); n != 1 {
		t.Errorf("stem index holds %d postings for lostneedle, want 1 (the live row)", n)
	}
	got, err := s.Search("lostneedle", 1, "all", "", 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || int64(got[0].MessageID) != live {
		t.Errorf("limit-1 search returned %+v, want the committed row %d", got, live)
	}
}

func TestStemBackfillSkipsRowFlippedToNoiseAfterRead(t *testing.T) {
	t.Setenv("MNEMO_HOME", t.TempDir())
	s := newTestStore(t, t.TempDir())
	id := insertPlain(t, s, "noise-session", "project", "echoneedle old tool result")
	mustExec(t, s, `INSERT INTO messages_fts_stem(messages_fts_stem, rowid, text, role, project, session_id) `+
		`SELECT 'delete', id, mnemo_text(text, text_z), role, project, session_id FROM messages WHERE id = ?`, id)
	mustExec(t, s, `UPDATE messages SET content_type='tool_use',tool_name='mnemo_search' WHERE id=?`, id)
	mustExec(t, s, `UPDATE fts_stem_progress SET status='running',marker_rowid=?,initial_marker=? WHERE corpus='message'`, id+1, id+1)
	job := stemJobs()[0]
	recs, err := s.readStemBatch(context.Background(), job, id+1, 10)
	if err != nil || len(recs) != 1 {
		t.Fatalf("read batch len=%d err=%v", len(recs), err)
	}
	flipped, err := s.SelfNoiseBackfill(context.Background())
	if err != nil || flipped.ToolUses != 1 {
		t.Fatalf("flip=%+v err=%v", flipped, err)
	}
	if _, _, _, err := s.writeStemBatch(context.Background(), job, recs); err != nil {
		t.Fatal(err)
	}
	if err := s.markStemComplete(context.Background(), "message"); err != nil {
		t.Fatal(err)
	}
	if n := ftsCount(t, s, "messages_fts_stem", "echoneedle"); n != 0 {
		t.Errorf("noise row written into the stem index (%d postings)", n)
	}
	got, err := s.Search("echoneedle", 10, "all", "", 0, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("noise row returned by search: %+v", got)
	}
}
