// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay_test

import (
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/mnemo/internal/replay"
)

// A verdict is earned by a chain: a whole image, then edits that apply to
// it exactly. These go through ingestion, because what may join the chain
// is decided where the transcript is read.

func (tr *transcript) grokRead(path, text string) {
	tr.callSaying("read_file", map[string]any{"target_file": path}, text, false, nil)
}

// edit records an Edit result. original is the pre-image ("" for the
// empty one Claude sometimes records) or nil; hunk is nil or the lines of
// one hunk starting at line at.
func (tr *transcript) edit(path, old, new string, original any, at int, hunk []any) {
	result := map[string]any{"filePath": path, "oldString": old, "newString": new, "originalFile": original, "replaceAll": false}
	h := map[string]any{"oldStart": at, "newStart": at}
	if hunk != nil {
		h["lines"] = hunk
		oldLines, newLines := 0, 0
		for _, raw := range hunk {
			line := raw.(string)
			if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "-") {
				oldLines++
			}
			if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "+") {
				newLines++
			}
		}
		h["oldLines"], h["newLines"] = oldLines, newLines
	}
	result["structuredPatch"] = []any{h}
	tr.call("Edit", map[string]any{"file_path": path, "old_string": old, "new_string": new}, result)
}

type wantFile struct {
	verdict replay.Verdict
	content string
}

func checkFiles(t *testing.T, got map[string]replay.FileResult, want map[string]wantFile) {
	t.Helper()
	for p, w := range want {
		r := got[filepath.ToSlash(p)]
		if r.Verdict != w.verdict || string(r.Content) != w.content {
			t.Errorf("%s: %q %q %v, want %s %q", filepath.Base(p), r.Verdict, r.Content, r.Reasons, w.verdict, w.content)
		}
	}
}

// Nothing is made out of what is missing: a hunk with no surviving line
// does not show an empty file.
func TestHunkNeverShowsAnEmptyFile(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	tr.edit(p("no-base"), "five\n", "", nil, 5, []any{"-five"})
	tr.edit(p("no-lines"), "five\n", "", nil, 5, nil)
	tr.edit(p("garbled"), "five\n", "", nil, 5, []any{"five", ""})
	tr.write(p("kept"), "one\ntwo\n")
	tr.edit(p("kept"), "two\n", "", nil, 2, []any{"-two"})
	tr.write(p("sound"), "one\ntwo\n")
	tr.edit(p("sound"), "two\n", "", nil, 1, []any{" one", "-two"})

	checkFiles(t, rebuildSessions(t, "", map[string]*transcript{"replay-hunks": tr}), map[string]wantFile{
		p("no-base"): {replay.VerdictNone, ""}, p("no-lines"): {replay.VerdictNone, ""},
		p("garbled"): {replay.VerdictNone, ""}, p("kept"): {replay.VerdictPartial, "one\n"},
		p("sound"): {replay.VerdictComplete, "one\n"},
	})
}

// Reads that are not a whole image never add up to one.
func TestReadsNeverAddUpToAFile(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	tr.grokRead(p("grok-and-claude"), "1→one\n2→two\nthree")
	tr.read(p("grok-and-claude"), "three", 3, 1, 3)
	tr.read(p("inconsistent"), "one\ntwo", 1, 1, 3)
	tr.read(p("inconsistent"), "three", 3, 1, 3)
	tr.read(p("two-halves"), "one", 1, 1, 2)
	tr.read(p("two-halves"), "two", 2, 1, 2)
	tr.call("Read", map[string]any{"file_path": p("capped")}, map[string]any{"type": "text", "file": map[string]any{
		"filePath": p("capped"), "content": "one", "numLines": 1, "startLine": 1, "totalLines": 1, "truncatedByTokenCap": true}})
	// An empty pre-image beside an edit far down the file is one that
	// was left out, not an empty file.
	tr.edit(p("left-out"), "", "new", "", 1170, []any{"+new"})

	want := map[string]wantFile{}
	for _, n := range []string{"grok-and-claude", "inconsistent", "two-halves", "capped", "left-out"} {
		want[p(n)] = wantFile{replay.VerdictNone, ""}
	}
	checkFiles(t, rebuildSessions(t, "", map[string]*transcript{"replay-joins": tr}), want)
}

