// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay_test

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/marcelocantos/mnemo/internal/replay"
)

func TestUnstructuredDenialIsNotSuccess(t *testing.T) {
	dir := t.TempDir()
	tr := newTranscript(dir)
	p := filepath.Join(dir, "edit")
	tr.read(p, "before", 1, 1, 1)
	tr.use("rejected", "Edit", map[string]any{"file_path": p, "old_string": "before", "new_string": "after"})
	tr.answer("Error: Permission denied", nil, "rejected")
	delete(tr.entries[len(tr.entries)-1]["message"].(map[string]any)["content"].([]any)[0].(map[string]any), "is_error")
	wantVerdicts(t, rebuildBoth(t, tr), map[string]replay.Verdict{p: replay.VerdictPartial})
}

func TestEditMustExplainEntireTransition(t *testing.T) {
	dir := t.TempDir()
	tr := newTranscript(dir)
	want := map[string]replay.Verdict{}
	for _, kind := range []string{"extra-removal", "extra-removal-no-pre", "replace-all"} {
		p := filepath.Join(dir, kind)
		tr.write(p, "from\ntail\n")
		h := map[string]any{"oldStart": 1, "newStart": 1, "oldLines": 2, "newLines": 1, "lines": []string{"-from", "-tail", "+to"}}
		if kind == "replace-all" {
			h["oldLines"] = 1
			h["lines"] = []string{"-from", "+to"}
		}
		var pre any = "from\ntail\n"
		if kind == "extra-removal-no-pre" {
			pre = nil
		}
		tr.call("Edit", map[string]any{"file_path": p, "old_string": "from", "new_string": "to", "replace_all": kind == "replace-all"}, editResult(p, "from", "to", pre, h))
		want[p] = replay.VerdictPartial
	}
	wantVerdicts(t, rebuildBoth(t, tr), want)
}

func TestShellCannotConfirmContent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX heredocs")
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "file")
	q := filepath.Join(dir, "later")
	for _, kind := range []string{"notice", "amended", "inspection", "plain"} {
		t.Run(kind, func(t *testing.T) {
			tr := newTranscript(dir)
			cmd := "cat > " + p + " <<'EOF'\nrequested\nEOF"
			text := ""
			result := map[string]any{"stdout": "", "stderr": "", "interrupted": false}
			if kind == "notice" {
				text = "Command running in background with ID: bg."
			}
			if kind == "amended" || kind == "inspection" {
				result["userModified"] = true
			}
			if kind == "inspection" {
				tr.write(p, "before")
				cmd = "cat " + p
			}
			tr.callSaying("Bash", map[string]any{"command": cmd}, text, false, result)
			if kind == "notice" {
				tr.write(q, "later")
			}
			got := rebuildBoth(t, tr)
			notComplete(t, got, "", p)
			if kind == "notice" {
				wantVerdicts(t, got, map[string]replay.Verdict{q: replay.VerdictPartial})
			}
		})
	}
}

func TestMatchingReadPreservesBOMDespiteDoubt(t *testing.T) {
	dir := t.TempDir()
	tr := newTranscript(dir)
	want := map[string]wantFile{}
	for _, kind := range []string{"plain", "doubt", "bom", "bom-doubt"} {
		p := filepath.Join(dir, kind)
		nl := "\r\n"
		if kind == "bom" || kind == "bom-doubt" {
			nl = "\n"
		}
		tr.write(p, "\ufefffrom"+nl+"tail"+nl)
		if kind == "doubt" || kind == "bom-doubt" {
			tr.read(p, "other", 1, 1, 3)
		}
		tr.read(p, "from\ntail\n", 1, 3, 3)
		tr.edit(p, "from", "to", nil, 1, []any{"-from", "+to"})
		want[p] = wantFile{replay.VerdictPartial, "\ufeffto" + nl + "tail" + nl}
	}
	checkFiles(t, rebuildBoth(t, tr), want)
}

func TestPatchExtraResultPathDoubtsExistingImage(t *testing.T) {
	dir := t.TempDir()
	tr := newTranscript(dir)
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	tr.write(b, "old")
	tr.patch(addPatch(a, "new"), updated("A "+a, "A "+b))
	got := rebuildBoth(t, tr)
	notComplete(t, got, "new", a)
	checkFiles(t, got, map[string]wantFile{b: {replay.VerdictPartial, "old"}})
}

// Generate records just outside the accepted schemas, including results
// with a complete valid record embedded in an unknown operation.
func TestOutsideAllowlistNeverCertifies(t *testing.T) {
	dir := t.TempDir()
	tr := newTranscript(dir)
	rng := rand.New(rand.NewPCG(11, 17))
	want := map[string]replay.Verdict{}
	for i := range 240 {
		p := filepath.Join(dir, fmt.Sprint(i))
		tr.write(p, "before")
		body := fmt.Sprint(rng.Uint64())
		tool := "Write"
		input := map[string]any{"file_path": p, "content": body}
		result := map[string]any{"type": "create", "filePath": p, "content": body, "userModified": false}
		switch rng.IntN(3) {
		case 1:
			tool = "Edit"
			input = map[string]any{"file_path": p, "old_string": "before", "new_string": body}
			result = editResult(p, "before", body, nil, map[string]any{"oldStart": 1, "newStart": 1, "oldLines": 1, "newLines": 1, "lines": []string{"-before", `\ No newline at end of file`, "+" + body, `\ No newline at end of file`}})
		case 2:
			tool = "Read"
			input = map[string]any{"file_path": p}
			result = map[string]any{"type": "text", "file": map[string]any{"filePath": p, "content": body, "numLines": 1, "startLine": 1, "totalLines": 1}}
		}
		switch rng.IntN(7) {
		case 0:
			result = nil
		case 1:
			result["type"] = body
		case 2:
			result[body] = rng.Uint64()
		case 3:
			result["userModified"] = true
		case 4:
			result["backgroundTaskId"] = body
		case 5:
			result["paths"] = []string{p, p + body}
		case 6:
			result = map[string]any{body: result}
		}
		tr.call(tool, input, result)
		want[p] = replay.VerdictPartial
	}
	wantVerdicts(t, rebuildBoth(t, tr), want)
}

// Two valid hunks do not explain a change in the untouched gap or tail.
func TestWriteUpdateAccountsForUnchangedSpans(t *testing.T) {
	dir := t.TempDir()
	tr := newTranscript(dir)
	want := map[string]wantFile{}
	for _, tc := range []struct {
		name, body string
		verdict    replay.Verdict
	}{
		{"valid", "A\nb\nC\nd\n", replay.VerdictComplete},
		{"gap", "A\nB\nC\nd\n", replay.VerdictPartial},
		{"tail", "A\nb\nC\n", replay.VerdictPartial},
	} {
		p := filepath.Join(dir, tc.name)
		tr.call("Write", map[string]any{"file_path": p, "content": tc.body}, map[string]any{
			"type": "update", "filePath": p, "content": tc.body, "originalFile": "a\nb\nc\nd\n", "userModified": false,
			"structuredPatch": []any{
				map[string]any{"oldStart": 1, "oldLines": 1, "newStart": 1, "newLines": 1, "lines": []string{"-a", "+A"}},
				map[string]any{"oldStart": 3, "oldLines": 1, "newStart": 3, "newLines": 1, "lines": []string{"-c", "+C"}},
			},
		})
		want[p] = wantFile{tc.verdict, tc.body}
	}
	checkFiles(t, rebuildBoth(t, tr), want)
}
