// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnrichFileHistory(t *testing.T) {
	home := t.TempDir()
	sess := "abc-session"
	histDir := filepath.Join(home, claudeFileHistoryRoot, sess, "deadbeef")
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(histDir, "main.go"), []byte("from sidecar"), 0o644); err != nil {
		t.Fatal(err)
	}
	ops := []Op{{
		SessionID: sess, Source: "claude", Kind: KindWrite,
		Path: "/proj/main.go", Body: nil,
	}}
	warns := EnrichFileHistory(home, ops, true)
	if len(warns) != 0 {
		t.Fatalf("warns=%v", warns)
	}
	if string(ops[0].Body) != "from sidecar" {
		t.Fatalf("body=%q", ops[0].Body)
	}
	// Off by default path
	ops2 := []Op{{Kind: KindWrite, Body: nil}}
	if w := EnrichFileHistory(home, ops2, false); len(w) != 0 {
		t.Fatal("expected no enrichment when disabled")
	}
}

func TestEnrichFileHistoryHomes(t *testing.T) {
	userHome := t.TempDir()
	defaultHome := filepath.Join(userHome, ".claude")
	bizHome := filepath.Join(userHome, ".claude_canticode")
	sess := "canticode-session"
	histDir := filepath.Join(bizHome, "file-history", sess, "v1")
	if err := os.MkdirAll(histDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(histDir, "app.go"), []byte("from canticode home"), 0o644); err != nil {
		t.Fatal(err)
	}

	ops := []Op{{
		SessionID: sess, Source: "claude", Kind: KindWrite,
		Path: "/proj/app.go", Body: nil,
	}}
	warns := EnrichFileHistoryHomes([]string{defaultHome, bizHome}, ops, true)
	if len(warns) != 0 {
		t.Fatalf("warns=%v", warns)
	}
	if string(ops[0].Body) != "from canticode home" {
		t.Fatalf("body=%q, want 'from canticode home'", ops[0].Body)
	}

	// ResolveSeeds also finds file-history in additional ClaudeHomes.
	f := false
	seeds, sw := ResolveSeeds(nil, []Op{{
		SessionID: sess, Source: "claude", Kind: KindPatch,
		Path: "/nonexistent/proj/app.go",
	}}, SeedConfig{
		UseWorkTree:    &f,
		UseGitCommit:   &f,
		UseGitStash:    &f,
		UseRewind:      &f,
		UseReadResults: &f,
		ClaudeHome:     userHome,
		ClaudeHomes:    []string{defaultHome, bizHome},
	})
	if len(sw) != 0 {
		t.Fatalf("ResolveSeeds warns=%v", sw)
	}
	if len(seeds) != 1 || seeds[0].Source != SeedClaudeHistory || string(seeds[0].Body) != "from canticode home" {
		t.Fatalf("ResolveSeeds got %+v, want claude_file_history seed", seeds)
	}
}
