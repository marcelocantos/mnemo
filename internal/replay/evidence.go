// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"fmt"
	"sort"
	"strings"
	"time"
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
//	delta   an exact replacement (Edit, search_replace, apply_patch)
//	check   some lines were seen (a partial Read, the hunk an Edit
//	        result reports)
//	opaque  something may have changed the file in a way the transcript
//	        does not record (a shell command that names it, a git
//	        command that rewrites the work tree, a failed or unanswered
//	        tool call)
//	absent  the file was deleted
//
// A file is Complete only when a full image is known and every later
// piece of evidence is a delta that applied cleanly and agreed with
// every check. Anything else is Partial or None, with the reasons.
//
// Complete means consistent with everything recorded. It cannot mean
// more: a program that changes a file without a tool call or command
// naming it leaves no trace here. The shell reader lowers a verdict for
// every such program it knows of (shell.go), and a seed with nothing
// recorded after it is SeedOnly, never Complete.

// EvidenceKind classifies one observation about a file.
type EvidenceKind string

const (
	EvFull   EvidenceKind = "full"
	EvDelta  EvidenceKind = "delta"
	EvCheck  EvidenceKind = "check"
	EvOpaque EvidenceKind = "opaque"
	EvAbsent EvidenceKind = "absent"
)

// Evidence is one observation about one absolute path.
type Evidence struct {
	// Time orders the evidence: when the tool finished, since that is
	// when its effect is certain to have landed. Requested is when the
	// tool was asked for. A command may change the file at any moment
	// between the two, so a question about the file "as of T" must take
	// in everything requested by T.
	Time      time.Time
	Requested time.Time
	Seq       int64 // tie-break within a timestamp: transcript order
	SessionID string
	Source    string
	ToolUseID string
	Path      string
	Kind      EvidenceKind
	Origin    string // human-readable: "Write", "Read (whole file)", "shell: git checkout"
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
	// TotalLines > 0 means the file had that many lines; AtEOF means the
	// observation ran to the end of the file.
	StartLine  int
	Lines      []string
	TotalLines int
	AtEOF      bool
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

// Rebuild replays the evidence for one path. evs must all be for path;
// they are sorted here.
func Rebuild(path string, evs []Evidence) FileResult {
	SortEvidence(evs)
	r := FileResult{Path: path, Verdict: VerdictNone, Evidence: len(evs)}

	var (
		have     bool   // content holds some image of the file
		content  string // current image
		complete bool   // content is the file exactly, as of the last evidence
		deleted  bool
		seedOnly bool // content is a seed with nothing recorded after it
		textOnly bool // the base is exact in lines, not necessarily in bytes
		// pending collects partial reads taken with no change between
		// them, which together may cover the whole file.
		pending = newCoverage()
	)
	gap := func(e Evidence, format string, args ...any) {
		complete = false
		r.Reasons = append(r.Reasons, stamp(e)+" "+fmt.Sprintf(format, args...))
	}
	setFull := func(e Evidence, body string) {
		if have && complete && content != body && e.Origin != "" {
			r.Notes = append(r.Notes, stamp(e)+" "+e.Origin+" differs from the replayed content: an unrecorded change happened before this point")
		}
		have, complete, deleted = true, true, false
		content = body
		textOnly = e.TextOnly
		r.Base, r.BaseTime = e.Origin, e.Time
		// A full image supersedes every earlier gap.
		if len(r.Reasons) > 0 {
			r.Notes = append(r.Notes, fmt.Sprintf("%s %s re-established the file after %d earlier gap(s)", stamp(e), e.Origin, len(r.Reasons)))
			r.Reasons = nil
		}
		r.DeltasApplied, r.ChecksPassed = 0, 0
		pending.reset()
	}

	for _, e := range evs {
		r.AsOf = e.Time
		seedOnly = false
		switch e.Kind {
		case EvFull:
			setFull(e, string(e.Content))
			seedOnly = e.Seed

		case EvAbsent:
			have, complete, deleted = false, true, true
			content = ""
			r.Base, r.BaseTime = e.Origin, e.Time
			r.Reasons = nil
			pending.reset()

		case EvDelta:
			pending.reset()
			if deleted {
				deleted = false
			}
			if e.Append {
				if !have {
					gap(e, "%s appends to a file no full image of which is recorded", e.Origin)
					continue
				}
				content += e.New
				r.DeltasApplied++
				continue
			}
			if e.Old == "" {
				// An empty anchor creates the file (Grok search_replace).
				if have && content != "" {
					gap(e, "%s with an empty anchor on a file that already had content", e.Origin)
					continue
				}
				setFull(e, e.New)
				continue
			}
			if !have {
				gap(e, "%s has no base: no full image of the file is recorded before it", e.Origin)
				continue
			}
			n := strings.Count(content, e.Old)
			switch {
			case n == 0:
				gap(e, "%s does not apply: its anchor is not in the replayed content", e.Origin)
			case e.ReplaceAll:
				content = strings.ReplaceAll(content, e.Old, e.New)
				r.DeltasApplied++
			case n > 1:
				// The tool refuses a non-unique anchor, so the file it
				// ran on was not this one.
				content = strings.Replace(content, e.Old, e.New, 1)
				gap(e, "%s anchor occurs %d times in the replayed content, so the base is not the file it ran on", e.Origin, n)
			default:
				content = strings.Replace(content, e.Old, e.New, 1)
				r.DeltasApplied++
			}

		case EvCheck:
			if !have {
				if full, ok := pending.add(e); ok {
					e.Origin += " (partial reads joined)"
					e.TextOnly = true
					setFull(e, full)
				}
				continue
			}
			if linesAgree(content, e) {
				r.ChecksPassed++
			} else {
				gap(e, "%s disagrees with the replayed content", e.Origin)
			}

		case EvOpaque:
			pending.reset()
			gap(e, "%s", e.Origin)
		}
	}

	switch {
	case have && complete && seedOnly:
		r.Verdict = VerdictSeedOnly
		r.Notes = append(r.Notes, "nothing about this file is recorded after the seed; files are also changed by programs that never name them")
	case have && complete && textOnly:
		r.Verdict = VerdictCompleteText
		r.Notes = append(r.Notes, "the base is a Read, which does not record carriage returns: the lines are exact, CRLF line endings are not")
	case have && complete:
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

// linesAgree reports whether the observed lines match content at their
// position.
func linesAgree(content string, e Evidence) bool {
	if e.StartLine < 1 {
		return true
	}
	lines := strings.Split(content, "\n")
	if e.TotalLines > 0 && e.TotalLines != len(lines) {
		return false
	}
	for i, want := range e.Lines {
		idx := e.StartLine - 1 + i
		if idx >= len(lines) || lines[idx] != want {
			return false
		}
	}
	return true
}

// coverage joins partial reads into a whole file when, and only when,
// they cover every line and nothing changed the file between them.
type coverage struct {
	lines map[int]string
	total int  // known line count, 0 when unknown
	eof   int  // last line number when an observation ran to EOF
	bad   bool // two observations disagreed
}

func newCoverage() *coverage { return &coverage{lines: map[int]string{}} }

func (c *coverage) reset() { *c = coverage{lines: map[int]string{}} }

func (c *coverage) add(e Evidence) (string, bool) {
	if e.StartLine < 1 || len(e.Lines) == 0 {
		return "", false
	}
	for i, l := range e.Lines {
		n := e.StartLine + i
		if old, ok := c.lines[n]; ok && old != l {
			c.bad = true
		}
		c.lines[n] = l
	}
	if e.TotalLines > 0 {
		if c.total != 0 && c.total != e.TotalLines {
			c.bad = true
		}
		c.total = e.TotalLines
	}
	if e.AtEOF {
		c.eof = e.StartLine + len(e.Lines) - 1
	}
	if c.bad {
		return "", false
	}
	total := c.total
	if total == 0 {
		total = c.eof
	}
	if total == 0 || len(c.lines) != total {
		return "", false
	}
	out := make([]string, total)
	for i := 1; i <= total; i++ {
		l, ok := c.lines[i]
		if !ok {
			return "", false
		}
		out[i-1] = l
	}
	return strings.Join(out, "\n"), true
}
