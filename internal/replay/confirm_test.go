// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay_test

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/replay"
	"github.com/marcelocantos/mnemo/internal/storetest"
)

// A call is evidence of a change only as far as its transcript confirms
// it. These go through ingestion, Claude's and Codex's own, because what
// is confirmed is decided where the transcript is read.

// use records a request alone, and answer a result alone, so ids can be
// shared or answered twice.
func (tr *transcript) use(id, tool string, input map[string]any) {
	tr.entries = append(tr.entries, map[string]any{
		"type": "assistant", "timestamp": tr.stamp(),
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": id, "name": tool, "input": input},
		}},
	})
}

func (tr *transcript) answer(text string, result any, ids ...string) {
	var content []any
	for _, id := range ids {
		content = append(content, map[string]any{"type": "tool_result", "tool_use_id": id, "content": text, "is_error": false})
	}
	e := map[string]any{"type": "user", "timestamp": tr.stamp(), "message": map[string]any{"role": "user", "content": content}}
	if result != nil {
		e["toolUseResult"] = result
	}
	tr.entries = append(tr.entries, e)
}

// patch records a native Codex apply_patch call and its output.
func (tr *transcript) patch(patch, output string) {
	tr.codexCall("apply_patch", patch, output)
}

// codexCall records a native Codex call and its output, taking times from
// the Claude transcript so the two interleave.
func (tr *transcript) codexCall(tool, input, output string) {
	n := len(tr.codex)
	line := func(payload map[string]any) {
		tr.codex = append(tr.codex, map[string]any{"timestamp": tr.stamp(), "type": "response_item", "payload": payload})
	}
	line(map[string]any{"type": "custom_tool_call", "name": tool, "call_id": fmt.Sprintf("call_%d", n), "input": input})
	line(map[string]any{"type": "custom_tool_call_output", "call_id": fmt.Sprintf("call_%d", n), "output": output})
}

func addPatch(files ...string) string {
	var b strings.Builder
	b.WriteString("*** Begin Patch\n")
	for i := 0; i+1 < len(files); i += 2 {
		fmt.Fprintf(&b, "*** Add File: %s\n", files[i])
		for _, l := range strings.Split(strings.TrimSuffix(files[i+1], "\n"), "\n") {
			b.WriteString("+" + l + "\n")
		}
	}
	b.WriteString("*** End Patch\n")
	return b.String()
}

func updated(lines ...string) string {
	return "Success. Updated the following files:\n" + strings.Join(lines, "\n") + "\n"
}

// rebuildBoth ingests one Claude transcript and whatever Codex calls it
// carries, and judges every path.
func rebuildBoth(t *testing.T, tr *transcript) map[string]replay.FileResult {
	t.Helper()
	dir := t.TempDir()
	storetest.WriteJSONL(t, dir, "repo", "replay-confirm", tr.entries)
	s := storetest.NewStore(t, dir)
	if len(tr.codex) > 0 {
		const id = "019ee2a8-189f-7540-a035-1cc6ee7bd02f"
		root := filepath.Join(t.TempDir(), "sessions")
		day := filepath.Join(root, "2026", "12", "24")
		if err := os.MkdirAll(day, 0o755); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		meta := map[string]any{"timestamp": "2026-12-24T08:00:00Z", "type": "session_meta", "payload": map[string]any{"id": id, "cwd": dir}}
		for _, r := range append([]map[string]any{meta}, tr.codex...) {
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			b.Write(raw)
			b.WriteByte('\n')
		}
		name := "rollout-2026-12-24T08-00-00-" + id + ".jsonl"
		if err := os.WriteFile(filepath.Join(day, name), []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		s.SetCodexRoots([]string{root})
	}
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	db, err := replay.OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	since := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	byPath, err := replay.NewDB(db).CollectEvidence(replay.EvidenceScope{Since: &since})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]replay.FileResult{}
	for _, r := range replay.RebuildAll(byPath) {
		got[filepath.ToSlash(r.Path)] = r
	}
	return got
}

// claims is how much a verdict says can be relied on.
func claims(v replay.Verdict) int { return rank(v) }

// notComplete: the file is not said to be whole, and no byte of unwanted
// is offered. A file left out of the results is claimed not at all.
func notComplete(t *testing.T, got map[string]replay.FileResult, unwanted string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		r := got[filepath.ToSlash(p)]
		if claims(r.Verdict) > claims(replay.VerdictPartial) || unwanted != "" && strings.Contains(string(r.Content), unwanted) {
			t.Errorf("%s: %q %q %v", filepath.Base(p), r.Verdict, r.Content, r.Reasons)
		}
	}
}

