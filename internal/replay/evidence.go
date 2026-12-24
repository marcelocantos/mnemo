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
//	delta   an exact replacement (Edit, search_replace, heredoc append)
//	check   some lines were seen (a partial Read, the hunk an Edit
//	        result reports)
//	opaque  something may have changed the file in a way the transcript
//	        does not record (a shell command that names it, a git
//	        command that rewrites the work tree, a failed or unanswered
//	        tool call)
//	seen    a read found the file but recorded no text to compare
//	missing a read found no file
//	absent  the file was deleted
//
// The rule is positive: a claim is earned by a chain, never assembled
// from what is missing. Only evidence marked Link may extend the chain,
// and only in three ways: a base (the whole file), an edit that applies
// exactly to it, and a deletion. Everything else (no Link, or any other
// kind) can lower a verdict and can neither raise one nor supply a byte.
// Link is false by default, so evidence of a new sort starts there. What a
// transcript must show before a call may link is in confirm.go. Rebuild
// keeps what the links establish apart from the doubt cast on it, and only
// the former decides which bytes are kept.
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
	EvAbsent EvidenceKind = "absent"
	// EvSeen: the file existed, and its text was not compared because
	// none was recorded and nothing suggests it differs.
	EvSeen EvidenceKind = "seen"
	// EvMissing: a read found no file. It agrees with a deletion and
	// contradicts any image of the file.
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
	// Link lets this evidence extend the chain: it names the file by the
	// spelling being rebuilt, comes from the selected session, and a
	// tool result confirms it. Without it the evidence only casts doubt.
	Link bool
	// Seed marks a full image supplied by the operator, not seen in a
	// transcript.
	Seed bool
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

	// EvCheck from a result hunk.
	asShown    bool // a hunk may show a leading tab as two spaces
	noEOL      bool // the last line ends the file, without a newline
	beforeEdit bool // the file before the call, so not counted as a check of it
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
	// VerdictSeedOnly: the content is the operator's seed and the
	// transcripts record nothing about the file after it. That is not
	// evidence the file stayed the same: programs change files without
	// naming them (formatters, generators, tools with their own stores).
	VerdictSeedOnly Verdict = "seed-only"
	// VerdictPartial: content was produced but something is not
	// accounted for. Compare it before using it; never apply it blind.
	VerdictPartial Verdict = "partial"
	// VerdictDeleted: the last thing known is that the file was removed.
	VerdictDeleted Verdict = "deleted"
	// VerdictNone: the transcripts mention the file but hold no image
	// of it to build on.
	VerdictNone Verdict = "none"
)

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
	r := FileResult{Path: path, Verdict: VerdictNone, Evidence: len(evs)}

	var (
		have     bool   // content holds some image of the file
		content  string // current image
		deleted  bool
		seedOnly bool // content is a seed with nothing recorded after it
		textOnly bool // the base is exact in lines, not necessarily in bytes
		// What extends the chain reads and writes only what the chain
		// itself established. Doubt is recorded apart, so evidence that
		// only casts doubt can change what is claimed and nothing else.
		chain   bool // content follows exactly from the links
		doubted bool // something else says the file may differ
		crlf    bool // the file had CR endings that a later Read cannot show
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
		if have && complete() && content != body && e.Origin != "" {
			r.Notes = append(r.Notes, stamp(e)+" "+e.Origin+" differs from the replayed content: an unrecorded change happened before this point")
		}
		have, chain, doubted, deleted, crlf = true, true, false, false, false
		content = body
		textOnly = e.TextOnly
		r.Base, r.BaseTime = e.Origin, e.Time
		// A full image supersedes every earlier gap.
		if len(r.Reasons) > 0 {
			r.Notes = append(r.Notes, fmt.Sprintf("%s %s re-established the file after %d earlier gap(s)", stamp(e), e.Origin, len(r.Reasons)))
			r.Reasons = nil
		}
		r.DeltasApplied, r.ChecksPassed = 0, 0
		// Checked here so that no way of arriving at an image skips it.
		if textOnly && strings.ContainsRune(content, unicode.ReplacementChar) {
			gap(e, "%s holds U+FFFD, which may stand for bytes that are not UTF-8", e.Origin)
		}
	}
	// sawRemoved records a sighting of a file held to be deleted.
	sawRemoved := func(e Evidence) {
		if !have && deleted {
			deleted = false
			unsure(e, "%s saw the file after it was removed", e.Origin)
		}
	}

	// edit extends the chain by one exact replacement, or says why not.
	edit := func(e Evidence) {
		deleted = false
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
			if !have || !chain || content != "" {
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
		if crlf || strings.Contains(content, "\r") {
			// Claude edits an LF copy and writes one line ending back.
			gap(e, "%s may have rewritten the file's line endings", e.Origin)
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
			sawRemoved(e)
			switch {
			case !have:
			case linesAgree(content, e):
				if !e.beforeEdit {
					r.ChecksPassed++
				}
			default:
				unsure(e, "%s disagrees with the replayed content", e.Origin)
			}
		case EvSeen:
			sawRemoved(e)
		case EvMissing:
			if !deleted {
				unsure(e, "%s", e.Origin)
			}
		default:
			deleted = false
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
		for _, e := range evs[i:end] {
			r.AsOf = e.Time
			if e.Unfinished {
				copy := e
				unfinished = &copy
			}
			if e.Kind != EvCheck && e.Kind != EvSeen {
				seedOnly = false
			}
			switch {
			case !e.Link:
				doubt(e)
			case e.Kind == EvFull:
				body := string(e.Content)
				// A Read or pre-image that matches the chain adds
				// nothing to it: keep the exact bytes, not the text.
				// Where the chain is broken or doubted those bytes are
				// no longer vouched for, and the Read's lines stand,
				// still knowing that the file had CR endings.
				match := have && e.TextOnly && (body == content || body == asRead(content))
				if match && complete() {
					r.ChecksPassed++
					continue
				}
				lost := match && (crlf || strings.Contains(content, "\r"))
				setFull(e, body)
				crlf = lost
				seedOnly = e.Seed
			case e.Kind == EvDelta:
				edit(e)
			case e.Kind == EvAbsent:
				have, chain, doubted, deleted, crlf = false, true, false, true, false
				content = ""
				r.Base, r.BaseTime = e.Origin, e.Time
				r.Reasons = nil
			default:
				doubt(e)
			}
		}
		if overlap {
			deleted = false
			unsure(start, "overlapping tool or seed times leave the order uncertain")
		}
		prior = start.Time
		i = end
	}
	if unfinished != nil && complete() {
		deleted = false
		unsure(*unfinished, "a tool with no known finish may still have changed the file")
	}

	switch {
	case have && complete() && seedOnly:
		r.Verdict = VerdictSeedOnly
		r.Notes = append(r.Notes, "no change to this file is recorded after the seed; files are also changed by programs that never name them")
	case have && complete() && textOnly:
		r.Verdict = VerdictCompleteText
		r.Notes = append(r.Notes, "the base is a Read, which does not record carriage returns: the lines are exact, CRLF line endings are not")
	case have && complete():
		r.Verdict = VerdictComplete
	case have:
		r.Verdict = VerdictPartial
	case deleted:
		r.Verdict = VerdictDeleted
	default:
		r.Verdict = VerdictNone
	}
	if have {
		r.Content = []byte(content)
	}
	return r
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
	// Unterminated, the last of these lines is the last element.
	if e.noEOL && e.StartLine-1+len(e.Lines) != len(lines) {
		return false
	}
	for i, want := range e.Lines {
		idx := e.StartLine - 1 + i
		if idx < 0 || idx >= len(lines) {
			return false
		}
		got := lines[idx]
		if got != want && !(e.asShown && tabsShown(got) == want) {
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