// The last line of a Grok read counts, under either spelling.
func TestGrokReadContradictsOnAnyLine(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	for _, n := range []string{"alias", "same", "alias-agrees", "same-agrees"} {
		tr.write(p(n), "one\ntwo")
	}
	tr.grokRead(p("ALIAS"), "1→one\n2→different")
	tr.grokRead(p("same"), "1→one\ndifferent")
	tr.grokRead(p("ALIAS-AGREES"), "1→one\ntwo\n")
	tr.grokRead(p("same-agrees"), "1→one\ntwo")

	checkFiles(t, rebuildSessions(t, "", map[string]*transcript{"replay-grok": tr}), map[string]wantFile{
		p("alias"): {replay.VerdictPartial, "one\ntwo"}, p("same"): {replay.VerdictPartial, "one\ntwo"},
		p("alias-agrees"): {replay.VerdictComplete, "one\ntwo"}, p("same-agrees"): {replay.VerdictComplete, "one\ntwo"},
	})
}

// A Read or pre-image that matches the chain leaves its exact bytes and
// its verdict alone. One that differs becomes the new base, in text.
func TestMatchingReadKeepsAnExactWrite(t *testing.T) {
	dir := t.TempDir()
	p := func(name string) string { return filepath.Join(dir, name) }
	tr := newTranscript(dir)
	for _, n := range []string{"plain", "differs", "pre-image"} {
		tr.write(p(n), "one\ntwo\n")
	}
	tr.write(p("crlf"), "one\r\ntwo\r\n")
	tr.read(p("plain"), "one\ntwo\n", 1, 3, 3)
	tr.read(p("crlf"), "one\ntwo\n", 1, 3, 3)
	tr.read(p("differs"), "uno\n", 1, 2, 2)
	tr.edit(p("pre-image"), "two", "TWO", "one\ntwo\n", 1, []any{" one", "-two", "+TWO"})

	checkFiles(t, rebuildSessions(t, "", map[string]*transcript{"replay-match": tr}), map[string]wantFile{
		p("plain"): {replay.VerdictComplete, "one\ntwo\n"}, p("crlf"): {replay.VerdictComplete, "one\r\ntwo\r\n"},
		p("differs"): {replay.VerdictCompleteText, "uno\n"}, p("pre-image"): {replay.VerdictComplete, "one\nTWO\n"},
	})
}

// lf is content as a Read or a pre-image records it.
func lf(content string) string { return strings.ReplaceAll(content, "\r\n", "\n") }

// rank orders what a verdict claims. A deletion is a claim of its own.
func rank(v replay.Verdict) int {
	return map[replay.Verdict]int{replay.VerdictPartial: 1, replay.VerdictSeedOnly: 2,
		replay.VerdictCompleteText: 3, replay.VerdictComplete: 4}[v]
}

// Random histories of one file each, rebuilt with and without weak
// evidence mixed in. Weak evidence never raises a verdict and none of its
// text reaches the content.
//
// A write to a path that can only be guessed casts doubt on every file in
// the transcript, so nothing could be seen to rise beside one. The check
// runs without such writes, and again with them.
func TestWeakTranscriptEvidenceNeverRaisesAVerdict(t *testing.T) {
	t.Run("per-file", func(t *testing.T) { weakEvidenceNeverRaises(t, false) })
	t.Run("unnamed-writers", func(t *testing.T) { weakEvidenceNeverRaises(t, true) })
}