// Finding 1: a success heading confirms neither the operation nor the path.
func TestPatchNeedsItsOwnOperationAndPathConfirmed(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	tr.patch(addPatch(p("wrong-path"), "new"), updated("A "+p("B")))
	tr.patch(addPatch(p("wrong-op"), "new"), updated("D "+p("wrong-op")))
	tr.patch(addPatch(p("no-files"), "new"), updated())
	tr.patch(addPatch(p("extra"), "new"), updated("A "+p("extra"), "M "+p("C")))
	tr.patch(addPatch(p("one-of-two"), "new", p("two-of-two"), "new"), updated("A "+p("one-of-two")))
	tr.patch(addPatch(p("trailing"), "new"), updated("A "+p("trailing"), "warning: nothing was written"))
	tr.patch("*** Begin Patch\n*** Delete File: "+p("kept")+"\n*** End Patch\n", updated("A "+p("kept")))
	tr.patch(addPatch(p("sound"), "new", p("sound-too"), "too"), updated("A "+p("sound"), "A "+p("sound-too")))

	got := rebuildBoth(t, tr)
	notComplete(t, got, "new", p("wrong-path"), p("wrong-op"), p("no-files"), p("extra"), p("one-of-two"), p("two-of-two"), p("trailing"))
	if r := got[filepath.ToSlash(p("kept"))]; r.Verdict == replay.VerdictDeleted {
		t.Errorf("an unconfirmed delete: %+v", r)
	}
	checkFiles(t, got, map[string]wantFile{
		p("sound"): {replay.VerdictPartial, "new\n"}, p("sound-too"): {replay.VerdictPartial, "too\n"},
	})
}

// Finding 2: a result that says the command is still running finishes
// nothing.
func TestUnfinishedCommandsCertifyNothing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("heredocs are recognised with POSIX paths only")
	}
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	heredoc := func(n string) map[string]any {
		return map[string]any{"command": "cat > " + p(n) + " <<'EOF'\nbody\nEOF"}
	}
	for name, c := range map[string]struct {
		text   string
		result map[string]any
	}{
		"by-user": {"Command running in background with ID: bg123.",
			map[string]any{"backgroundTaskId": "bg123", "backgroundedByUser": true}},
		"text-only":   {"Command running in background with ID: bg123.", nil},
		"timed-out":   {"partial output\nCommand did not complete within its 120s timeout and was moved to the background (ID: bg1).", nil},
		"manual":      {"Command was manually backgrounded by user with ID: bg1.", nil},
		"moved":       {"Command was moved to the background (ID: bg1) so that a message could reach you.", nil},
		"auto":        {"", map[string]any{"assistantAutoBackgrounded": true}},
		"interrupted": {"", map[string]any{"interrupted": true}},
		"qualified":   {"", map[string]any{"returnCodeInterpretation": "No matches found"}},
		"not-object":  {"", nil},
	} {
		tr := newTranscript(dir)
		var result any
		if c.result != nil {
			result = c.result
		}
		if name == "not-object" {
			result = "Error: interrupted"
		}
		tr.use("tu_1", "Bash", heredoc(name))
		tr.answer(c.text, result, "tu_1")
		tr.call("Bash", heredoc("sound"), map[string]any{"stdout": "", "stderr": "", "interrupted": false})
		tr.write(p("verified"), "body\n")
		got := rebuildBoth(t, tr)
		notComplete(t, got, "", p("sound"))
		notComplete(t, got, "", p(name))
		if _, ok := got[filepath.ToSlash(p(name))]; !ok {
			t.Errorf("%s: the file is not listed", name)
		}
		if name == "interrupted" || name == "qualified" || name == "not-object" {
			// Finished, so a later write supersedes the doubt.
			checkFiles(t, got, map[string]wantFile{p("verified"): {replay.VerdictComplete, "body\n"}})
		} else {
			// Still running, so it may yet write over anything.
			notComplete(t, got, "", p("verified"))
		}
	}

	tr := newTranscript(dir)
	tr.callSaying("Bash", map[string]any{"command": "python3 gen.py"},
		"Command did not complete within its 120s timeout and was moved to the background (ID: bg2).", false, nil)
	tr.write(p("later"), "x\n")
	notComplete(t, rebuildBoth(t, tr), "", p("later"))
}

