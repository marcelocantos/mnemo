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
// One rule governs collection: whatever weakens a verdict is never
// dropped. Every result of a read is evidence, and one that is not
// recognised is opaque, not nothing. Under another spelling of the path,
// or from another session, evidence loses the power to supply content and
// keeps the power to contradict it.
//
// A file is Complete only when a full image is known and every later
// piece of evidence is a delta that applied cleanly and agreed with
// every check. Anything else is Partial or None, with the reasons.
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
	CheckOnly  bool // may contradict content, never supplies it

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
		// Checked here so that no way of arriving at an image skips it.
		if textOnly && strings.ContainsRune(content, unicode.ReplacementChar) {
			gap(e, "%s holds U+FFFD, which may stand for bytes that are not UTF-8", e.Origin)
		}
	}
	// sawRemoved records a sighting of a file held to be deleted.
	sawRemoved := func(e Evidence) {
		if !have && deleted {
			deleted = false
			gap(e, "%s saw the file after it was removed", e.Origin)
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
					// An insertion without a known empty base is not a full image.
					if !have || !complete || content != "" {
						gap(e, "%s with an empty anchor without a known empty file", e.Origin)
						continue
					}
					setFull(e, e.New)
					continue
				}
				if !have {
					gap(e, "%s has no base: no full image of the file is recorded before it", e.Origin)
					continue
				}
				if textOnly && e.ReplaceAll && strings.ContainsAny(e.Old, "\r\n") {
					gap(e, "%s replace_all depends on line endings not recorded by the base", e.Origin)
				}
				if strings.Contains(content, "\r") {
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

			case EvCheck:
				if !have {
					sawRemoved(e)
					if e.CheckOnly {
						pending.reset()
						continue
					}
					// Lines without a total cannot complete a join, but
					// they can spoil one by disagreeing with it.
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

			case EvSeen:
				sawRemoved(e)

			case EvMissing:
				pending.reset()
				if !deleted {
					gap(e, "%s", e.Origin)
				}

			case EvOpaque:
				pending.reset()
				deleted = false
				gap(e, "%s", e.Origin)
			}
		}
		if overlap {
			pending.reset()
			deleted = false
			gap(start, "overlapping tool or seed times leave the order uncertain")
		}
		prior = start.Time
		i = end
	}
	if unfinished != nil && complete {
		deleted = false
		gap(*unfinished, "a tool with no known finish may still have changed the file")
	}

	switch {
	case have && complete && seedOnly:
		r.Verdict = VerdictSeedOnly
		r.Notes = append(r.Notes, "no change to this file is recorded after the seed; files are also changed by programs that never name them")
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
		return false
	}
	lines := strings.Split(content, "\n")
	if e.TotalLines > 0 && e.TotalLines != len(lines) {
		return false
	}
	for i, want := range e.Lines {
		idx := e.StartLine - 1 + i
		if idx < 0 || idx >= len(lines) || lines[idx] != want {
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
