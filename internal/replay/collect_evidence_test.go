// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay_test

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/replay"
	"github.com/marcelocantos/mnemo/internal/storetest"
)

// transcript builds a Claude session one tool call at a time.
type transcript struct {
	entries []map[string]any
	n       int
}

func (tr *transcript) stamp() string {
	tr.n++
	return fmt.Sprintf("2026-12-24T08:%02d:%02dZ", tr.n/60, tr.n%60)
}

// call records a tool_use and its result. result is the toolUseResult
// object Claude Code stores beside the result, or nil.
func (tr *transcript) call(tool string, input map[string]any, result map[string]any) {
	id := fmt.Sprintf("tu_%03d", len(tr.entries))
	tr.entries = append(tr.entries, map[string]any{
		"type": "assistant", "timestamp": tr.stamp(),
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": id, "name": tool, "input": input},
		}},
	})
	res := map[string]any{
		"type": "user", "timestamp": tr.stamp(),
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "content": "ok"},
		}},
	}
	if result != nil {
		res["toolUseResult"] = result
	}
	tr.entries = append(tr.entries, res)
}

func TestCollectEvidenceJudgesEachFile(t *testing.T) {
	dir := t.TempDir()
	cwd := filepath.Join(dir, "proj")
	home := filepath.Join(dir, "home", ".config")
	p := func(name string) string { return filepath.Join(home, name) }

	tr := &transcript{entries: []map[string]any{
		storetest.MetaMsg("user", "go", "2026-12-24T08:00:00Z", cwd, "main"),
	}}

	// written, then edited: the edit result carries no pre-image, only a hunk
	tr.call("Write", map[string]any{"file_path": p("written"), "content": "one\ntwo\n"},
		map[string]any{"type": "create", "filePath": p("written"), "content": "one\ntwo\n", "originalFile": nil})
	tr.call("Edit", map[string]any{"file_path": p("written"), "old_string": "two", "new_string": "TWO"},
		map[string]any{"filePath": p("written"), "oldString": "two", "newString": "TWO", "originalFile": nil,
			"replaceAll": false, "structuredPatch": []any{map[string]any{
				"oldStart": 1, "oldLines": 2, "newStart": 1, "newLines": 2, "lines": []any{" one", "-two", "+TWO"}}}})

	// one edit and nothing else: the 2026-12-24 confidential-terms shape
	tr.call("Edit", map[string]any{"file_path": p("edit-only"), "old_string": "b", "new_string": "B"},
		map[string]any{"filePath": p("edit-only"), "oldString": "b", "newString": "B", "originalFile": nil})

	// an edit whose result does carry the file as it was
	tr.call("Edit", map[string]any{"file_path": p("pre-image"), "old_string": "b", "new_string": "B"},
		map[string]any{"filePath": p("pre-image"), "oldString": "b", "newString": "B", "originalFile": "a\nb\nc\n"})

	// read whole, then edited
	tr.call("Read", map[string]any{"file_path": p("read-whole")},
		map[string]any{"type": "text", "file": map[string]any{
			"filePath": p("read-whole"), "content": "x\ny\n", "numLines": 3, "startLine": 1, "totalLines": 3}})
	tr.call("Edit", map[string]any{"file_path": p("read-whole"), "old_string": "y", "new_string": "Y"}, nil)

	// read in part, then edited: two lines of twenty are not a base
	tr.call("Read", map[string]any{"file_path": p("read-part"), "limit": 2},
		map[string]any{"type": "text", "file": map[string]any{
			"filePath": p("read-part"), "content": "x\ny", "numLines": 2, "startLine": 1, "totalLines": 20}})
	tr.call("Edit", map[string]any{"file_path": p("read-part"), "old_string": "y", "new_string": "Y"}, nil)

	// The commands below are recognised only with POSIX paths.
	posix := runtime.GOOS != "windows"
	if posix {
		// shell: a quoted heredoc is a certain write
		tr.call("Bash", map[string]any{"command": "mkdir -p " + home + " && cat > " + p("heredoc") + " <<'EOF'\nhello\nEOF"}, nil)

		// shell: written by a tool, then changed by a command that says nothing of the result
		tr.call("Write", map[string]any{"file_path": p("then-sed"), "content": "k=1\n"},
			map[string]any{"type": "create", "filePath": p("then-sed"), "content": "k=1\n"})
		tr.call("Bash", map[string]any{"command": "sed -i '' 's/1/2/' " + p("then-sed")}, nil)

		// shell: read-only commands cast no doubt
		tr.call("Write", map[string]any{"file_path": p("then-cat"), "content": "k=1\n"},
			map[string]any{"type": "create", "filePath": p("then-cat"), "content": "k=1\n"})
		tr.call("Bash", map[string]any{"command": "cat " + p("then-cat") + " | wc -l && git -C " + cwd + " status"}, nil)
	}

	sid := "evidence-claude-001"
	storetest.WriteJSONL(t, dir, "user--proj", sid, tr.entries)
	s := storetest.NewStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := replay.OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()

	byPath, err := replay.NewDB(sqlDB).CollectEvidence(replay.EvidenceScope{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]replay.FileResult{}
	for _, r := range replay.RebuildAll(byPath) {
		got[filepath.Base(r.Path)] = r
	}

	type expect struct {
		name    string
		verdict replay.Verdict
		content string
		reason  string
	}
	want := []expect{
		{"written", replay.VerdictComplete, "one\nTWO\n", ""},
		{"edit-only", replay.VerdictNone, "", "no base"},
		{"pre-image", replay.VerdictCompleteText, "a\nB\nc\n", ""},
		{"read-whole", replay.VerdictCompleteText, "x\nY\n", ""},
		{"read-part", replay.VerdictNone, "", "no base"},
	}
	if posix {
		want = append(want,
			expect{"heredoc", replay.VerdictComplete, "hello\n", ""},
			expect{"then-sed", replay.VerdictPartial, "k=1\n", "sed"},
			expect{"then-cat", replay.VerdictComplete, "k=1\n", ""})
	}
	for _, w := range want {
		r, ok := got[w.name]
		if !ok {
			t.Errorf("%s: no result", w.name)
			continue
		}
		if r.Verdict != w.verdict || string(r.Content) != w.content {
			t.Errorf("%s: verdict=%s content=%q, want %s %q (reasons %v)", w.name, r.Verdict, r.Content, w.verdict, w.content, r.Reasons)
		}
		if w.reason != "" && !strings.Contains(strings.Join(r.Reasons, "\n"), w.reason) {
			t.Errorf("%s: reasons %v do not mention %q", w.name, r.Reasons, w.reason)
		}
		if (w.verdict == replay.VerdictComplete || w.verdict == replay.VerdictCompleteText) && len(r.Reasons) != 0 {
			t.Errorf("%s: complete with reasons %v", w.name, r.Reasons)
		}
	}
	if r := got["written"]; r.ChecksPassed != 1 {
		t.Errorf("written: the edit result's hunk was not checked (checks=%d)", r.ChecksPassed)
	}
}

func TestTimelineSpanningCallAndWorktreeAmbiguity(t *testing.T) {
	dir := t.TempDir()
	cwd := filepath.Join(dir, "worktree")
	path := filepath.Join(cwd, "settings")
	tr := &transcript{entries: []map[string]any{storetest.MetaMsg("user", "go", "2026-12-24T08:00:00Z", cwd, "master")}}
	tr.call("Bash", map[string]any{"command": "python3 generate.py"}, nil)
	tr.entries[2]["timestamp"] = "2026-12-24T08:00:20Z"
	tr.call("Write", map[string]any{"file_path": "settings", "content": "possible"}, nil)
	tr.call("Write", map[string]any{"file_path": path, "content": "confirmed"}, nil)
	tr.entries[5]["timestamp"] = "2026-12-24T08:00:21Z"
	tr.entries[6]["timestamp"] = "2026-12-24T08:00:22Z"
	storetest.WriteJSONL(t, dir, "repo", "replay-spanning", tr.entries)
	s := storetest.NewStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	db, err := replay.OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := func(sec int) time.Time { return time.Date(2026, 12, 24, 8, 0, sec, 0, time.UTC) }
	since, until := at(2), at(23)
	h, err := replay.NewDB(db).CollectTimeline(replay.EvidenceScope{Since: &since, Until: &until, Paths: []string{path}})
	if err != nil {
		t.Fatal(err)
	}
	end := at(10)
	r := replay.Rebuild(path, h.Window(path, &since, &end))
	if r.Verdict != replay.VerdictPartial || string(r.Content) != "possible" || !strings.Contains(strings.Join(r.Reasons, " "), "cutoff") {
		t.Fatalf("mid-call: %+v", r)
	}
	r = replay.Rebuild(path, h.Window(path, &since, &until))
	if r.Verdict != replay.VerdictComplete || string(r.Content) != "confirmed" {
		t.Fatalf("after later Write: %+v", r)
	}
}

func TestTimelineOtherSpellingOfThePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("/tmp and /private paths are not absolute on Windows")
	}
	dir := t.TempDir()
	tr := &transcript{entries: []map[string]any{storetest.MetaMsg("user", "go", "2026-12-24T08:00:00Z", dir, "master")}}
	for _, p := range []string{"/tmp/replay/a", "/private/tmp/replay/a", "/tmp/replay/B", "/tmp/replay/b", "/tmp/replay/c"} {
		tr.call("Write", map[string]any{"file_path": p, "content": p}, nil)
	}
	storetest.WriteJSONL(t, dir, "repo", "replay-spellings", tr.entries)
	s := storetest.NewStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	db, err := replay.OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	since := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	for _, only := range [][]string{nil, {"/tmp/replay/a", "/private/tmp/replay/a", "/tmp/replay/B", "/tmp/replay/b", "/tmp/replay/c"}} {
		got, err := replay.NewDB(db).CollectEvidence(replay.EvidenceScope{Since: &since, Paths: only})
		if err != nil {
			t.Fatal(err)
		}
		for p, want := range map[string]replay.Verdict{
			"/tmp/replay/a": replay.VerdictPartial, "/private/tmp/replay/a": replay.VerdictComplete,
			"/tmp/replay/B": replay.VerdictPartial, "/tmp/replay/b": replay.VerdictComplete, "/tmp/replay/c": replay.VerdictComplete,
		} {
			if r := replay.Rebuild(p, got[p]); r.Verdict != want || string(r.Content) != p {
				t.Errorf("%s: %s %q %v, want %s", p, r.Verdict, r.Content, r.Reasons, want)
			}
		}
	}
}