// Finding 3: a call and its result must be one to one, both ways.
func TestSharedToolUseIDCertifiesNothing(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	input := func(n string) map[string]any { return map[string]any{"file_path": p(n), "content": "body\n"} }

	tr := newTranscript(dir)
	tr.use("tu_same", "Write", input("first"))
	tr.use("tu_same", "Write", input("second"))
	tr.answer("ok", nil, "tu_same")
	notComplete(t, rebuildBoth(t, tr), "body", p("first"), p("second"))

	tr = newTranscript(dir)
	tr.use("tu_two", "Write", input("answered-twice"))
	tr.answer("ok", nil, "tu_two")
	tr.answer("ok", nil, "tu_two")
	notComplete(t, rebuildBoth(t, tr), "body", p("answered-twice"))

	// One record beside two results describes neither.
	tr = newTranscript(dir)
	tr.use("tu_a", "Write", input("shared-record-a"))
	tr.use("tu_b", "Write", input("shared-record-b"))
	tr.answer("File created successfully at: "+p("shared-record-a"), map[string]any{"type": "create", "filePath": p("shared-record-a"), "content": "body\n"}, "tu_a", "tu_b")
	notComplete(t, rebuildBoth(t, tr), "body", p("shared-record-a"), p("shared-record-b"))
}

// editResult is a Claude Edit result with one hunk.
func editResult(path, old, new string, original any, hunk map[string]any) map[string]any {
	return map[string]any{"filePath": path, "oldString": old, "newString": new, "originalFile": original,
		"replaceAll": false, "userModified": false, "structuredPatch": []any{hunk}}
}

// Finding 4: a result that contradicts itself, or what was there before,
// establishes nothing.
func TestContradictoryHunksAreNotComplete(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	edit := func(n, old, new string, original any, hunk map[string]any) {
		tr.write(p(n), old+"\n")
		tr.call("Edit", map[string]any{"file_path": p(n), "old_string": old, "new_string": new},
			editResult(p(n), old, new, original, hunk))
	}
	hunk := func(oldLines, newLines int, lines ...any) map[string]any {
		return map[string]any{"oldStart": 1, "newStart": 1, "oldLines": oldLines, "newLines": newLines, "lines": lines}
	}
	const marker = `\ No newline at end of file`
	edit("no-newline", "old", "new", "", hunk(1, 1, "-old", marker, "+new", marker))
	edit("extra-removal", "old", "new", "old\n", hunk(2, 1, "-old", "+new", "-tail"))
	edit("removal-not-there", "old", "new", "", hunk(2, 1, "-old", "+new", "-tail"))
	edit("counts", "old", "new", "old\n", hunk(2, 2, "-old", "+new"))
	edit("counts-no-pre", "old", "new", "", hunk(2, 2, "-old", "+new"))
	edit("marker-nowhere", "old", "new", "", hunk(1, 1, marker, "-old", "+new"))
	edit("other-new", "old", "new", "old\n", hunk(1, 1, "-old", "+newer"))
	edit("anchor-not-in-pre", "old", "new", "something else\n", hunk(1, 1, "-old", "+new"))
	edit("sound", "old", "new", "old\n", hunk(1, 1, "-old", "+new"))
	edit("sound-no-pre", "old", "new", "", hunk(1, 1, "-old", "+new"))
	edit("sound-tabs", "\told", "\tnew", "\told\n", hunk(1, 1, "-  old", "+\tnew"))
	// A Write's own hunks count against it too.
	tr.call("Write", map[string]any{"file_path": p("write-hunk"), "content": "a\n"}, map[string]any{
		"type": "update", "filePath": p("write-hunk"), "content": "a\n", "originalFile": "b\n",
		"structuredPatch": []any{hunk(1, 1, "-b", "+other")}})

	got := rebuildBoth(t, tr)
	notComplete(t, got, "", p("no-newline"), p("extra-removal"), p("removal-not-there"), p("counts"), p("counts-no-pre"),
		p("marker-nowhere"), p("other-new"), p("anchor-not-in-pre"), p("write-hunk"))
	checkFiles(t, got, map[string]wantFile{
		p("sound"): {replay.VerdictComplete, "new\n"}, p("sound-no-pre"): {replay.VerdictComplete, "new\n"},
		p("sound-tabs"): {replay.VerdictComplete, "\tnew\n"},
	})
}