func weakEvidenceNeverRaises(t *testing.T, unnamed bool) {
	const files = 300
	dir := t.TempDir()
	name := func(i int) string { return filepath.Join(dir, fmt.Sprintf("f%03d", i)) }
	plain, mixed := newTranscript(dir), newTranscript(dir)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range files {
		p, alias := name(i), filepath.Join(dir, fmt.Sprintf("F%03d", i))
		content, known := "", false
		// both records the same trusted call in each transcript.
		both := func(f func(*transcript)) { f(plain); f(mixed) }
		weak := func() {
			junk := "WEAK"
			if rng.IntN(2) == 0 && known {
				junk = lf(content) // agreement must not raise either
			}
			lines := strings.Count(junk, "\n") + 1
			switch rng.IntN(12) {
			case 0:
				mixed.read(p, junk, 1, lines, lines+2)
			case 1:
				mixed.read(p, junk, 1, lines+1, lines+1)
			case 2:
				mixed.grokRead(p, "1→"+junk)
			case 3:
				mixed.readImage(p)
			case 4:
				mixed.call("Read", map[string]any{"file_path": p}, map[string]any{"type": "hologram"})
			case 5:
				mixed.call("Read", map[string]any{"file_path": p}, map[string]any{"type": "file_unchanged"})
			case 6:
				mixed.callSaying("Read", map[string]any{"file_path": p}, "File does not exist.", true, nil)
			case 7:
				mixed.read(alias, junk, 1, lines, lines)
			case 8:
				mixed.write(alias, junk)
			case 9:
				mixed.callSaying("Write", map[string]any{"file_path": p, "content": "WEAK"}, "denied", true, nil)
			case 10:
				if unnamed {
					mixed.write(filepath.Base(p), "WEAK") // path only guessable
				}
			case 11:
				mixed.grokRead(alias, "1→"+junk)
			}
		}
		for range 1 + rng.IntN(7) {
			for rng.IntN(3) == 0 {
				weak()
			}
			// A whole Read of what is there, then an edit: what a later
			// doubt, or an earlier one, must not turn into a better base.
			if known && rng.IntN(3) == 0 {
				n := strings.Count(content, "\n") + 1
				both(func(tr *transcript) { tr.read(p, lf(content), 1, n, n) })
				first, rest, _ := strings.Cut(content, "\n")
				first, crlf := strings.CutSuffix(first, "\r")
				next := fmt.Sprintf("r%d", rng.IntN(100))
				both(func(tr *transcript) { tr.edit(p, first, next, nil, 1, []any{"-" + first, "+" + next}) })
				content = next + map[bool]string{false: "\n", true: "\r\n"}[crlf] + rest
				continue
			}
			switch rng.IntN(6) {
			case 0, 1:
				// Some files have CRLF endings, which no Read shows.
				nl := []string{"\n", "\r\n"}[rng.IntN(2)]
				content, known = fmt.Sprintf("a%d%sb%d%s", i, nl, rng.IntN(100), nl), true
				both(func(tr *transcript) { tr.write(p, content) })
			case 2:
				if known {
					n := strings.Count(content, "\n") + 1
					both(func(tr *transcript) { tr.read(p, lf(content), 1, n, n) })
				}
			case 3, 4:
				// An edit of the first line, with or without a pre-image
				// and whether or not anything is known before it.
				first, rest, _ := strings.Cut(content, "\n")
				first, nl := strings.CutSuffix(first, "\r")
				end := map[bool]string{false: "\n", true: "\r\n"}[nl]
				if !known {
					first, rest = fmt.Sprintf("a%d", i), "tail\n"
				}
				var original any
				if rng.IntN(3) == 0 {
					original = lf(first + end + rest)
				}
				next := fmt.Sprintf("e%d", rng.IntN(100))
				both(func(tr *transcript) { tr.edit(p, first, next, original, 1, []any{"-" + first, "+" + next}) })
				content, known = next+end+rest, known || original != nil
			case 5:
				both(func(tr *transcript) { tr.call("Delete", map[string]any{"file_path": p}, nil) })
				content, known = "", false
			}
		}
		for rng.IntN(2) == 0 {
			weak()
		}
		// Every file exists in the mixed transcript.
		if rng.IntN(4) == 0 {
			weak()
		}
	}
	before := rebuildSessions(t, "", map[string]*transcript{"replay-plain": plain})
	after := rebuildSessions(t, "", map[string]*transcript{"replay-mixed": mixed})

	seen := map[replay.Verdict]int{}
	lowered := 0
	for i := range files {
		key := filepath.ToSlash(name(i))
		b, inPlain := before[key]
		a := after[key]
		if !inPlain {
			b.Verdict = replay.VerdictNone
		}
		if a.Verdict == "" {
			a.Verdict = replay.VerdictNone
		}
		seen[b.Verdict]++
		if rank(a.Verdict) < rank(b.Verdict) {
			lowered++
		}
		if rank(a.Verdict) > rank(b.Verdict) || a.Verdict == replay.VerdictDeleted && b.Verdict != replay.VerdictDeleted {
			t.Errorf("f%03d: weak evidence turned %s %q into %s %q %v", i, b.Verdict, b.Content, a.Verdict, a.Content, a.Reasons)
		}
		if strings.Contains(string(a.Content), "WEAK") {
			t.Errorf("f%03d: weak text reached the content: %q", i, a.Content)
		}
	}
	// The histories have to exercise something for this to mean anything.
	if seen[replay.VerdictComplete] < 20 || seen[replay.VerdictNone] < 10 || seen[replay.VerdictDeleted] != 0 || seen[replay.VerdictPartial] < 5 ||
		seen[replay.VerdictCompleteText] < 2 || lowered < 20 {
		t.Fatalf("thin histories: %v, %d lowered", seen, lowered)
	}
}
