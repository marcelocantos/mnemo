// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay_test

import (
	_ "embed"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/mnemo/internal/replay"
)

// The tool_use block, tool_result block and toolUseResult object come from
// Claude Code 2.1.332 and 2.1.352 JSONL. IDs, paths and file text are redacted.
// Status wording, numbering, indentation and structured patch shape are
// preserved. Each pair is ingested as the only observation of its file.
//
//go:embed testdata/claude-file-records.jsonl
var claudeFileRecords string

func TestCapturedClaudeFileRecords(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(claudeFileRecords), "\n")
	if len(lines) != 8 {
		t.Fatalf("expected four captured pairs, got %d lines", len(lines))
	}
	dir := t.TempDir()
	tr := newTranscript(dir)
	want := map[string]wantFile{}
	for i, tc := range []struct {
		name    string
		verdict replay.Verdict
	}{
		{"write-create", replay.VerdictComplete},
		{"write-update", replay.VerdictCompleteText},
		{"edit", replay.VerdictCompleteText},
		{"read", replay.VerdictCompleteText},
	} {
		path := filepath.Join(dir, tc.name)
		for _, line := range lines[2*i : 2*i+2] {
			var row map[string]any
			pathJSON, err := json.Marshal(path)
			if err != nil {
				t.Fatal(err)
			}
			line = strings.ReplaceAll(line, "/fixture/"+tc.name, string(pathJSON[1:len(pathJSON)-1]))
			if err := json.Unmarshal([]byte(line), &row); err != nil {
				t.Fatal(err)
			}
			row["timestamp"] = tr.stamp()
			tr.entries = append(tr.entries, row)
		}
		result := tr.entries[len(tr.entries)-1]["toolUseResult"].(map[string]any)
		var body string
		switch tc.name {
		case "write-create", "write-update":
			body = result["content"].(string)
		case "edit":
			body = "line 2\n"
		case "read":
			body = "line 1\n"
		}
		want[path] = wantFile{tc.verdict, body}
	}
	checkFiles(t, rebuildBoth(t, tr), want)
}
