// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
)

// Evidence-based rebuild (2026-12-24 recovery audit).
//
// The op engine applies writes and patches and reports what it applied.
// It never says whether the file it left behind is the file that was on
// disk. Recovery needs exactly that judgement: on 2026-12-24 a file was
// staged as "complete" after one logged command was replayed onto a base
// nobody had observed, and applying it would have deleted twelve lines.
//
// Rebuild therefore tracks, per file, what is known rather than what was
// applied. Every tool call that touched the file becomes one piece of
// evidence, in time order:
//
//	full    the whole file was seen or written (Write, a whole-file
//	        Read, the pre-image an Edit result carries, a quoted heredoc)
//	delta   a replacement or proposed append
//	check   some lines were seen in a read
//	opaque  something may have changed the file in a way the transcript
//	        does not record (a shell command that names it, a git
//	        command that rewrites the work tree, a failed or unanswered
//	        tool call)
//	seen    a read found the file but recorded no text to compare
//	missing a read found no file
//
// Only confirmed links can certify a chain. A candidate supplies useful
// comparison bytes but caps the chain at partial. Other observations
// never supply bytes. Only a fresh, independent full image starts over.
//
// Complete is relative to the indexed transcript. Unobserved changes
// (e.g. an external editor) cannot be diagnosed from this input.

// EvidenceKind classifies one observation about a file.
type EvidenceKind string

const (
	EvFull   EvidenceKind = "full"
	EvDelta  EvidenceKind = "delta"
	EvCheck  EvidenceKind = "check"
	EvOpaque EvidenceKind = "opaque"
	// EvSeen: the file existed, and its text was not compared because
	// none was recorded and nothing suggests it differs.
	EvSeen EvidenceKind = "seen"
	// EvMissing: a read found no file. It contradicts any image of
	// the file.
	EvMissing EvidenceKind = "missing"
)

// Evidence is one observation about one absolute path.
type Evidence struct {
	// Time orders the evidence: when the tool finished, since that is
	// when its effect is certain to have landed. Requested is when the
	// tool was asked for. A command may change the file at any moment
	// between the two, so a question about the file "as of T" must take
	// in everything requested by T.
	Time       time.Time
	Requested  time.Time
	Seq        int64 // one value per tool call, including all of its hunks
	Unfinished bool  // no trustworthy end to the write interval
	SessionID  string
	Source     string
	ToolUseID  string
	Path       string
	Kind       EvidenceKind
	Origin     string // human-readable: "Write", "Read (whole file)", "shell: git checkout"
	// The collector can offer comparison bytes without certifying them.
	// Neither flag set means a witness that can never change the image.
	link        bool
	candidate   bool
	rejection   string // why a structured candidate could not certify
	hunks       []claudeHunk
	writeUpdate bool // writes a new text image, with uncertain byte representation
	// Seed marks a full image supplied by the operator, not seen in a
	// transcript.
	Seed bool
	// Snapshot marks a full image mnemo read from the disk itself.
	Snapshot bool
	// TextOnly marks a full image that is exact in its lines but not
	// necessarily in its bytes. Claude's Read returns LF where the file
	// has CRLF or bare CR, so a file rebuilt from a Read is the right
	// text with line endings that may differ from the original.
	TextOnly bool

	Content []byte // EvFull

	Old, New   string // EvDelta
	ReplaceAll bool
	Append     bool // EvDelta: New is appended to the file; Old is unused

	// EvCheck: Lines are the file's lines from StartLine (1-based).
	// TotalLines > 0 means the file had that many lines.
	StartLine  int
	Lines      []string
	TotalLines int

	observed  bool   // from a read, which changes nothing
	confirmed string // warning about a spelling whose call confirmed this path

}

// Verdict is the judgement on one rebuilt file.
type Verdict string

