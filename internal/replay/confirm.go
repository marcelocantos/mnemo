// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A call changes a file only as far as the transcript confirms it: its
// result pairs with it and with nothing else, says it finished, names the
// same operation on the same file, and agrees with itself. A request, a
// success heading or a field that happens to match confirms nothing.
// Everything here answers one of those questions, and every answer that is
// not a plain yes leaves doubt, never content.

func succeeded(r evidenceRow) bool { return r.isErr.Valid && r.isErr.Int64 == 0 }

// ambiguous: the call and its result are not one to one, so no result can
// be said to be this call's.
func ambiguous(r evidenceRow) bool { return r.requests > 1 || r.results > 1 }

// Claude's notices, each on a line of its own, that a command is still
// running.
var backgroundNotice = regexp.MustCompile(`(?m)^Command (running in background with ID: |was manually backgrounded by user with ID: |did not complete within .*moved to the background|was moved to the background)`)

// Codex code mode's, at the head of the output or of one of its parts.
var cellRunning = regexp.MustCompile(`(^|"text":")Script running with cell ID `)

// leftRunning reports whether a result says its command has not finished,
// so it may still write after the result. Each agent's notice is read in
// its own results only: a command's output may quote the other's.
func leftRunning(r evidenceRow) bool {
	text := r.resText.String
	if r.source == "codex" {
		return strings.Contains(text, "Process running with session ID") || cellRunning.MatchString(text)
	}
	// Claude's own record of the call outranks what it printed.
	if cr := parseClaudeResult(r); cr != nil {
		return cr.BackgroundTaskID != "" || cr.BackgroundedByUser || cr.AssistantAutoBackgrounded
	}
	return backgroundNotice.MatchString(text)
}

// ranWhole reports whether a shell command is recorded as having run to
// its end with nothing qualifying its success.
func ranWhole(r evidenceRow) bool {
	if !r.result.Valid {
		return true // the paired result is all this transcript records
	}
	cr := parseClaudeResult(r)
	return cr != nil && !cr.Interrupted && cr.ReturnCodeInterpretation == ""
}

// amended reports whether the result says the tool did something other
// than what the model asked for, because the user changed it. The text is
// read only where there is no record: it may quote the file.
func amended(r evidenceRow, cr *claudeResult) bool {
	if cr != nil {
		return cr.UserModified
	}
	return strings.Contains(r.resText.String, "The user modified your proposed changes before accepting them")
}

// staleOnDisk reports whether the result says the file had changed under
// the tool since it was last read.
func staleOnDisk(r evidenceRow, cr *claudeResult) bool {
	return cr != nil && cr.StaleRecovered || strings.Contains(r.resText.String, "(note: the file had been modified on disk since you last read it")
}

// samePath reports whether the path a result names is the one asked for,
// under a spelling the transcript can account for.
func samePath(asked, reported string) bool {
	if asked == "" || aliasKey(asked) == aliasKey(reported) {
		return true
	}
	if filepath.IsAbs(asked) {
		return false
	}
	return strings.HasSuffix(reported, string(filepath.Separator)+filepath.Clean(strings.TrimPrefix(asked, "~/")))
}

// requestEdit is one replacement as the model asked for it.
type requestEdit struct {
	old, new string
	all      bool
}

func requestEdits(deltas []Evidence) []requestEdit {
	var out []requestEdit
	for _, d := range deltas {
		if d.Kind == EvDelta {
			out = append(out, requestEdit{d.Old, d.New, d.ReplaceAll})
		}
	}
	return out
}

// agreesWithRequest reports whether whatever a result says it applied is
// what was asked for. It is used when the bytes come from the request.
func agreesWithRequest(cr *claudeResult, asked []Evidence) bool {
	want := requestEdits(asked)
	if cr.OldString != nil || cr.NewString != nil {
		if len(want) != 1 || cr.OldString == nil || cr.NewString == nil || *cr.OldString != want[0].old || *cr.NewString != want[0].new {
			return false
		}
	}
	if len(cr.Edits) == 0 {
		return true
	}
	var got []requestEdit
	for _, raw := range cr.Edits {
		old, new, _, ok := strictPatch(raw)
		if !ok {
			return false
		}
		got = append(got, requestEdit{old, new, inputBool(raw, "replace_all")})
	}
	return slices.Equal(got, want)
}

// claudeHunk is one hunk of a result's structuredPatch.
type claudeHunk struct {
	OldStart int      `json:"oldStart"`
	OldLines *int     `json:"oldLines"`
	NewStart int      `json:"newStart"`
	NewLines *int     `json:"newLines"`
	Lines    []string `json:"lines"`
}

