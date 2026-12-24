// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/mnemo/internal/store"
	"github.com/marcelocantos/mnemo/internal/storetest"
)

// A second session in another worktree runs an unnamed writer between
// two writes. Only the later file can be certified. The command is data
// in a transcript and must never be executed.
func TestReplayFilesManifest(t *testing.T) {
	if len(os.Args) > 3 && os.Args[2] == "--" && os.Args[3] == "replay-files" {
		os.Args = append([]string{os.Args[0]}, os.Args[3:]...)
		main()
		return
	}
	home := t.TempDir()
	t.Setenv("MNEMO_HOME", home)
	project := filepath.Join(home, "projects")
	a, b := filepath.Join(home, "outside", "first"), filepath.Join(home, "outside", "second")
	entries := func(dir string) []map[string]any {
		return []map[string]any{storetest.MetaMsg("user", "go", "2026-12-24T08:00:00Z", filepath.Join(home, dir), "master")}
	}
	call := func(id, tool, at, end string, input map[string]any) []map[string]any {
		var result any
		var status string
		if tool == "Write" {
			status = "File created successfully at: " + input["file_path"].(string) + " (file state is current in your context — no need to Read it back)"
			result = map[string]any{"type": "create", "filePath": input["file_path"], "content": input["content"], "userModified": false}
		}
		return []map[string]any{
			{"type": "assistant", "timestamp": "2026-12-24T08:00:" + at + "Z", "message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": id, "name": tool, "input": input}}}},
			{"type": "user", "toolUseResult": result, "timestamp": "2026-12-24T08:00:" + end + "Z", "message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": status}}}},
		}
	}
	tr := append(entries("worktree-a"), call("a", "Write", "01", "02", map[string]any{"file_path": a, "content": "before\n"})...)
	tr = append(tr, call("b", "Write", "05", "06", map[string]any{"file_path": b, "content": "after\n"})...)
	storetest.WriteJSONL(t, project, "a", "replay-selected", tr)
	// A path recorded first as a file, then as a directory.
	clash := append(entries("worktree-a"), call("d", "Write", "11", "12", map[string]any{"file_path": filepath.Join(home, "clash"), "content": "file\n"})...)
	clash = append(clash, call("e", "Write", "13", "14", map[string]any{"file_path": filepath.Join(home, "clash", "inner"), "content": "inner\n"})...)
	storetest.WriteJSONL(t, project, "a", "replay-clash", clash)
	storetest.WriteJSONL(t, project, "b", "replay-other", append(entries("worktree-b"), call("c", "Bash", "03", "04", map[string]any{"command": "make generate"})...))
	dbDir := filepath.Join(home, ".mnemo")
	if err := os.MkdirAll(dbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := store.New(filepath.Join(dbDir, "mnemo.db"), project)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(home, "out")
	run := func() ([]byte, error) {
		return exec.Command(os.Args[0], "-test.run=^TestReplayFilesManifest$", "--", "replay-files", "--session", "replay-selected", "--out", out, "--path", a, "--path", b, "--json").CombinedOutput()
	}
	data, err := run()
	if err != nil {
		t.Fatalf("replay: %v: %s", err, data)
	}
	var files []judgedFile
	if err := json.Unmarshal(data, &files); err != nil || len(files) != 2 || files[0].Verdict != "partial" || files[1].Verdict != "complete" {
		t.Fatalf("report: %v %s", err, data)
	}
	body, err := os.ReadFile(files[1].Staged)
	if err != nil || string(body) != "after\n" {
		t.Fatalf("staged %q %v", body, err)
	}
	cell := func(p string) string { return strings.ReplaceAll(p, `\`, `\\`) }
	manifest, err := os.ReadFile(filepath.Join(out, "manifest.tsv"))
	if err != nil || !strings.Contains(string(manifest), "partial\t"+cell(a)+"\t") || !strings.Contains(string(manifest), "complete\t"+cell(b)+"\t") {
		t.Fatalf("manifest: %s %v", manifest, err)
	}
	clashOut := filepath.Join(home, "clash-out")
	data, err = exec.Command(os.Args[0], "-test.run=^TestReplayFilesManifest$", "--", "replay-files", "--session", "replay-clash", "--out", clashOut).CombinedOutput()
	manifest, readErr := os.ReadFile(filepath.Join(clashOut, "manifest.tsv"))
	if err == nil || readErr != nil || !strings.Contains(string(manifest), "could not be staged") || strings.Count(string(manifest), "\n") != 3 {
		t.Fatalf("staging collision lost the report: %v %v %s\n%s", err, readErr, data, manifest)
	}
	if data, err := run(); err == nil || !strings.Contains(string(data), "empty directory") {
		t.Fatalf("reused quarantine: %s %v", data, err)
	}
}
