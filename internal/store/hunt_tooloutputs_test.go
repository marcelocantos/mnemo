// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHuntSidecarArrivingLaterIsNeverIndexed(t *testing.T) {
	isolateConfig(t)
	projectDir := t.TempDir()
	dir := sidecarDir(t)
	body := bigBody("zqxlatehuntneedle")
	missing := filepath.Join(dir, "tu-late.txt")
	nonePath := filepath.Join(dir, "tu-none.txt")
	s := newTestStore(t, projectDir)
	p := writeJSONL(t, projectDir, "proj", "sess-late", []map[string]any{
		msg("user", "run it", "2026-04-01T10:00:00Z"),
		toolUseMsg("2026-04-01T10:00:01Z", "Bash", "tu-late", map[string]any{"command": "make"}),
		previewEntry("2026-04-01T10:00:02Z", "tu-late", previewFor(missing, body),
			map[string]any{"stdout": "only the short leaf", "persistedOutputPath": missing}),
		toolUseMsg("2026-04-01T10:00:03Z", "Bash", "tu-none", map[string]any{"command": "true"}),
		previewEntry("2026-04-01T10:00:04Z", "tu-none", previewFor(nonePath, body),
			map[string]any{"persistedOutputPath": nonePath}),
	})
	if err := s.ingestFile(p); err != nil {
		t.Fatal(err)
	}
	writeSidecar(t, dir, "tu-late.txt", body)
	writeSidecar(t, dir, "tu-none.txt", body)
	if _, err := s.ToolOutputBackfill(context.Background()); err != nil {
		t.Fatal(err)
	}
	lateSrc, lateLen, _ := toolOutputRow(t, s, "tu-late")
	noneSrc, noneLen, _ := toolOutputRow(t, s, "tu-none")
	hits := toolOutputHits(t, s, "zqxlatehuntneedle", UnifiedOpts{})
	if lateSrc != ToolOutputSourceSidecar || noneSrc != ToolOutputSourceSidecar || len(hits) != 2 {
		t.Fatalf("sidecar still not stored after it appeared: late=%s/%d none=%s/%d hits=%d",
			lateSrc, lateLen, noneSrc, noneLen, len(hits))
	}
}

func TestHuntSidecarRetryThroughWatcher(t *testing.T) {
	isolateConfig(t)
	saved := toolOutputRetryInterval
	toolOutputRetryInterval = time.Second
	defer func() { toolOutputRetryInterval = saved }()
	project := t.TempDir()
	dir := sidecarDir(t)
	body := bigBody("zqxwatchlate")
	path := filepath.Join(dir, "late-watch.txt")
	s := newTestStore(t, project)
	// A known fallback needs no historical phrase match. The metadata
	// identifies the sidecar even without the English preview sentence.
	transcript := writeJSONL(t, project, "proj", "late-watch", []map[string]any{
		previewEntry("2026-04-01T10:00:00Z", "late-watch", persistedOutputTag+"\nPreview only\n</persisted-output>", map[string]any{"stdout": "zqxfallbackonly", "persistedOutputPath": path}),
	})
	if err := s.ingestFile(transcript); err != nil {
		t.Fatal(err)
	}
	var beforeID int64
	if err := s.readDB.QueryRow(`SELECT id FROM tool_outputs WHERE tool_use_id = 'late-watch'`).Scan(&beforeID); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- s.Watch(ctx) }()
	defer func() {
		cancel()
		if err := <-stopped; err != nil && err != context.Canceled {
			t.Error(err)
		}
	}()
	writeSidecar(t, dir, "late-watch.txt", body)
	deadline := time.Now().Add(10 * time.Second)
	for {
		source, _, _ := toolOutputRow(t, s, "late-watch")
		if source == ToolOutputSourceSidecar {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("watcher did not retry late sidecar")
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, index := range []string{"tool_outputs_fts", "tool_outputs_fts_stem"} {
		var oldHits, newHits int
		if err := s.readDB.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s MATCH 'zqxfallbackonly'`, index, index)).Scan(&oldHits); err != nil {
			t.Fatal(err)
		}
		if err := s.readDB.QueryRow(fmt.Sprintf(`SELECT COUNT(*) FROM %s WHERE %s MATCH 'zqxwatchlate'`, index, index)).Scan(&newHits); err != nil {
			t.Fatal(err)
		}
		if oldHits != 0 || newHits != 1 {
			t.Fatalf("%s old=%d new=%d", index, oldHits, newHits)
		}
	}
	var afterID int64
	if err := s.readDB.QueryRow(`SELECT id FROM tool_outputs WHERE tool_use_id = 'late-watch'`).Scan(&afterID); err != nil {
		t.Fatal(err)
	}
	if beforeID != afterID {
		t.Fatal("sidecar upgrade changed row id")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	again, err := s.ToolOutputBackfill(ctx)
	if err != nil || again.Total() != 0 {
		t.Fatalf("downgraded sidecar: %+v %v", again, err)
	}
}
