// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// TestCharacteriseCompressionPhases is the 🎯T281 ratchet for the
// compression backfill phase. It drives compressBackfillCycle and
// records the published snapshot. 🎯T284 moved two cells: "cell complete
// while active" no longer publishes complete, and "cell forceDisabled
// during running" publishes disabled on the next snapshot.
func TestCharacteriseCompressionPhases(t *testing.T) {
	isolateConfig(t)
	s := newTestStore(t, t.TempDir())

	snap := s.CompressWorkerStatus()
	if snap.Phase != CompressPhaseIdle || snap.Reason != "" {
		t.Fatalf("cell idle: phase=%q reason=%q, want idle and empty", snap.Phase, snap.Reason)
	}

	s.codec.ready.Store(false)
	t.Cleanup(func() { s.codec.ready.Store(true) })
	s.compressBackfillCycle(context.Background())
	snap = s.CompressWorkerStatus()
	if snap.Phase != CompressPhaseThrottled || snap.Reason != "compression schema not ready" {
		t.Fatalf("cell throttled schema: phase=%q reason=%q", snap.Phase, snap.Reason)
	}
	s.codec.ready.Store(true)

	s.compressBackfillCycle(context.Background())
	snap = s.CompressWorkerStatus()
	if snap.Phase != CompressPhaseComplete || snap.Reason != "no compressible plain rows" {
		t.Fatalf("cell complete: phase=%q reason=%q", snap.Phase, snap.Reason)
	}

	if _, err := s.writeDB.Exec(`UPDATE compression_gc SET done = 0 WHERE family = ?`, entriesFieldsFamily); err != nil {
		t.Fatal(err)
	}
	s.compressBackfillCycle(context.Background())
	snap = s.CompressWorkerStatus()
	if snap.Phase != CompressPhaseThrottled || snap.Reason != "entries.fields materialisation still running" {
		t.Fatalf("cell throttled entries: phase=%q reason=%q", snap.Phase, snap.Reason)
	}
	if _, err := s.writeDB.Exec(`UPDATE compression_gc SET done = 1 WHERE family = ?`, entriesFieldsFamily); err != nil {
		t.Fatal(err)
	}

	seedLegacyMessages(t, s, 8)
	measureAllFamilies(t, s)
	if !s.backfill.start(FamilyMessagesText) {
		t.Fatal("could not hold the messages backfill")
	}
	s.compressBackfillCycle(context.Background())
	snap = s.CompressWorkerStatus()
	if snap.Phase != CompressPhaseRunning || snap.Reason != "packing historical rows" || !s.backfill.running(FamilyMessagesText) {
		t.Fatalf("cell running: phase=%q reason=%q active=%v", snap.Phase, snap.Reason, s.backfill.running(FamilyMessagesText))
	}

	// setPhase(complete) does not look at active. The published snapshot
	// must not say complete while the family is still held (🎯T284).
	s.backfill.setPhase(CompressPhaseComplete, "no compressible plain rows")
	snap = s.CompressWorkerStatus()
	if snap.Phase != CompressPhaseRunning || snap.Reason != "no compressible plain rows" || !s.backfill.running(FamilyMessagesText) {
		t.Fatalf("cell complete while active: phase=%q reason=%q active=%v, want running while the family is held", snap.Phase, snap.Reason, s.backfill.running(FamilyMessagesText))
	}

	// disableAutoBackfillForTest sets forceDisabled. The next published
	// snapshot is disabled, without waiting for the next cycle (🎯T284).
	s.backfill.setPhase(CompressPhaseRunning, "packing historical rows")
	s.disableAutoBackfillForTest()
	snap = s.CompressWorkerStatus()
	if snap.Phase != CompressPhaseDisabled || snap.Reason != "compression.auto_backfill=false" {
		t.Fatalf("cell forceDisabled during running: phase=%q reason=%q, want disabled on the next published snapshot", snap.Phase, snap.Reason)
	}
	s.compressBackfillCycle(context.Background())
	snap = s.CompressWorkerStatus()
	if snap.Phase != CompressPhaseDisabled || snap.Reason != "compression.auto_backfill=false" {
		t.Fatalf("cell disabled: phase=%q reason=%q", snap.Phase, snap.Reason)
	}
}

// TestCompressPhaseStringsStayAtFive locks the five phase constants.
func TestCompressPhaseStringsStayAtFive(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "compress.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for _, name := range vs.Names {
				if len(name.Name) >= len("CompressPhase") && name.Name[:len("CompressPhase")] == "CompressPhase" {
					lit, ok := vs.Values[0].(*ast.BasicLit)
					if !ok {
						t.Fatalf("%s is not a string literal", name.Name)
					}
					got = append(got, lit.Value)
				}
			}
		}
	}
	want := []string{`"disabled"`, `"throttled"`, `"running"`, `"complete"`, `"idle"`}
	if len(got) != len(want) {
		t.Fatalf("compress phase strings = %d (%v), want 5 %v", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("compress phase[%d] = %s, want %s", i, got[i], want[i])
		}
	}
}

