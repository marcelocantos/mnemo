// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const evPath = "/home/u/.config/terms"

func evAt(sec int, e Evidence) Evidence {
	e.Time = time.Date(2026, 12, 24, 8, 0, sec, 0, time.UTC)
	e.Seq = int64(sec)
	e.Path = evPath
	e.SessionID = "sess-0001"
	return e
}

func full(sec int, body, origin string) Evidence {
	return evAt(sec, Evidence{Kind: EvFull, Content: []byte(body), Origin: origin, link: true})
}

func delta(sec int, old, new string) Evidence {
	return evAt(sec, Evidence{Kind: EvDelta, Old: old, New: new, Origin: "Edit", link: true})
}

func opaque(sec int) Evidence {
	return evAt(sec, Evidence{Kind: EvOpaque, Origin: "shell command may have changed the file (sed)"})
}

func TestRebuildCompleteNeedsBaseAndEveryEdit(t *testing.T) {
	r := Rebuild(evPath, []Evidence{
		full(1, "a\nb\nc\n", "Write"),
		delta(2, "b", "B"),
		delta(3, "c", "C"),
	})
	if r.Verdict != VerdictComplete || string(r.Content) != "a\nB\nC\n" {
		t.Fatalf("verdict=%s content=%q reasons=%v", r.Verdict, r.Content, r.Reasons)
	}
	if r.DeltasApplied != 2 || r.Base != "Write" {
		t.Fatalf("deltas=%d base=%q", r.DeltasApplied, r.Base)
	}
}

// The 2026-12-24 mistake: one logged change, no observed base, staged as
// complete. With no full image there is nothing to call complete.
func TestRebuildEditWithoutBaseIsNeverComplete(t *testing.T) {
	r := Rebuild(evPath, []Evidence{delta(1, "old line", "new line")})
	if r.Verdict != VerdictNone || r.Content != nil {
		t.Fatalf("verdict=%s content=%q", r.Verdict, r.Content)
	}
	if len(r.Reasons) != 1 || !strings.Contains(r.Reasons[0], "no base") {
		t.Fatalf("reasons=%v", r.Reasons)
	}
}

func TestRebuildPartialReadIsNotABase(t *testing.T) {
	r := Rebuild(evPath, []Evidence{
		evAt(1, Evidence{Kind: EvCheck, StartLine: 1, Lines: []string{"# header", "# more"}, TotalLines: 14, Origin: "Read (part of the file)"}),
		delta(2, "# more", "# less"),
	})
	if r.Verdict == VerdictComplete || r.Verdict == VerdictPartial {
		t.Fatalf("two of fourteen lines became a %s file: %q", r.Verdict, r.Content)
	}
}

func TestRebuildShellChangeLowersVerdictUntilSeenWhole(t *testing.T) {
	evs := []Evidence{
		full(1, "a\nb\n", "Write"),
		opaque(2),
		delta(3, "a", "A"),
	}
	r := Rebuild(evPath, evs)
	if r.Verdict != VerdictPartial {
		t.Fatalf("verdict=%s after an unrecorded change", r.Verdict)
	}
	if len(r.Reasons) != 1 || !strings.Contains(r.Reasons[0], "sed") {
		t.Fatalf("reasons=%v", r.Reasons)
	}

	evs = append(evs, full(4, "A\nb\nz\n", "Write"), delta(5, "z", "Z"))
	r = Rebuild(evPath, evs)
	if r.Verdict != VerdictComplete || string(r.Content) != "A\nb\nZ\n" {
		t.Fatalf("verdict=%s content=%q reasons=%v", r.Verdict, r.Content, r.Reasons)
	}
	if len(r.Notes) == 0 {
		t.Fatal("the healed gap must stay on record as a note")
	}
}

