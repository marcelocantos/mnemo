// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import "testing"

// TestOmpTailBatchKeepsHeader: a tail read starts past the session and
// model_change lines. Those lines are what give the batch its project and
// the model stamped onto later records. The same gap as Codex header
// recovery (ingest-invariants-2026-11-22 D5); 🎯T211 did not cover Omp.
func TestOmpTailBatchKeepsHeader(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MNEMO_HOME", root)
	path := readerOmp.pathFor(t, root)
	session := `{"type":"session","id":"s1","cwd":"/work/github.com/acme/webapp","timestamp":"2026-04-01T09:00:00Z"}` + "\n"
	model := `{"type":"model_change","id":"model1","model":"synthetic-model","timestamp":"2026-04-01T10:00:00Z"}` + "\n"
	first := readerOmp.line("synthetic omp prefix")
	writeLines(t, path, session+model+first)
	s := newReaderStore(t, readerOmp, root)
	readerOmp.prepare(t, s, root, path)
	readerOmp.ingest(t, s, path)

	var firstModel, firstProject string
	if err := s.readDB.QueryRow(`
		SELECT e.model, e.project FROM entries_v e
		JOIN messages_v m ON m.entry_id = e.id
		WHERE m.text LIKE ?`, "%synthetic omp prefix%").Scan(&firstModel, &firstProject); err != nil {
		t.Fatal(err)
	}

	tail := readerOmp.line("synthetic omp tail")
	writeLines(t, path, session+model+first+tail)
	readerOmp.ingest(t, s, path)

	var gotModel, gotProject string
	if err := s.readDB.QueryRow(`
		SELECT e.model, e.project FROM entries_v e
		JOIN messages_v m ON m.entry_id = e.id
		WHERE m.text LIKE ?`, "%synthetic omp tail%").Scan(&gotModel, &gotProject); err != nil {
		t.Fatal(err)
	}
	if gotModel != firstModel || gotModel != "synthetic-model" {
		t.Errorf("tail model = %q, first batch %q, want synthetic-model", gotModel, firstModel)
	}
	if gotProject != firstProject || gotProject == "omp" {
		t.Errorf("tail project = %q, first batch %q, want the session cwd's project", gotProject, firstProject)
	}
}