// hunkSide is what a hunk says one version of the file held.
type hunkSide struct {
	start    int
	lines    []string
	declared *int
	noEOL    bool // the last line ends the file, without a newline
}

func (s hunkSide) counted() bool { return s.declared == nil || *s.declared == len(s.lines) }

// in reports whether content holds these lines where the hunk puts them.
func (s hunkSide) in(content string) bool {
	return len(s.lines) == 0 || linesAgree(content, Evidence{StartLine: s.start, Lines: s.lines, asShown: true, noEOL: s.noEOL})
}

// sides splits a hunk into the lines before and after. ok is false for a
// hunk that cannot be read, including one that goes on past an end of file
// it has declared.
func (h claudeHunk) sides() (before, after hunkSide, ok bool) {
	before = hunkSide{start: h.OldStart, declared: h.OldLines}
	after = hunkSide{start: h.NewStart, declared: h.NewLines}
	var last byte
	for _, l := range h.Lines {
		if l == "" {
			return before, after, false
		}
		old, new := l[0] == ' ' || l[0] == '-', l[0] == ' ' || l[0] == '+'
		switch {
		case l[0] == '\\':
			if last == 0 || last == '\\' {
				return before, after, false
			}
			before.noEOL = before.noEOL || last != '+'
			after.noEOL = after.noEOL || last != '-'
		case !old && !new, old && before.noEOL, new && after.noEOL:
			return before, after, false
		}
		if old {
			before.lines = append(before.lines, l[1:])
		}
		if new {
			after.lines = append(after.lines, l[1:])
		}
		last = l[0]
	}
	return before, after, true
}

// contradiction says how a result disagrees with itself, or "". pre and
// post are the file before and after, where the result gives them.
func contradiction(hunks []claudeHunk, pre, post *string) string {
	for _, h := range hunks {
		before, after, ok := h.sides()
		switch {
		case !ok:
			return "an unreadable hunk"
		case !before.counted() || !after.counted():
			return "a hunk whose line counts differ from its header"
		case pre != nil && !before.in(*pre):
			return "a hunk with lines its pre-image does not have"
		case post != nil && !after.in(*post):
			return "a hunk that differs from the bytes it reports writing"
		}
	}
	return ""
}

// applied is pre with the edits made as Claude's Edit makes them. ok is
// false when the tool could not have made them to pre.
func applied(pre string, deltas []Evidence) (string, bool) {
	for _, d := range deltas {
		if d.Kind != EvDelta {
			continue
		}
		if d.Old == "" {
			if pre != "" {
				return "", false
			}
			pre = d.New
			continue
		}
		old := d.Old
		if d.New == "" && !strings.HasSuffix(old, "\n") && strings.Contains(pre, old+"\n") {
			old += "\n"
		}
		n := strings.Count(pre, old)
		if n == 0 || n > 1 && !d.ReplaceAll {
			return "", false
		}
		pre = strings.ReplaceAll(pre, old, d.New)
	}
	return pre, true
}

// patchOps lists the file operations of an apply_patch, in order.
type patchOp struct {
	op   byte // 'A', 'M' or 'D', as the success summary reports it
	path string
	line int // of the header in the patch
	to   string
}

var patchSummary = regexp.MustCompile(`^([AMD]) (.+)$`)

const patchHeading = "Success. Updated the following files:"

// patchConfirmed reports whether the result lists exactly the operations
// the patch asked for: each path, with its operation, and nothing else. A
// success heading over some other list confirms none of them.
func patchConfirmed(r evidenceRow, ops []patchOp) bool {
	listed, ok := strings.CutPrefix(strings.TrimSpace(r.resText.String), patchHeading)
	if !succeeded(r) || !ok {
		return false
	}
	got := map[string]byte{}
	for _, line := range strings.Split(strings.TrimSpace(listed), "\n") {
		m := patchSummary.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			return false
		}
		p := resolvePath(m[2], r.cwd)
		if _, twice := got[p]; twice {
			return false
		}
		got[p] = m[1][0]
	}
	if len(got) != len(ops) {
		return false
	}
	named := map[string]bool{}
	for _, o := range ops {
		// A move is reported under one of its two names.
		p := o.path
		if o.to != "" && got[p] == 0 {
			p = o.to
		}
		if got[p] != o.op || named[o.path] || o.to != "" && named[o.to] {
			return false
		}
		named[o.path] = true
		if o.to != "" {
			named[o.to] = true
		}
	}
	return true
}

// stringField is a request field that must be present to count.
func stringField(input []byte, key string) (string, bool) {
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return "", false
	}
	s, ok := m[key].(string)
	return s, ok
}