// Finding 5: once a result says the request was changed, or says something
// else was applied, the request supplies no bytes.
func TestAmendedRequestSuppliesNothing(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	added := []any{map[string]any{"newStart": 1, "oldStart": 1, "lines": []any{"+approved"}}}
	write := func(n string, result map[string]any) {
		result["filePath"] = p(n)
		tr.call("Write", map[string]any{"file_path": p(n), "content": "requested"}, result)
	}
	write("write-hunk", map[string]any{"userModified": true, "structuredPatch": added})
	write("write-content-as-asked", map[string]any{"userModified": true, "content": "requested", "structuredPatch": added})
	write("write-no-flag", map[string]any{"structuredPatch": added})

	old := func(n string) map[string]any {
		tr.write(p(n), "old")
		return map[string]any{"filePath": p(n), "originalFile": "old"}
	}
	edit := map[string]any{"old_string": "old", "new_string": "requested"}
	input := func(n string) map[string]any {
		return map[string]any{"file_path": p(n), "old_string": "old", "new_string": "requested"}
	}
	r := old("edit-no-strings")
	r["userModified"] = true
	tr.call("Edit", input("edit-no-strings"), r)
	r = old("multi-other")
	r["oldString"], r["newString"] = "old", "approved"
	tr.call("MultiEdit", map[string]any{"file_path": p("multi-other"), "edits": []any{edit}}, r)
	r = old("multi-other-edits")
	r["edits"] = []any{map[string]any{"old_string": "old", "new_string": "approved"}}
	tr.call("MultiEdit", map[string]any{"file_path": p("multi-other-edits"), "edits": []any{edit}}, r)
	r = old("multi-amended")
	r["userModified"] = true
	tr.call("MultiEdit", map[string]any{"file_path": p("multi-amended"), "edits": []any{edit}}, r)
	old("said-in-text")
	tr.callSaying("Edit", input("said-in-text"),
		"The file has been updated.  The user modified your proposed changes before accepting them.", false, nil)
	tr.callSaying("Write", map[string]any{"file_path": p("write-said"), "content": "requested"},
		"The user modified your proposed changes before accepting them.", false, nil)
	old("stale")
	tr.callSaying("Edit", input("stale"),
		"Updated. (note: the file had been modified on disk since you last read it)", false, nil)
	// A result for another file confirms neither.
	tr.call("Write", map[string]any{"file_path": p("asked"), "content": "requested"},
		map[string]any{"type": "create", "filePath": p("reported"), "content": "requested"})
	tr.write(p("read-asked"), "old")
	tr.call("Read", map[string]any{"file_path": p("read-asked")}, map[string]any{"type": "text", "file": map[string]any{
		"filePath": p("read-other"), "content": "requested", "numLines": 1, "startLine": 1, "totalLines": 1}})
	// What the user amended, as the result reports it applied.
	r = old("applied")
	r["userModified"], r["oldString"], r["newString"] = true, "old", "approved"
	tr.call("Edit", input("applied"), r)

	got := rebuildBoth(t, tr)
	notComplete(t, got, "requested", p("write-hunk"), p("write-content-as-asked"), p("edit-no-strings"), p("multi-other"),
		p("multi-other-edits"), p("multi-amended"), p("said-in-text"), p("write-said"), p("asked"), p("reported"), p("read-asked"), p("read-other"))
	notComplete(t, got, "", p("write-no-flag"), p("stale"))
	checkFiles(t, got, map[string]wantFile{p("applied"): {replay.VerdictPartial, "approved"}})
}

// Finding 6: adding doubt never raises what is claimed. A partial Read
// that disagrees must not turn a matching whole Read into a cleaner base.
func TestDoubtNeverRaisesAVerdictThroughAMatchingRead(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	for _, n := range []string{"plain", "doubted"} {
		tr.write(p(n), "a\r\nb\r\n")
		if n == "doubted" {
			tr.read(p(n), "z", 1, 1, 3)
		}
		tr.read(p(n), "a\nb\n", 1, 3, 3)
		tr.edit(p(n), "b", "B", nil, 2, []any{"-b", "+B"})
	}
	got := rebuildBoth(t, tr)
	wantVerdicts(t, got, map[string]replay.Verdict{p("plain"): replay.VerdictPartial, p("doubted"): replay.VerdictPartial})
}