const (
	// VerdictComplete: a full image is known and every later change is
	// accounted for. The content is the file as of AsOf.
	VerdictComplete Verdict = "complete"
	// VerdictCompleteText: as Complete, except that the base came from a
	// Read, which does not record carriage returns. Every line is right;
	// a file that used CRLF comes back with LF.
	VerdictCompleteText Verdict = "complete-text"
	// VerdictSnapshot: the content is what mnemo read from the disk, byte
	// for byte, as of AsOf. Something later may have changed the file, and
	// none of it was applied.
	VerdictSnapshot Verdict = "snapshot"
	// VerdictSeedOnly: the content is the operator's seed and the
	// transcripts record nothing about the file after it. That is not
	// evidence the file stayed the same: programs change files without
	// naming them (formatters, generators, tools with their own stores).
	VerdictSeedOnly Verdict = "seed-only"
	// VerdictPartial: content was produced but something is not
	// accounted for. Compare it before using it; never apply it blind.
	VerdictPartial Verdict = "partial"
	// VerdictNone: the transcripts mention the file but hold no image
	// of it to build on.
	VerdictNone Verdict = "none"
)

// Verdicts lists every verdict, strongest claim first.
var Verdicts = []Verdict{VerdictComplete, VerdictCompleteText, VerdictSnapshot, VerdictSeedOnly, VerdictPartial, VerdictNone}

// FileResult is the rebuild of one path.
type FileResult struct {
	Path    string
	Verdict Verdict
	Content []byte
	// AsOf is the time of the last evidence used. The verdict says
	// nothing about changes after it.
	AsOf time.Time
	// Base describes the full image the content rests on.
	Base     string
	BaseTime time.Time
	// Reasons say why the verdict is not Complete, oldest first.
	Reasons []string
	// Notes are facts worth knowing that do not lower the verdict.
	Notes []string

	DeltasApplied int
	ChecksPassed  int
	Evidence      int
}

// SortEvidence orders evidence for one pass: time, then transcript order.
func SortEvidence(evs []Evidence) {
	sort.SliceStable(evs, func(i, j int) bool {
		a, b := evs[i], evs[j]
		if !a.Time.Equal(b.Time) {
			return a.Time.Before(b.Time)
		}
		return a.Seq < b.Seq
	})
}

// Rebuild replays the evidence for one path and certifies the result.
// It is the only place a verdict is earned. evs must all be for path;
// they are sorted here.
func Rebuild(path string, evs []Evidence) FileResult {
	SortEvidence(evs)
	result, pending := rebuild(path, evs, false)
	// Bytes read from the disk are worth more than a later proposal that
	// nothing confirms.
	if !pending || result.Verdict == VerdictSnapshot {
		return result
	}

	// A speculative edit could make a matching Read look like a new base.
	// Replay candidates only to produce a comparison copy, never to choose
	// where the certified chain starts or what verdict it earns.
	proposal, _ := rebuild(path, evs, true)
	result.Content = proposal.Content
	result.Base, result.BaseTime = proposal.Base, proposal.BaseTime
	result.DeltasApplied = proposal.DeltasApplied
	if result.Content != nil {
		result.Verdict = VerdictPartial
	}
	return result
}