func TestRebuildAnchorProblems(t *testing.T) {
	r := Rebuild(evPath, []Evidence{full(1, "a\nb\n", "Write"), delta(2, "zzz", "y")})
	if r.Verdict != VerdictPartial || string(r.Content) != "a\nb\n" {
		t.Fatalf("missing anchor: verdict=%s content=%q", r.Verdict, r.Content)
	}

	r = Rebuild(evPath, []Evidence{full(1, "x\nx\n", "Write"), delta(2, "x", "y")})
	if r.Verdict != VerdictPartial {
		t.Fatalf("an anchor the tool would have refused as ambiguous gave %s", r.Verdict)
	}

	all := delta(2, "x", "y")
	all.ReplaceAll = true
	r = Rebuild(evPath, []Evidence{full(1, "x\nx\n", "Write"), all})
	if r.Verdict != VerdictComplete || string(r.Content) != "y\ny\n" {
		t.Fatalf("replace_all: verdict=%s content=%q", r.Verdict, r.Content)
	}
}

func TestRebuildCheckDisagreement(t *testing.T) {
	hunk := evAt(3, Evidence{Kind: EvCheck, StartLine: 2, Lines: []string{"B", "c"}, Origin: "Edit result hunk"})
	r := Rebuild(evPath, []Evidence{full(1, "a\nb\nc\n", "Write"), delta(2, "b", "B"), hunk})
	if r.Verdict != VerdictComplete || r.ChecksPassed != 1 {
		t.Fatalf("agreeing check: verdict=%s checks=%d reasons=%v", r.Verdict, r.ChecksPassed, r.Reasons)
	}

	hunk.Lines = []string{"B", "something else"}
	r = Rebuild(evPath, []Evidence{full(1, "a\nb\nc\n", "Write"), delta(2, "b", "B"), hunk})
	if r.Verdict != VerdictPartial {
		t.Fatalf("a result that contradicts the replay gave %s", r.Verdict)
	}
}

// Partial reads are comparisons. However many lines they cover between
// them, they are not an image of the file.
func TestRebuildPartialReadsAreNeverJoined(t *testing.T) {
	first := evAt(1, Evidence{Kind: EvCheck, StartLine: 1, Lines: []string{"a", "b"}, TotalLines: 4, Origin: "Read (part of the file)"})
	rest := evAt(3, Evidence{Kind: EvCheck, StartLine: 3, Lines: []string{"c", ""}, TotalLines: 4, Origin: "Read (part of the file)"})
	r := Rebuild(evPath, []Evidence{first, rest})
	if r.Verdict != VerdictNone || r.Content != nil {
		t.Fatalf("verdict=%s content=%q", r.Verdict, r.Content)
	}
}

func TestRebuildAppendAndDelete(t *testing.T) {
	app := evAt(2, Evidence{Kind: EvDelta, New: "c\n", Append: true, Origin: "shell heredoc append", candidate: true})
	r := Rebuild(evPath, []Evidence{full(1, "a\nb\n", "shell heredoc write"), app})
	if r.Verdict != VerdictPartial || string(r.Content) != "a\nb\nc\n" {
		t.Fatalf("append: verdict=%s content=%q", r.Verdict, r.Content)
	}
	r = Rebuild(evPath, []Evidence{app})
	if r.Verdict != VerdictNone {
		t.Fatalf("an append with no base gave %s", r.Verdict)
	}
	r = Rebuild(evPath, []Evidence{full(1, "a\n", "Write"), evAt(2, Evidence{Kind: EvAbsent, Origin: "Delete", link: true})})
	if r.Verdict != VerdictDeleted || r.Content != nil {
		t.Fatalf("delete: verdict=%s", r.Verdict)
	}
}

// A seed with nothing recorded after it is the seed, not a finding. In
// the 2026-12-24 measurement 96 of 1,472 files changed between two
// commits with no tool call or command ever naming them.
func TestRebuildSeedAloneIsNotComplete(t *testing.T) {
	seed := SeedEvidence(evPath, []byte("a\nb\n"), time.Date(2026, 12, 23, 8, 45, 0, 0, time.UTC), "backup")
	r := Rebuild(evPath, []Evidence{seed})
	if r.Verdict != VerdictSeedOnly || string(r.Content) != "a\nb\n" {
		t.Fatalf("verdict=%s content=%q", r.Verdict, r.Content)
	}
	r = Rebuild(evPath, []Evidence{seed, delta(1, "b", "B")})
	if r.Verdict != VerdictComplete || string(r.Content) != "a\nB\n" {
		t.Fatalf("seed plus a recorded edit: verdict=%s content=%q", r.Verdict, r.Content)
	}
	r = Rebuild(evPath, []Evidence{seed, opaque(1)})
	if r.Verdict != VerdictPartial {
		t.Fatalf("seed then an unrecorded change: verdict=%s", r.Verdict)
	}
}

