// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestTranscriptExclusionMatcherReloads(t *testing.T) {
	home := t.TempDir()
	t.Setenv(MnemoHomeEnv, home)
	if err := os.MkdirAll(filepath.Join(home, ".mnemo"), 0o755); err != nil {
		t.Fatal(err)
	}
	configure := func(patterns []string) *transcriptExclusionMatcher {
		t.Helper()
		body, err := json.Marshal(map[string]any{"transcript_exclusions": patterns})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, ".mnemo", "config.json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := loadTranscriptExclusions()
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	cwd := filepath.Join(home, "think", "knowledge", "youtube", "video")
	path := filepath.Join(home, ".claude", "projects", encodeClaudeProjectDir(filepath.ToSlash(cwd)), "s.jsonl")
	if configure(nil).Match(path, cwd) {
		t.Fatal("empty exclusions changed the historical default")
	}
	m := configure([]string{"# comment", "~/think/knowledge/youtube/*"})
	if !m.Match("", cwd) || !m.Match(path, "") {
		t.Fatal("cwd rule did not match raw cwd and Claude's encoded project directory")
	}
	if m.Match(filepath.Join(home, "ordinary.jsonl"), filepath.Join(home, "work")) {
		t.Fatal("exclusion matched unrelated work")
	}
	if configure([]string{"**/*.jsonl", "!**/s.jsonl"}).Match(path, "") {
		t.Fatal("last matching negation did not re-include the path")
	}
	if configure(nil).Match(path, cwd) {
		t.Fatal("removing the rule did not take effect without a restart")
	}
	if !configure([]string{"~/think/knowledge/youtube/"}).Match("", cwd) {
		t.Fatal("directory-tree exclusion did not include a descendant")
	}
	if err := os.WriteFile(filepath.Join(home, ".mnemo", "config.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadTranscriptExclusions(); err == nil {
		t.Fatal("an unreadable exclusion config was silently treated as an empty list")
	}
}