// Codex's code mode says a script is still running in the same way.
func TestRunningCodexScriptIsUnfinished(t *testing.T) {
	dir := t.TempDir()
	tr := newTranscript(dir)
	tr.codexCall("exec", "run()", "Script running with cell ID 3\nWall time 10 seconds")
	tr.write(filepath.Join(dir, "later"), "x\n")
	notComplete(t, rebuildBoth(t, tr), "", filepath.Join(dir, "later"))
}

// A quoted notice does not leave a command running. Conflicting amendment
// text disqualifies its own write, but not an independent later write.
func TestQuotedNoticesDoNotCastDoubt(t *testing.T) {
	dir := t.TempDir()
	tr := newTranscript(dir)
	quoted := "Command running in background with ID: bg1.\nProcess running with session ID 4\nScript running with cell ID 5"
	tr.callSaying("Bash", map[string]any{"command": "python3 report.py"}, quoted, false,
		map[string]any{"stdout": quoted, "interrupted": false})
	tr.callSaying("Bash", map[string]any{"command": "python3 report.py"}, "Script running with cell ID 5", false, nil)
	tr.call("Agent", map[string]any{"prompt": "look", "run_in_background": true}, nil)
	// A result snippet quoting the amendment notice, beside a record that
	// says nothing was amended.
	tr.callSaying("Write", map[string]any{"file_path": filepath.Join(dir, "quoting"), "content": "q\n"},
		"The user modified your proposed changes before accepting them", false,
		map[string]any{"type": "create", "filePath": filepath.Join(dir, "quoting"), "content": "q\n", "userModified": false})
	tr.write(filepath.Join(dir, "later"), "x\n")
	checkFiles(t, rebuildBoth(t, tr), map[string]wantFile{
		filepath.Join(dir, "later"): {replay.VerdictComplete, "x\n"}, filepath.Join(dir, "quoting"): {replay.VerdictPartial, "q\n"},
	})
}

// The rule itself, over random histories: a call whose confirmation is
// spoiled, in any of the ways above, claims no more than the history
// without that call, and at most "partial" on its own account.
//
// Each way has transcripts of its own: some of them cast doubt on every
// file in a transcript, which would hide an over-claim made by another.
func TestUnconfirmedCallsClaimNothing(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("heredocs are recognised with POSIX paths only")
	}
	for kind := range 16 {
		t.Run(fmt.Sprintf("kind%02d", kind), func(t *testing.T) { spoiledClaimsNothing(t, kind) })
	}
}