// Seen 2026-12-24: two files rebuilt from whole-file Reads differed from
// disk by 29 and 30 carriage returns. A Read is the right text, not the
// right bytes, and the verdict says which.
func TestRebuildReadBaseIsTextComplete(t *testing.T) {
	read := full(1, "a\nb\n", "Read (whole file)")
	read.TextOnly = true
	r := Rebuild(evPath, []Evidence{read, delta(2, "b", "B")})
	if r.Verdict != VerdictCompleteText || string(r.Content) != "a\nB\n" {
		t.Fatalf("verdict=%s content=%q", r.Verdict, r.Content)
	}
	// A later byte-exact image restores the stronger verdict.
	r = Rebuild(evPath, []Evidence{read, full(3, "x\n", "Write")})
	if r.Verdict != VerdictComplete {
		t.Fatalf("after a Write: verdict=%s", r.Verdict)
	}
}

func TestRebuildUncertainIntervals(t *testing.T) {
	late := full(4, "stale", "Read")
	late.Requested = full(1, "", "").Time
	late.SessionID = "other"
	open := opaque(1)
	open.Unfinished = true
	tied := full(2, "other", "Write")
	tied.SessionID = "other"
	for _, evs := range [][]Evidence{
		{full(2, "new", "Write"), late},
		{full(2, "one", "Write"), tied},
		{open, full(2, "later", "Write")},
		{full(1, "", "Write"), opaque(2), delta(3, "", "lost")},
		{SeedEvidence(evPath, []byte("base"), full(2, "", "").Time, "backup"), late},
	} {
		if r := Rebuild(evPath, evs); r.Verdict != VerdictPartial {
			t.Errorf("%+v became %s", evs, r.Verdict)
		}
	}
	if r := Rebuild(evPath, []Evidence{opaque(2), late, full(5, "verified", "Write")}); r.Verdict != VerdictComplete {
		t.Errorf("later full observation did not restore confidence: %+v", r)
	}
}

func TestWindowCutoff(t *testing.T) {
	late := full(5, "future", "Write")
	late.Requested = full(2, "", "").Time
	first := full(1, "base", "Write")
	first.Requested = first.Time
	history := Timeline{Paths: map[string][]Evidence{evPath: {first, late}}}
	end := full(3, "", "").Time
	r := Rebuild(evPath, history.Window(evPath, nil, &end))
	if r.Verdict != VerdictPartial || string(r.Content) != "base" || r.AsOf.After(end) {
		t.Fatalf("future result leaked: %+v", r)
	}
}