// pending means that a candidate occurred after the last independent
// image. Only these chains need a second pass to recover proposed bytes.
func rebuild(path string, evs []Evidence, comparison bool) (FileResult, bool) {
	var pending bool
	r := FileResult{Path: path, Verdict: VerdictNone, Evidence: len(evs)}

	var (
		have     bool   // content holds some image of the file
		content  string // current image
		seedOnly bool   // content is a seed with nothing recorded after it
		snapshot bool   // content is a snapshot with nothing applied after it
		textOnly bool   // the base is exact in lines, not necessarily in bytes
		// What extends the chain reads and writes only what the chain
		// itself established. Doubt is recorded apart, so evidence that
		// only casts doubt can change what is claimed and nothing else.
		chain   bool // content follows exactly from the links
		doubted bool // something else says the file may differ
	)
	complete := func() bool { return chain && !doubted }
	note := func(e Evidence, format string, args ...any) {
		r.Reasons = append(r.Reasons, stamp(e)+" "+fmt.Sprintf(format, args...))
	}
	// gap: the links do not add up. unsure: something casts doubt on them.
	gap := func(e Evidence, format string, args ...any) {
		chain = false
		note(e, format, args...)
	}
	unsure := func(e Evidence, format string, args ...any) {
		doubted = true
		note(e, format, args...)
	}
	setFull := func(e Evidence, body string) {
		if have && complete() && content != body && e.Origin != "" && e.link {
			r.Notes = append(r.Notes, stamp(e)+" "+e.Origin+" differs from the replayed content: an unrecorded change happened before this point")
		}
		have, chain, doubted = true, true, false
		content = body
		textOnly = e.TextOnly
		r.Base, r.BaseTime = e.Origin, e.Time
		// A full image supersedes every earlier gap.
		if e.link && len(r.Reasons) > 0 {
			r.Notes = append(r.Notes, fmt.Sprintf("%s %s re-established the file after %d earlier gap(s)", stamp(e), e.Origin, len(r.Reasons)))
			r.Reasons = nil
		}
		r.DeltasApplied, r.ChecksPassed = 0, 0
		// Checked here so that no way of arriving at an image skips it.
		// Bytes from the disk were never decoded.
		if !e.Snapshot && strings.ContainsRune(content, unicode.ReplacementChar) {
			gap(e, "%s holds U+FFFD, which may stand for bytes that are not UTF-8", e.Origin)
		}
	}

	// edit extends the chain by one exact replacement, or says why not.
	edit := func(e Evidence) {
		before := content
		defer func() { snapshot = snapshot && content == before }()
		if e.Append {
			if !have {
				gap(e, "%s appends to a file no full image of which is recorded", e.Origin)
				return
			}
			content += e.New
			r.DeltasApplied++
			return
		}
		if e.Old == "" {
			// An insertion without a known empty base is not a full image.
			if !have || content != "" {
				gap(e, "%s with an empty anchor without a known empty file", e.Origin)
				return
			}
			content = e.New
			r.DeltasApplied++
			return
		}
		if !have {
			gap(e, "%s has no base: no full image of the file is recorded before it", e.Origin)
			return
		}
		if textOnly && e.ReplaceAll && strings.ContainsAny(e.Old, "\r\n") {
			gap(e, "%s replace_all depends on line endings not recorded by the base", e.Origin)
		}
		if strings.Contains(content, "\r") || strings.HasPrefix(content, "\ufeff") {
			// Claude edits an LF copy and writes one line ending back.
			gap(e, "%s may have rewritten the file's byte-order mark or line endings", e.Origin)
		}
		if e.New == "" && !strings.HasSuffix(e.Old, "\n") && strings.Contains(content, e.Old+"\n") {
			// Claude's Edit then removes the newline as well, and
			// other tools need not.
			gap(e, "%s deletes text at a line end, and may have removed the newline too", e.Origin)
		}
		n := strings.Count(content, e.Old)
		switch {
		case n == 0:
			gap(e, "%s does not apply: its anchor is not in the replayed content", e.Origin)
		case e.ReplaceAll:
			content = strings.ReplaceAll(content, e.Old, e.New)
			r.DeltasApplied++
		case n > 1 || strings.Index(content, e.Old) != strings.LastIndex(content, e.Old):
			// The tool refuses a non-unique anchor, so the file it
			// ran on was not this one.
			content = strings.Replace(content, e.Old, e.New, 1)
			gap(e, "%s anchor is ambiguous in the replayed content", e.Origin)
		default:
			content = strings.Replace(content, e.Old, e.New, 1)
			r.DeltasApplied++
		}
	}
	// doubt takes everything that is not a link. It may lower what is
	// claimed. It never raises it and never touches content.
	doubt := func(e Evidence) {
		switch e.Kind {
		case EvCheck:
			switch {
			case !have:
			case linesAgree(content, e):
				r.ChecksPassed++
			default:
				unsure(e, "%s disagrees with the replayed content", e.Origin)
			}
		case EvSeen:
		default:
			unsure(e, "%s", e.Origin)
		}
	}

	// The result order is not the effect order when intervals overlap.
	// Keep a tool's pre-image, edits and checks together. Apply doubt AFTER
	// the whole call, so none of its own full images can clear it.
	var prior time.Time
	var unfinished *Evidence
	for i := 0; i < len(evs); {
		start := evs[i]
		end := i + 1
		for end < len(evs) && start.Seq != 0 && evs[end].Seq == start.Seq && evs[end].SessionID == start.SessionID && evs[end].ToolUseID == start.ToolUseID && evs[end].Time.Equal(start.Time) {
			end++
		}
		req := start.Requested
		if req.IsZero() {
			req = start.Time
		}
		overlap := !prior.IsZero() && !req.After(prior)
		invalid := !comparison && !validEdits(content, evs[i:end])
		for _, e := range evs[i:end] {
			r.AsOf = e.Time
			if e.Unfinished {
				copy := e
				unfinished = &copy
			}
			if e.Kind != EvCheck && e.Kind != EvSeen && e.Kind != EvFull {
				seedOnly = false
			}
			switch {
			case invalid && e.link:
				pending = true
				unsure(e, "%s hunks do not explain the entire change", e.Origin)
			case e.candidate && !comparison:
				pending = true
				why := e.rejection
				if why == "" {
					why = "no matching structured success record"
				}
				unsure(e, "%s: %s", e.Origin, why)
				if !have && e.Kind == EvDelta {
					note(e, "%s has no base", e.Origin)
				}
			case !e.link && !e.candidate:
				doubt(e)
			case e.Kind == EvFull:
				body := string(e.Content)
				// Matching normalized text is a check, never a new base.
				// Choosing bytes must not depend on the current verdict.
				if have && e.TextOnly && (body == content || body == asRead(content)) {
					r.ChecksPassed++
				} else {
					e.TextOnly = e.TextOnly || e.writeUpdate
					setFull(e, body)
					pending = false
					seedOnly, snapshot = e.Seed, e.Snapshot
				}
			case e.Kind == EvDelta:
				edit(e)
				if strings.ContainsRune(e.New, unicode.ReplacementChar) {
					gap(e, "%s contains a possible decoding error", e.Origin)
				}
				if !comparison {
					r.ChecksPassed += len(e.hunks)
				}
			default:
				doubt(e)
			}
		}
		if overlap {
			unsure(start, "overlapping tool or seed times leave the order uncertain")
		}
		prior = start.Time
		i = end
	}
	if unfinished != nil && complete() {
		unsure(*unfinished, "a tool with no known finish may still have changed the file")
	}

	switch {
	case comparison && have:
		r.Verdict = VerdictPartial
	case have && complete() && seedOnly:
		r.Verdict = VerdictSeedOnly
		r.Notes = append(r.Notes, "no change to this file is recorded after the seed; files are also changed by programs that never name them")
	case have && complete() && textOnly:
		r.Verdict = VerdictCompleteText
		r.Notes = append(r.Notes, "the base records text only and may differ in encoding, byte-order mark or line endings")
	case have && complete():
		r.Verdict = VerdictComplete
	case have && snapshot:
		r.Verdict, r.AsOf = VerdictSnapshot, r.BaseTime
	case have:
		r.Verdict = VerdictPartial
	default:
		r.Verdict = VerdictNone
	}
	if have {
		r.Content = []byte(content)
	}
	return r, pending
}

func stamp(e Evidence) string {
	s := e.Time.UTC().Format("2006-01-02T15:04:05Z")
	if len(e.SessionID) >= 8 {
		s += " " + e.SessionID[:8]
	}
	return s
}

// asRead is content as Claude's Read reports it: without a byte-order
// mark and with every line ending as LF.
func asRead(content string) string {
	s := strings.TrimPrefix(content, "\ufeff")
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// linesAgree reports whether the observed lines match content at their
// position.
func linesAgree(content string, e Evidence) bool {
	if e.StartLine < 1 || len(e.Lines) == 0 {
		return false
	}
	lines := strings.Split(content, "\n")
	if e.TotalLines > 0 && e.TotalLines != len(lines) {
		return false
	}
	for i, want := range e.Lines {
		idx := e.StartLine - 1 + i
		if idx < 0 || idx >= len(lines) {
			return false
		}
		got := lines[idx]
		if got != want {
			return false
		}
	}
	return true
}

// tabsShown is a line as Claude's result hunks show it.
func tabsShown(line string) string {
	rest := strings.TrimLeft(line, "\t")
	return strings.Repeat("  ", len(line)-len(rest)) + rest
}
