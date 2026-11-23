// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"os"
	"testing"
)

// TestOmpReplayIgnoresStampedModel: an Omp record first read in a batch
// without model context has no stamped model; replayed after a rotation
// with the model_change line in the batch it has one. The replay key must
// not depend on that, or the record is stored again under a mnemo-replay
// uuid (ingest-invariants-2026-11-22 D6).
func TestOmpReplayIgnoresStampedModel(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MNEMO_HOME", root)
	path := readerOmp.pathFor(t, root)
	model := `{"type":"model_change","id":"model1","model":"synthetic-model","timestamp":"2026-04-01T10:00:00Z"}` + "\n"
	first := readerOmp.line("synthetic omp prefix")
	tail := readerOmp.line("synthetic omp tail")
	writeLines(t, path, model+first)
	s := newReaderStore(t, readerOmp, root)
	readerOmp.prepare(t, s, root, path)
	readerOmp.ingest(t, s, path)
	writeLines(t, path, model+first+tail)
	readerOmp.ingest(t, s, path)
	if n := countText(t, s, "synthetic omp tail"); n != 1 {
		t.Fatalf("before rotation: tail stored %d times, want 1", n)
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	writeLines(t, path, model+first+tail)
	readerOmp.ingest(t, s, path)
	if n := countText(t, s, "synthetic omp tail"); n != 1 {
		t.Errorf("after rotation: identical record stored %d times, want 1", n)
	}
}
