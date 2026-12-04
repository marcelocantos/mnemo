// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"os"
	"strings"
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
	const modelFmt = `{"type":"model_change","id":"model1","model":"%s","timestamp":"2026-04-01T10:00:00Z"}` + "\n"
	first := readerOmp.line("synthetic omp prefix")
	tail := readerOmp.line("synthetic omp tail")
	// model-one then model-two: the stamp changes, the record does not.
	// A replay key that includes message.model stores the line again (🎯T258).
	writeLines(t, path, fmt.Sprintf(modelFmt, "model-one")+first+tail)
	s := newReaderStore(t, readerOmp, root)
	readerOmp.prepare(t, s, root, path)
	readerOmp.ingest(t, s, path)

	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	writeLines(t, path, fmt.Sprintf(modelFmt, "model-two")+first+tail)
	readerOmp.ingest(t, s, path)

	expectOnce(t, s, "synthetic omp tail")
	var n int
	var uuid, raw string
	err := s.readDB.QueryRow(`
		SELECT count(*), e.uuid, e.raw FROM entries_v e
		JOIN messages_v m ON m.entry_id = e.id
		WHERE m.text LIKE ?`, "%synthetic omp tail%").Scan(&n, &uuid, &raw)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("tail rows = %d, want 1", n)
	}
	if strings.HasPrefix(uuid, replayUUIDPrefix) {
		t.Fatalf("replay allocated %s", uuid)
	}
	// First writer wins: the stamp is not part of identity, and the row is
	// not rewritten when a later batch stamps a different model.
	if !strings.Contains(raw, `"model":"model-one"`) {
		t.Fatalf("stored raw = %s", raw)
	}
	k1, _, _, err := replayRecord(`{"id":"same","message":{"model":"model-one","role":"user"}}`, "omp")
	if err != nil {
		t.Fatal(err)
	}
	k2, _, _, err := replayRecord(`{"id":"same","message":{"model":"model-two","role":"user"}}`, "omp")
	if err != nil {
		t.Fatal(err)
	}
	if k1 != k2 {
		t.Fatal("stamped model changed the replay key")
	}
}