func TestTruncationAndMissingEditAreNotBases(t *testing.T) {
	row := evidenceRow{tool: "Read", source: "claude", requests: 1, results: 1, filePath: evPath}
	row.isErr.Valid = true
	row.result.Valid = true
	row.result.String = `{"type":"text","file":{"numLines":1,"totalLines":1,"startLine":1,"content":"` + strings.Repeat("x", maxExactLine) + `"}}`
	if r := Rebuild(evPath, []Evidence{readEvidence(evAt(1, Evidence{}), row)}); r.Verdict != VerdictNone {
		t.Fatal(r.Verdict)
	}
	row.tool = "Edit"
	row.result.String = `{"originalFile":"before"}`
	if r := Rebuild(evPath, fileToolEvidence(evAt(1, Evidence{}), row)); r.Verdict != VerdictPartial {
		t.Fatal(r.Verdict)
	}
	row.input.String = `{"file_path":"/home/u/.config/terms","old_string":"a","new_string":"b","replace_all":true}`
	row.result.String = `{"originalFile":"aa","oldString":"a","newString":"b","replaceAll":false}`
	if r := Rebuild(evPath, fileToolEvidence(evAt(1, Evidence{}), row)); r.Verdict != VerdictPartial {
		t.Fatal(r.Verdict)
	}
	row.result.String = `{"filePath":"/home/u/.config/terms","originalFile":"aa","oldString":"a","newString":"b","replaceAll":true}`
	if r := Rebuild(evPath, fileToolEvidence(evAt(1, Evidence{}), row)); r.Verdict != VerdictPartial {
		t.Fatal(r)
	}
	row.result.String = `{"filePath":"/home/u/.config/terms","originalFile":"aa","oldString":"a","newString":"b","replaceAll":true,"structuredPatch":[{"oldStart":1,"newStart":1,"oldLines":1,"newLines":1,"lines":["-aa","\\ No newline at end of file","+bb","\\ No newline at end of file"]}]}`
	// Use a native absolute path for the positive control on Windows.
	row.filePath = filepath.Join(t.TempDir(), "terms")
	pathJSON, _ := json.Marshal(row.filePath)
	row.input.String = strings.ReplaceAll(row.input.String, `"/home/u/.config/terms"`, string(pathJSON))
	row.result.String = strings.ReplaceAll(row.result.String, `"/home/u/.config/terms"`, string(pathJSON))
	row.resText = sql.NullString{String: "The file " + row.filePath + " has been updated successfully.", Valid: true}
	if r := Rebuild(row.filePath, fileToolEvidence(evAt(1, Evidence{}), row)); r.Verdict != VerdictCompleteText || string(r.Content) != "bb" {
		t.Fatal(r)
	}
}

func TestPatchEvidenceNeverFlattensUpdates(t *testing.T) {
	row := evidenceRow{tool: "apply_patch", cwd: "/repo"}
	row.text.String = "*** Begin Patch\n*** Update File: old\n*** Move to: new\n@@\n-a\n+b\n@@\n-c\n+d\n*** Add File: blank\n+\n*** End Patch"
	row.isErr.Valid = true
	row.resText.String = "Success. Updated the following files:\nM new\nA blank"
	got := fileToolEvidence(evAt(1, Evidence{}), row)
	if len(got) != 3 || got[0].Kind != EvOpaque || got[1].Kind != EvOpaque || got[1].Path != filepath.FromSlash("/repo/new") || got[2].Kind != EvFull || string(got[2].Content) != "\n" {
		t.Fatalf("%+v", got)
	}
	row.isErr.Valid = false
	for _, e := range fileToolEvidence(evAt(1, Evidence{}), row) {
		if e.Kind != EvOpaque {
			t.Fatal(e)
		}
	}
}

func TestRebuildTextOnlyMultilineReplaceAll(t *testing.T) {
	read := full(1, "x\nx\n", "Read")
	read.TextOnly = true
	change := delta(2, "x\n", "new\n")
	change.ReplaceAll = true
	if r := Rebuild(evPath, []Evidence{read, change}); r.Verdict != VerdictPartial {
		t.Fatal(r)
	}
}

// Each of these once produced a complete verdict over bytes the tool may
// not have left behind.
func TestRebuildInexactBytesAreNotComplete(t *testing.T) {
	lossy := full(1, "caf\ufffd\n", "Read (whole file)")
	lossy.TextOnly = true
	for name, evs := range map[string][]Evidence{
		"deletion at a line end":   {full(1, "a\nb\nc\n", "Write"), delta(2, "b", "")},
		"edit of a CRLF file":      {full(1, "a\r\nb\r\n", "Write"), delta(2, "b", "B")},
		"undecodable bytes":        {lossy},
		"undecodable, then edited": {lossy, delta(2, "caf", "Caf")},
	} {
		if r := Rebuild(evPath, evs); r.Verdict != VerdictPartial || len(r.Reasons) == 0 {
			t.Errorf("%s: verdict=%s reasons=%v", name, r.Verdict, r.Reasons)
		}
	}
	if r := Rebuild(evPath, []Evidence{full(1, "a\nb\nc\n", "Write"), delta(2, "b\n", "")}); r.Verdict != VerdictComplete || string(r.Content) != "a\nc\n" {
		t.Errorf("whole-line deletion: %+v", r)
	}
	seen := evAt(2, Evidence{Kind: EvCheck, StartLine: 1, Lines: []string{"a"}, Origin: "read_file"})
	if r := Rebuild(evPath, []Evidence{evAt(1, Evidence{Kind: EvAbsent, Origin: "Delete", link: true}), seen}); r.Verdict == VerdictDeleted {
		t.Errorf("a file read after its removal is still called deleted")
	}
}