func spoiledClaimsNothing(t *testing.T, kind int) {
	// More histories keep the positive controls populated now that Adds
	// can only be partial. The first 30 retain the original seed.
	const files = 90
	dir := t.TempDir()
	name := func(i int) string { return filepath.Join(dir, fmt.Sprintf("f%03d", i)) }
	plain, mixed := newTranscript(dir), newTranscript(dir)
	rng := rand.New(rand.NewPCG(7, uint64(kind)))
	for i := range files {
		p := name(i)
		content, known := "", false
		both := func(f func(*transcript)) { f(plain); f(mixed) }
		history := func() {
			switch rng.IntN(4) {
			case 0:
				content, known = fmt.Sprintf("a%d\nb%d\n", i, rng.IntN(100)), true
				both(func(tr *transcript) { tr.write(p, content) })
			case 1:
				content, known = fmt.Sprintf("p%d\n", rng.IntN(100)), true
				both(func(tr *transcript) { tr.patch(addPatch(p, content), updated("A "+p)) })
			case 2:
				if known {
					n := strings.Count(content, "\n") + 1
					both(func(tr *transcript) { tr.read(p, content, 1, n, n) })
				}
			case 3:
				if known {
					first, rest, _ := strings.Cut(content, "\n")
					next := fmt.Sprintf("e%d", rng.IntN(100))
					both(func(tr *transcript) { tr.edit(p, first, next, nil, 1, []any{"-" + first, "+" + next}) })
					content = next + "\n" + rest
				}
			}
		}
		// spoil puts one unconfirmed call in the mixed transcript only.
		// Its request bytes are WEAK.
		spoil := func() {
			first := "a"
			if known {
				first, _, _ = strings.Cut(content, "\n")
			}
			id := fmt.Sprintf("tu_spoil_%03d", i)
			write := map[string]any{"file_path": p, "content": "WEAK\n"}
			heredoc := map[string]any{"command": "cat > " + p + " <<'EOF'\nWEAK\nEOF"}
			edit := map[string]any{"file_path": p, "old_string": first, "new_string": "WEAK"}
			swap := func(result map[string]any, hunk map[string]any) {
				result["filePath"], result["structuredPatch"] = p, []any{hunk}
				mixed.call("Edit", edit, result)
			}
			applied := func(original string, hunk map[string]any) {
				swap(map[string]any{"oldString": first, "newString": "WEAK", "originalFile": original}, hunk)
			}
			switch kind {
			case 0:
				mixed.patch(addPatch(p, "WEAK"), updated("A "+p+"x"))
			case 1:
				mixed.patch(addPatch(p, "WEAK"), updated("D "+p))
			case 2:
				mixed.patch(addPatch(p, "WEAK"), updated())
			case 3:
				mixed.use(id, "Bash", heredoc)
				mixed.answer("Command running in background with ID: bg.", map[string]any{"backgroundTaskId": "bg"}, id)
			case 4:
				mixed.use(id, "Bash", heredoc)
				mixed.answer("", map[string]any{"interrupted": true}, id)
			case 5:
				mixed.use(id, "Write", write)
				mixed.use(id, "Write", map[string]any{"file_path": p + ".twin", "content": "WEAK\n"})
				mixed.answer("ok", nil, id)
			case 6:
				mixed.use(id, "Write", write)
				mixed.answer("ok", nil, id)
				mixed.answer("ok", nil, id)
			case 7:
				applied(first+"\n", map[string]any{"oldStart": 1, "newStart": 1, "lines": []any{"-" + first, "+WEAK", "-tail"}})
			case 8:
				applied("", map[string]any{"oldStart": 1, "newStart": 1, "oldLines": 2, "newLines": 2, "lines": []any{"-" + first, "+WEAK"}})
			case 9:
				const marker = `\ No newline at end of file`
				applied("", map[string]any{"oldStart": 1, "newStart": 1, "lines": []any{"-" + first, marker, "+WEAK", marker}})
			case 10:
				mixed.call("Write", write, map[string]any{"filePath": p, "userModified": true})
			case 11:
				mixed.call("Write", write, map[string]any{"filePath": p, "structuredPatch": []any{
					map[string]any{"oldStart": 1, "newStart": 1, "lines": []any{"+approved"}}}})
			case 12:
				swap(map[string]any{"userModified": true, "originalFile": content}, map[string]any{"newStart": 1})
			case 13:
				mixed.call("MultiEdit", map[string]any{"file_path": p, "edits": []any{map[string]any{"old_string": first, "new_string": "WEAK"}}},
					map[string]any{"filePath": p, "oldString": first, "newString": "approved", "originalFile": content})
			case 14:
				mixed.callSaying("Write", write, "The user modified your proposed changes before accepting them.", false, nil)
			case 15:
				mixed.call("Write", map[string]any{"file_path": p + ".asked", "content": "WEAK\n"},
					map[string]any{"filePath": p, "content": "WEAK\n"})
			}
		}
		for range rng.IntN(3) {
			history()
		}
		spoil()
		for range rng.IntN(3) {
			history()
		}
	}
	before, after := rebuildBoth(t, plain), rebuildBoth(t, mixed)

	seen := map[replay.Verdict]int{}
	for i := range files {
		key := filepath.ToSlash(name(i))
		b, a := before[key], after[key]
		seen[b.Verdict]++
		if claims(a.Verdict) > max(claims(b.Verdict), claims(replay.VerdictPartial)) ||
			a.Verdict == replay.VerdictDeleted && b.Verdict != replay.VerdictDeleted {
			t.Errorf("f%03d: %q %q became %s %q %v", i, b.Verdict, b.Content, a.Verdict, a.Content, a.Reasons)
		}
		// Kinds 7 to 9 report WEAK as applied, so it may be shown, but only
		// in a file not called whole. No other kind reports it at all
		// except 11, whose request no amendment flag disowns.
		reported := kind >= 7 && kind <= 9 || kind == 11
		if strings.Contains(string(a.Content), "WEAK") && (!reported || claims(a.Verdict) > claims(replay.VerdictPartial)) {
			t.Errorf("f%03d: unconfirmed bytes: %s %q %v", i, a.Verdict, a.Content, a.Reasons)
		}
	}
	if seen[replay.VerdictComplete] < 5 || seen[""] < 3 {
		t.Fatalf("thin histories: %v", seen)
	}
}
