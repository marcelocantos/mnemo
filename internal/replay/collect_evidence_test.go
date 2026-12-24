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
	codex   []map[string]any // native Codex rollout lines, same clock
	n       int
}

func (tr *transcript) stamp() string {
	tr.n++
	return fmt.Sprintf("2026-12-24T08:%02d:%02dZ", tr.n/60, tr.n%60)
}

// call records a tool_use and its result. result is the toolUseResult
// object Claude Code stores beside the result, or nil.
func (tr *transcript) call(tool string, input map[string]any, result map[string]any) {
	var status string
	path, _ := result["filePath"].(string)
	switch tool {
	case "Write":
		if result["type"] == "create" {
			status = "File created successfully at: " + path
		} else {
			status = "The file " + path + " has been updated successfully."
		}
	case "Edit":
		status = "The file " + path + " has been updated successfully."
	}
	tr.callSaying(tool, input, status, false, result)
}

// callSaying is call with the text and error flag of the tool result.
func (tr *transcript) callSaying(tool string, input map[string]any, text string, isErr bool, result map[string]any) {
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
			map[string]any{"type": "tool_result", "tool_use_id": id, "content": text, "is_error": isErr},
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
		// shell: a quoted heredoc supplies comparison bytes
		tr.call("Bash", map[string]any{"command": "mkdir -p " + home + " && cat > " + p("heredoc") + " <<'EOF'\nhello\nEOF"}, nil)

		// shell: written by a tool, then changed by a command that says nothing of the result
		tr.call("Write", map[string]any{"file_path": p("then-sed"), "content": "k=1\n"},
			map[string]any{"type": "create", "filePath": p("then-sed"), "content": "k=1\n"})
		tr.call("Bash", map[string]any{"command": "sed -i '' 's/1/2/' " + p("then-sed")}, nil)

		// shell: an inspection request cannot prove what ran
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
		{"pre-image", replay.VerdictPartial, "a\nB\nc\n", ""},
		{"read-whole", replay.VerdictPartial, "x\nY\n", ""},
		{"read-part", replay.VerdictNone, "", "no base"},
	}
	if posix {
		// The subsequent shell commands could have touched every file.
		want[0].verdict = replay.VerdictPartial
		want = append(want,
			expect{"heredoc", replay.VerdictPartial, "hello\n", ""},
			expect{"then-sed", replay.VerdictPartial, "k=1\n", "sed"},
			expect{"then-cat", replay.VerdictPartial, "k=1\n", ""})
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
	tr.write(path, "confirmed")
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
	// "possible" reached this path by a guess from the session directory,
	// so it supplies nothing.
	if r.Verdict != replay.VerdictNone || r.Content != nil || !strings.Contains(strings.Join(r.Reasons, " "), "cutoff") {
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
		tr.write(p, p)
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

// rebuildSessions ingests the sessions and judges every path, taking
// content from scope only.
func rebuildSessions(t *testing.T, scope string, sessions map[string]*transcript) map[string]replay.FileResult {
	t.Helper()
	dir := t.TempDir()
	for sid, tr := range sessions {
		storetest.WriteJSONL(t, dir, "repo", sid, tr.entries)
	}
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
	es := replay.EvidenceScope{Since: &since}
	if scope != "" {
		es = replay.EvidenceScope{SessionID: scope}
	}
	byPath, err := replay.NewDB(db).CollectEvidence(es)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]replay.FileResult{}
	for _, r := range replay.RebuildAll(byPath) {
		got[filepath.ToSlash(r.Path)] = r
	}
	return got
}

func newTranscript(cwd string) *transcript {
	return &transcript{entries: []map[string]any{storetest.MetaMsg("user", "go", "2026-12-24T08:00:00Z", cwd, "master")}}
}

func (tr *transcript) write(path, content string) {
	tr.call("Write", map[string]any{"file_path": path, "content": content}, map[string]any{"type": "create", "filePath": path, "content": content, "userModified": false})
}

func (tr *transcript) read(path, content string, start, num, total int) {
	tr.call("Read", map[string]any{"file_path": path}, map[string]any{"type": "text", "file": map[string]any{
		"filePath": path, "content": content, "numLines": num, "startLine": start, "totalLines": total}})
}

func (tr *transcript) readImage(path string) {
	tr.call("Read", map[string]any{"file_path": path}, map[string]any{"type": "image", "file": map[string]any{"base64": "AAAA"}})
}

func wantVerdicts(t *testing.T, got map[string]replay.FileResult, want map[string]replay.Verdict) {
	t.Helper()
	for p, v := range want {
		r, ok := got[filepath.ToSlash(p)]
		if !ok || r.Verdict != v {
			t.Errorf("%s: %q %q %v, want %s", p, r.Verdict, r.Content, r.Reasons, v)
		}
	}
}

// No result of a read is dropped, whatever form it takes.
func TestEveryReadIsEvidence(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	tr.read(p("lossy-whole"), "caf\ufffd", 1, 1, 1)
	tr.read(p("lossy-joined"), "caf\ufffd", 1, 1, 2)
	tr.read(p("lossy-joined"), "two", 2, 1, 2)
	for _, n := range []string{"deleted-image", "deleted-unknown", "deleted-grok", "deleted-gone"} {
		tr.call("Delete", map[string]any{"file_path": p(n)}, nil)
	}
	tr.readImage(p("deleted-image"))
	tr.call("Read", map[string]any{"file_path": p("deleted-unknown")}, map[string]any{"type": "hologram"})
	tr.callSaying("read_file", map[string]any{"target_file": p("deleted-grok")}, `{"type":"ReadFile"}`, false, nil)
	tr.callSaying("Read", map[string]any{"file_path": p("deleted-gone")}, "File does not exist.", true, nil)
	for _, n := range []string{"gone", "failed", "image", "unchanged"} {
		tr.write(p(n), "x\n")
	}
	tr.callSaying("Read", map[string]any{"file_path": p("gone")}, "File does not exist.", true, nil)
	tr.callSaying("Read", map[string]any{"file_path": p("failed")}, "EACCES", true, nil)
	tr.readImage(p("image"))
	tr.call("Read", map[string]any{"file_path": p("unchanged")}, map[string]any{"type": "file_unchanged", "file": map[string]any{"filePath": p("unchanged")}})
	tr.readImage(p("screenshot.png"))

	got := rebuildSessions(t, "", map[string]*transcript{"replay-reads": tr})
	wantVerdicts(t, got, map[string]replay.Verdict{
		p("lossy-whole"): replay.VerdictPartial, p("lossy-joined"): replay.VerdictNone,
		p("deleted-image"): replay.VerdictNone, p("deleted-unknown"): replay.VerdictNone,
		p("deleted-grok"): replay.VerdictNone, p("deleted-gone"): replay.VerdictNone,
		p("gone"): replay.VerdictPartial, p("failed"): replay.VerdictPartial,
		p("image"): replay.VerdictPartial, p("unchanged"): replay.VerdictComplete,
	})
	for _, n := range []string{"deleted-image", "deleted-unknown", "deleted-grok"} {
		if r := got[filepath.ToSlash(p(n))]; !strings.Contains(strings.Join(r.Reasons, " "), "returned no text") {
			t.Errorf("%s: reasons %v do not record the read", n, r.Reasons)
		}
	}
	if _, ok := got[filepath.ToSlash(p("screenshot.png"))]; ok {
		t.Error("a file only ever looked at is listed for rebuilding")
	}
}

// Another spelling, or another session, cannot supply content but can
// contradict it.
func TestReadsThroughOtherSpellingsCanContradict(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	for _, n := range []string{"part", "grok", "agree", "whole"} {
		tr.write(p(n), "one\ntwo")
	}
	tr.read(p("PART"), "uno", 1, 1, 2)
	tr.callSaying("read_file", map[string]any{"target_file": p("GROK")}, "1→uno\n2→dos", false, nil)
	tr.read(p("AGREE"), "one", 1, 1, 2)
	tr.call("Delete", map[string]any{"file_path": p("removed")}, nil)
	tr.read(p("REMOVED"), "back", 1, 1, 2)
	other := newTranscript(dir)
	other.n = 100
	other.read(p("WHOLE"), "uno\ndos", 1, 2, 2)
	tr.n = 200
	tr.write(p("last"), "end") // the selected session runs past the other's read

	got := rebuildSessions(t, "replay-alias", map[string]*transcript{"replay-alias": tr, "replay-other": other})
	wantVerdicts(t, got, map[string]replay.Verdict{
		p("part"): replay.VerdictPartial, p("grok"): replay.VerdictPartial, p("whole"): replay.VerdictPartial,
		p("agree"): replay.VerdictComplete, p("removed"): replay.VerdictNone,
	})
}

// A call that names one file two ways has confirmed the one its result
// names, and doubts only the other.
func TestConfirmedPathIsNotDoubtedByItsOwnCall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("/tmp and /private paths are not absolute on Windows")
	}
	tr := newTranscript("/tmp")
	asked := func(n string) string { return "/tmp/replay/" + n }
	actual := func(n string) string { return "/private/tmp/replay/" + n }
	for _, n := range []string{"write", "edit", "multi"} {
		tr.call("Write", map[string]any{"file_path": asked(n), "content": "a\n"},
			map[string]any{"type": "create", "filePath": actual(n), "content": "a\n"})
	}
	tr.call("Edit", map[string]any{"file_path": asked("edit"), "old_string": "a", "new_string": "b"},
		map[string]any{"filePath": actual("edit"), "oldString": "a", "newString": "b"})
	tr.call("MultiEdit", map[string]any{"file_path": asked("multi"), "edits": []any{map[string]any{"old_string": "a", "new_string": "b"}}},
		map[string]any{"filePath": actual("multi")})

	got := rebuildSessions(t, "", map[string]*transcript{"replay-confirmed": tr})
	wantVerdicts(t, got, map[string]replay.Verdict{
		actual("write"): replay.VerdictComplete, actual("edit"): replay.VerdictPartial, actual("multi"): replay.VerdictPartial,
		asked("write"): replay.VerdictNone, asked("edit"): replay.VerdictNone, asked("multi"): replay.VerdictNone,
	})
}