// The rule itself, over random histories: evidence that is not a link, of
// any kind including one not yet invented, never raises a verdict and
// never supplies a byte.
func TestUnlinkedEvidenceNeverRaisesAVerdict(t *testing.T) {
	rank := map[Verdict]int{VerdictPartial: 1, VerdictSeedOnly: 2, VerdictCompleteText: 3, VerdictComplete: 4}
	rng := rand.New(rand.NewPCG(3, 4))
	lines := []string{"a", "b", "c", ""}
	pick := func() string { return lines[rng.IntN(len(lines))] }
	// Some images have CRLF endings, which a Read shows as LF.
	text := func() string {
		nl := []string{"\n", "\r\n"}[rng.IntN(2)]
		return pick() + nl + pick() + nl
	}
	kinds := []EvidenceKind{EvFull, EvDelta, EvCheck, EvOpaque, EvAbsent, EvSeen, EvMissing, "not-yet-invented"}
	// at gives each piece of evidence its own call, at a time that may
	// tie with or overlap another.
	seq := int64(0)
	at := func(e Evidence) Evidence {
		seq++
		sec := rng.IntN(40)
		e = evAt(sec, e)
		e.Seq = seq
		if rng.IntN(8) == 0 {
			e.Requested = e.Time.Add(-time.Duration(rng.IntN(10)) * time.Second)
		}
		return e
	}
	written := ""
	trusted := func() Evidence {
		switch rng.IntN(7) {
		case 0, 1:
			written = text()
			return at(Evidence{Kind: EvFull, link: true, Content: []byte(written), Origin: "Write"})
		case 2:
			// Often the Read shows just what was written.
			seen := written
			if seen == "" || rng.IntN(3) == 0 {
				seen = text()
			}
			return at(Evidence{Kind: EvFull, link: true, TextOnly: true, Content: []byte(strings.ReplaceAll(seen, "\r", "")), Origin: "Read"})
		case 3, 4:
			return at(Evidence{Kind: EvDelta, link: true, Old: pick(), New: pick(), Origin: "Edit"})
		case 5:
			return at(Evidence{Kind: EvAbsent, link: true, Origin: "Delete"})
		}
		return at(Evidence{Kind: EvFull, link: true, Seed: true, Content: []byte(text()), Origin: "seed"})
	}
	unlinked := func() Evidence {
		e := Evidence{Kind: kinds[rng.IntN(len(kinds))], Content: []byte("WEAK"), Old: pick(), New: "WEAK",
			StartLine: 1 + rng.IntN(3), Lines: []string{pick()}, TotalLines: rng.IntN(4), Origin: "weak",
			Unfinished: rng.IntN(10) == 0, TextOnly: rng.IntN(2) == 0}
		return at(e)
	}
	lowered := 0
	seen := map[Verdict]int{}
	for trial := range 100000 {
		var history []Evidence
		written = ""
		for i := range rng.IntN(5) {
			// Mostly in the order generated, so that a Read follows the
			// write it shows.
			e := trusted()
			if rng.IntN(4) != 0 {
				e.Time, e.Requested = evAt(9*(i+1), e).Time, time.Time{}
			}
			history = append(history, e)
		}
		b := Rebuild(evPath, append([]Evidence(nil), history...))
		mixed := append([]Evidence(nil), history...)
		for range 1 + rng.IntN(4)*rng.IntN(2) {
			mixed = append(mixed, unlinked())
		}
		a := Rebuild(evPath, mixed)
		seen[b.Verdict]++
		if rank[a.Verdict] < rank[b.Verdict] {
			lowered++
		}
		if rank[a.Verdict] > rank[b.Verdict] || a.Verdict == VerdictDeleted && b.Verdict != VerdictDeleted ||
			string(b.Content) != string(a.Content) || b.Content == nil && a.Content != nil || strings.Contains(string(a.Content), "WEAK") {
			t.Fatalf("trial %d: %s %q became %s %q\n%+v", trial, b.Verdict, b.Content, a.Verdict, a.Content, mixed)
		}
	}
	if seen[VerdictComplete] < 500 || seen[VerdictCompleteText] < 100 || seen[VerdictDeleted] < 100 || seen[VerdictSeedOnly] < 100 || lowered < 1000 {
		t.Fatalf("thin histories: %v, %d lowered", seen, lowered)
	}
}

func TestClaudeRecordRequiresClaudeSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	row := evidenceRow{
		source: "claude", tool: "Write",
		requests: 1, results: 1, isErr: sql.NullInt64{Valid: true},
		input:   sql.NullString{String: fmt.Sprintf(`{"file_path":%q,"content":"body"}`, filepath.ToSlash(path)), Valid: true},
		result:  sql.NullString{String: fmt.Sprintf(`{"type":"create","filePath":%q,"content":"body"}`, filepath.ToSlash(path)), Valid: true},
		resText: sql.NullString{String: "File created successfully at: " + filepath.ToSlash(path), Valid: true},
	}
	cr := parseClaudeResult(row)
	if why := confirmationRejection(row, cr, path); why != "" {
		t.Fatalf("Claude control was rejected: %s", why)
	}
	row.source = "grok"
	if why := confirmationRejection(row, cr, path); why == "" {
		t.Fatal("a Grok result certified through the Claude rule")
	}
	evs := fileToolEvidence(Evidence{}, row)
	if got := Rebuild(path, evs); got.Verdict != VerdictNone {
		t.Fatalf("a Grok result established an image: %+v", got)
	}
}

func TestWriteUpdateDoesNotCertifyDiskEncoding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	wirePath := filepath.ToSlash(path)
	row := evidenceRow{
		source: "claude", tool: "Write",
		requests: 1, results: 1, isErr: sql.NullInt64{Valid: true},
		input:   sql.NullString{String: fmt.Sprintf(`{"file_path":%q,"content":"b\n"}`, wirePath), Valid: true},
		result:  sql.NullString{String: fmt.Sprintf(`{"type":"update","filePath":%q,"content":"b\n","originalFile":"a\n","structuredPatch":[{"oldStart":1,"oldLines":1,"newStart":1,"newLines":1,"lines":["-a","+b"]}]}`, wirePath), Valid: true},
		resText: sql.NullString{String: "The file " + wirePath + " has been updated successfully.", Valid: true},
	}
	for name, old := range map[string]string{
		"CRLF":   "a\r\n",
		"UTF-16": "\xff\xfea\x00\n\x00",
	} {
		t.Run(name, func(t *testing.T) {
			seed := SeedEvidence(path, []byte(old), time.Unix(1, 0), name)
			written := fileToolEvidence(Evidence{Time: time.Unix(2, 0)}, row)
			got := Rebuild(path, append([]Evidence{seed}, written...))
			if got.Verdict != VerdictCompleteText || string(got.Content) != "b\n" {
				t.Fatalf("got %s %q (%v)", got.Verdict, got.Content, got.Reasons)
			}
		})
	}
}

func TestDisplayedTabsCannotHideChangedContext(t *testing.T) {
	one := 1
	two := 2
	h := claudeHunk{OldStart: 1, OldLines: &two, NewStart: 1, NewLines: &two,
		Lines: []string{"   same", "-  old", "+  new"}}
	if !transition("\tsame\n\told\n", "\tsame\n\tnew\n", []claudeHunk{h}) {
		t.Fatal("tabs expanded on both sides should match")
	}
	if transition("\tsame\n\told\n", "  same\n\tnew\n", []claudeHunk{h}) {
		t.Fatal("display equivalence hid a change in a context line")
	}
	h = claudeHunk{OldStart: 2, OldLines: &one, NewStart: 2, NewLines: &one,
		Lines: []string{"-  old", "+  new"}}
	if transition("\tsame\n\told\n", "  same\n\tnew\n", []claudeHunk{h}) {
		t.Fatal("display equivalence hid a change outside the hunk")
	}
}
