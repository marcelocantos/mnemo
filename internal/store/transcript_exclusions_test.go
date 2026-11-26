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

func TestExcludedTranscriptsLeaveNoRowsOrBacklog(t *testing.T) {
	home := t.TempDir()
	t.Setenv(MnemoHomeEnv, home)
	if err := os.MkdirAll(filepath.Join(home, ".mnemo"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"transcript_exclusions":["**/youtube/*"]}`
	if err := os.WriteFile(filepath.Join(home, ".mnemo", "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	projects := t.TempDir()
	cwd := filepath.Join(home, "think", "knowledge", "youtube", "video")
	line := map[string]any{"type": "user", "uuid": "excluded-line", "cwd": cwd,
		"timestamp": "2026-11-01T10:00:00Z", "message": map[string]any{"content": "excluded transcript body"}}
	for _, project := range []string{"ordinary-project", encodeClaudeProjectDir(filepath.ToSlash(cwd))} {
		writeJSONL(t, projects, project, project, []map[string]any{line})
	}
	s := newTestStore(t, projects)
	s.AwaitStartup()
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	for _, project := range []string{"ordinary-project", encodeClaudeProjectDir(filepath.ToSlash(cwd))} {
		if err := s.ingestFile(filepath.Join(projects, project, project+".jsonl")); err != nil {
			t.Fatal(err)
		}
	}
	for _, query := range []string{
		`SELECT COUNT(*) FROM entries`, `SELECT COUNT(*) FROM session_summary`,
		`SELECT COUNT(*) FROM session_meta`, `SELECT COUNT(*) FROM ingest_state`,
	} {
		var got int
		if err := s.readDB.QueryRow(query).Scan(&got); err != nil || got != 0 {
			t.Fatalf("excluded transcripts wrote rows: %s = %d, err %v", query, got, err)
		}
	}
	if d := s.transcriptIndexDivergence(); !d.Known || d.Gap != 0 {
		t.Fatalf("excluded files counted as owed: %+v", d)
	}
	for _, source := range s.transcriptSources() {
		if source.BehindFiles != 0 || source.PendingBytes != 0 {
			t.Fatalf("excluded files counted as behind: %+v", source)
		}
	}
}