// TestCharacteriseImageClaim is the image-description claim ratchet.
// A row left at error='claiming' is not selected again, however old
// its timestamp is. That is the unreclaimed claim the record describes.
// A claim released because description was turned off, and a claim
// replaced when claude returns, are the other two transitions.
func TestCharacteriseImageClaim(t *testing.T) {
	home := t.TempDir()
	t.Setenv(MnemoHomeEnv, home)
	if err := os.MkdirAll(filepath.Join(home, ".mnemo"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newTestStore(t, t.TempDir())

	fresh, err := storeImage(s.writeDB, []byte("fixture-image"), "image/png", "")
	if err != nil {
		t.Fatal(err)
	}
	batch, err := claimPendingBatch(s.writeDB, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 1 || batch[0].id != fresh {
		t.Fatalf("cell first claim: batch=%v, want [%d]", batchIDs(batch), fresh)
	}
	if got := descriptionError(t, s, fresh); got != "claiming" {
		t.Fatalf("cell first claim: error=%q, want claiming", got)
	}

	again, err := claimPendingBatch(s.writeDB, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(again) != 0 {
		t.Fatalf("cell second claim: batch=%v, want none", batchIDs(again))
	}
	if got := descriptionError(t, s, fresh); got != "claiming" {
		t.Fatalf("cell second claim: error=%q, want claiming still", got)
	}

	stale, err := storeImage(s.writeDB, []byte("old-image"), "image/png", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.writeDB.Exec(`
		INSERT INTO image_descriptions (image_id, name, description, model, error, created_at)
		VALUES (?, '', '', ?, 'claiming', '2000-01-01 00:00:00')`, stale, describerModelLabel); err != nil {
		t.Fatal(err)
	}
	old, err := claimPendingBatch(s.writeDB, 4)
	if err != nil {
		t.Fatal(err)
	}
	if len(old) != 0 {
		t.Fatalf("cell stale claiming: batch=%v, want none", batchIDs(old))
	}
	if got := descriptionError(t, s, stale); got != "claiming" {
		t.Fatalf("cell stale claiming: error=%q, want claiming", got)
	}

	writeImageConfig(t, home, true)
	describeBatchAndStore(s.writeDB, []pendingImage{{id: fresh}})
	if n := descriptionCount(t, s, fresh); n != 0 {
		t.Fatalf("cell release when disabled: rows=%d, want 0", n)
	}

	bin := buildExitClaude(t)
	t.Setenv("PATH", filepath.Dir(bin))
	writeImageConfig(t, home, false)
	failed, err := storeImage(s.writeDB, []byte("claude-image"), "image/png", "")
	if err != nil {
		t.Fatal(err)
	}
	describeOneImage(s.writeDB, failed, []byte("claude-image"), "image/png")
	got := descriptionError(t, s, failed)
	const wantPrefix = "claude exit:"
	if len(got) < len(wantPrefix) || got[:len(wantPrefix)] != wantPrefix {
		t.Fatalf("cell claude failure: error=%q, want prefix %q", got, wantPrefix)
	}
}

func batchIDs(batch []pendingImage) []int64 {
	out := make([]int64, len(batch))
	for i, pi := range batch {
		out[i] = pi.id
	}
	return out
}

func descriptionError(t *testing.T, s *Store, imageID int64) string {
	t.Helper()
	var errStr sql.NullString
	err := s.readDB.QueryRow(`SELECT error FROM image_descriptions WHERE image_id = ?`, imageID).Scan(&errStr)
	if err != nil {
		t.Fatalf("description error for %d: %v", imageID, err)
	}
	return errStr.String
}

func descriptionCount(t *testing.T, s *Store, imageID int64) int {
	t.Helper()
	var n int
	if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM image_descriptions WHERE image_id = ?`, imageID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func writeImageConfig(t *testing.T, home string, disabled bool) {
	t.Helper()
	body := `{"image_description":{"disabled":false}}`
	if disabled {
		body = `{"image_description":{"disabled":true}}`
	}
	if err := os.WriteFile(filepath.Join(home, ".mnemo", "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// buildExitClaude compiles a claude stand-in that exits 91, which is
// what describeBatchAndStore treats as a returned failure.
func buildExitClaude(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "main.go")
	if err := os.WriteFile(src, []byte("package main\nimport \"os\"\nfunc main() { os.Exit(91) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "claude")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", bin, src).CombinedOutput()
	if err != nil {
		t.Fatalf("build claude stand-in: %v\n%s", err, out)
	}
	return bin
}
