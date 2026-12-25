// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"encoding/json"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A call changes a file only as far as the transcript confirms it: its
// result pairs with it and with nothing else, says it finished, names the
// same operation on the same file, and agrees with itself. A request, a
// success heading or a field that happens to match confirms nothing.
// Everything here answers one of those questions, and every answer that is
// not a plain yes limits any recovered content to a comparison copy.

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
	if cr := parseClaudeResult(r); cr != nil {
		if cr.BackgroundTaskID != "" || cr.BackgroundedByUser || cr.AssistantAutoBackgrounded {
			return true
		}
		// A verbatim stdout quote is not a notice from the runner.
		if r.tool == "Bash" && cr.Stdout != "" && text == cr.Stdout {
			return false
		}
	}
	return backgroundNotice.MatchString(text)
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

func (s hunkSide) counted() bool { return s.declared != nil && *s.declared == len(s.lines) }

// sides splits a hunk into the lines before and after. ok is false for a
// hunk that cannot be read, including one that goes on past an end of file
// it has declared.
func (h claudeHunk) sides() (before, after hunkSide, ok bool) {
	before = hunkSide{start: h.OldStart, declared: h.OldLines}
	after = hunkSide{start: h.NewStart, declared: h.NewLines}
	var last byte
	for _, l := range h.Lines {
		if l == "" || strings.Contains(l, "\n") {
			return before, after, false
		}
		old, new := l[0] == ' ' || l[0] == '-', l[0] == ' ' || l[0] == '+'
		switch {
		case l[0] == '\\':
			if l != `\ No newline at end of file` || last == 0 || last == '\\' {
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

// A pre-image and its edit constitute one record. Validate them before
// allowing the pre-image to replace any established content.
func validEdits(pre string, call []Evidence) bool {
	for _, e := range call {
		if !e.link {
			continue
		}
		if e.Kind == EvFull && e.TextOnly {
			pre = string(e.Content)
		}
		if e.Kind != EvDelta || len(e.hunks) == 0 {
			continue
		}
		if e.Old == "" {
			if pre != "" {
				return false
			}
		} else {
			first := strings.Index(pre, e.Old)
			if first < 0 || !e.ReplaceAll && first != strings.LastIndex(pre, e.Old) {
				return false
			}
		}
		post := strings.ReplaceAll(pre, e.Old, e.New)
		if !transition(pre, post, e.hunks) {
			return false
		}
		pre = post
	}
	return true
}

// transition checks the entire diff, including every unchanged span.
// Keep line terminators so that an EOF assertion is checked on both sides.
// Claude expands leading tabs on both sides of a hunk for display.
func transition(pre, post string, hunks []claudeHunk) bool {
	old, new := strings.SplitAfter(pre, "\n"), strings.SplitAfter(post, "\n")
	if old[len(old)-1] == "" {
		old = old[:len(old)-1]
	}
	if new[len(new)-1] == "" {
		new = new[:len(new)-1]
	}
	i, j := 0, 0
	for _, h := range hunks {
		a, b, ok := h.sides()
		if !ok || !a.counted() || !b.counted() || len(b.lines) == 0 {
			return false
		}
		if a.start <= i || b.start <= j || a.start-1 > len(old) || b.start-1 > len(new) || a.start-i != b.start-j {
			return false
		}
		for i < a.start-1 {
			if old[i] != new[j] {
				return false
			}
			i++
			j++
		}
		// A context line must be unchanged in the actual images, even
		// when a tab and two spaces would display identically.
		x, y := i, j
		for _, l := range h.Lines {
			switch l[0] {
			case ' ':
				if x >= len(old) || y >= len(new) || old[x] != new[y] {
					return false
				}
				x++
				y++
			case '-':
				x++
			case '+':
				y++
			}
		}
		for k, l := range a.lines {
			if !a.noEOL || k < len(a.lines)-1 {
				l += "\n"
			}
			if i >= len(old) || old[i] != l && tabsShown(old[i]) != l {
				return false
			}
			i++
		}
		for k, l := range b.lines {
			if !b.noEOL || k < len(b.lines)-1 {
				l += "\n"
			}
			if j >= len(new) || new[j] != l && tabsShown(new[j]) != l {
				return false
			}
			j++
		}
	}
	return slices.Equal(old[i:], new[j:])
}

// object accepts an exact vocabulary, including case, at most once per
// field. encoding/json by itself folds case and takes the last duplicate.
// Only originalFile may be null (an omitted pre-image).
func object(raw, fields string) (map[string]json.RawMessage, string) {
	d := json.NewDecoder(strings.NewReader(raw))
	const malformed = "malformed object"
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, malformed
	}
	allowed := strings.Fields(fields)
	out := map[string]json.RawMessage{}
	for d.More() {
		t, err := d.Token()
		k, ok := t.(string)
		if err != nil || !ok {
			return nil, malformed
		}
		if !slices.Contains(allowed, k) {
			return nil, "unknown field " + strconv.Quote(k)
		}
		if out[k] != nil {
			return nil, "duplicate field " + strconv.Quote(k)
		}
		var v json.RawMessage
		if d.Decode(&v) != nil || string(v) == "null" && k != "originalFile" {
			return nil, "invalid value for " + strconv.Quote(k)
		}
		out[k] = v
	}
	if _, err := d.Token(); err != nil {
		return nil, malformed
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, malformed
	}
	return out, ""
}

const mismatch = "request and result do not describe the same operation"

func sameOperation(ok bool) string {
	if ok {
		return ""
	}
	return mismatch
}

type recordRule struct {
	input, result string
	// agrees is empty when request and result describe one operation,
	// and otherwise says what is wrong.
	agrees func(*claudeResult, map[string]json.RawMessage) string
}

// The only transcript records that may certify content. Adding a row or
// widening a schema requires review. Each row also requires a unique,
// successful, finished pair, the same file and the checks in confirmationRejection.
// Edit hunks are checked against the actual chain in Rebuild.
var certification = map[[2]string]recordRule{
	// memdirStamped is outside the schema. A memory stamp may change
	// the written content, and the record does not prove those bytes.
	{"claude", "Write"}: {"file_path content", "type filePath content originalFile structuredPatch userModified", func(c *claudeResult, in map[string]json.RawMessage) string {
		var body string
		if c.Content == nil || json.Unmarshal(in["content"], &body) != nil || body != *c.Content {
			return mismatch
		}
		switch {
		case c.Type == "create" && c.OriginalFile == nil && len(c.StructuredPatch) == 0:
			return ""
		case c.Type == "update" && (c.OriginalFile == nil || *c.OriginalFile == ""):
			// Without the old text the patch cannot be checked against
			// the content, and the file's encoding is unknown.
			return "Write update omits the file's previous content"
		case c.Type == "update" && len(c.StructuredPatch) > 0 && transition(*c.OriginalFile, body, c.StructuredPatch):
			return ""
		}
		return mismatch
	}},
	// nearbyLines is context for display. Actual replacement strings,
	// the pre-image and the structured patch still decide the transition.
	{"claude", "Edit"}: {"file_path old_string new_string replace_all", "filePath oldString newString replaceAll originalFile structuredPatch userModified contentNotInModelContext staleRecovered nearbyLines", func(c *claudeResult, in map[string]json.RawMessage) string {
		var old, new string
		var all bool
		return sameOperation(c.OldString != nil && c.NewString != nil && c.ReplaceAll != nil &&
			json.Unmarshal(in["old_string"], &old) == nil && old == *c.OldString &&
			json.Unmarshal(in["new_string"], &new) == nil && new == *c.NewString &&
			(in["replace_all"] == nil || json.Unmarshal(in["replace_all"], &all) == nil) && all == *c.ReplaceAll && len(c.StructuredPatch) > 0)
	}},
	// allow_large changes the size permission only. The result still
	// has to contain every line and pass the same truncation checks.
	{"claude", "Read"}: {"file_path offset limit allow_large", "type file", func(c *claudeResult, _ map[string]json.RawMessage) string {
		return sameOperation(c.Type == "text" && c.File != nil && c.File.StartLine == 1 && c.File.NumLines == c.File.TotalLines && !c.File.Truncated)
	}},
}

// confirmationRejection is empty only for a certified record.
func confirmationRejection(r evidenceRow, c *claudeResult, path string) string {
	rule, ok := certification[[2]string{r.source, r.tool}]
	if !ok || c == nil || !succeeded(r) || r.requests != 1 || r.results != 1 || c.UserModified || c.StaleRecovered {
		return "no matching structured success record"
	}
	in, why := object(r.input.String, rule.input)
	if why != "" {
		return "request: " + why
	}
	var requested string
	if json.Unmarshal(in["file_path"], &requested) != nil || !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return "invalid request path"
	}
	asked := resolvePath(requested, r.cwd)
	if (r.filePath != "" && resolvePath(r.filePath, r.cwd) != asked) || aliasKey(asked) != aliasKey(path) {
		return "request names a different file"
	}
	fields, why := object(r.result.String, rule.result)
	if why != "" {
		return "result: " + why
	}
	reported := c.FilePath
	if r.tool == "Read" {
		if _, why := object(string(fields["file"]), "filePath content numLines startLine totalLines truncatedByTokenCap"); why != "" {
			return "result.file: " + why
		}
		if c.File == nil {
			return "missing Read result file"
		}
		var offset, limit int
		var allowLarge bool
		if v := in["allow_large"]; v != nil && json.Unmarshal(v, &allowLarge) != nil {
			return "invalid Read allow_large"
		}
		if v := in["offset"]; v != nil && (json.Unmarshal(v, &offset) != nil || offset < 0 || offset > 1) {
			return "invalid whole Read offset"
		}
		if v := in["limit"]; v != nil && (json.Unmarshal(v, &limit) != nil || limit < c.File.NumLines) {
			return "invalid whole Read limit"
		}
		reported = c.File.FilePath
	} else {
		const currentContext = " (file state is current in your context — no need to Read it back)"
		text := r.resText.String
		status := "The file " + reported + " has been updated successfully."
		if r.tool == "Write" && c.Type == "create" {
			status = "File created successfully at: " + reported
		}
		if text != status && text != status+currentContext {
			return "unrecognised success status"
		}
	}
	if resolvePath(reported, r.cwd) != path {
		return "result names a different file"
	}
	if raw := fields["structuredPatch"]; raw != nil {
		var hunks []json.RawMessage
		if json.Unmarshal(raw, &hunks) != nil {
			return "invalid structuredPatch"
		}
		for _, h := range hunks {
			if _, why := object(string(h), "oldStart oldLines newStart newLines lines"); why != "" {
				return "result.structuredPatch: " + why
			}
		}
	}
	return rule.agrees(c, in)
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

// Codex rollouts also wrap the summary in a command result. This
// qualifies an Add for comparison only.
var patchEnvelope = regexp.MustCompile(`^Exit code: 0\nWall time: [0-9.]+ seconds\nOutput:\n`)

// patchConfirmed reports whether the result lists exactly the operations
// the patch asked for: each path, with its operation, and nothing else. A
// success heading over some other list confirms none of them.
func patchConfirmed(r evidenceRow, ops []patchOp) bool {
	listed, ok := strings.CutPrefix(patchEnvelope.ReplaceAllString(strings.TrimSpace(r.resText.String), ""), patchHeading)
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

// Even a rejected record may name affected files. Inspect path fields
// independently of decoding a known schema, including repeated keys.
func resultPaths(r evidenceRow) []string {
	if !r.result.Valid {
		return nil
	}
	d := json.NewDecoder(strings.NewReader(r.result.String))
	var paths []string
	var walk func(string) error
	walk = func(key string) error {
		t, err := d.Token()
		if err != nil {
			return err
		}
		switch t {
		case json.Delim('{'), json.Delim('['):
			for d.More() {
				field := key
				if t == json.Delim('{') {
					k, err := d.Token()
					if err != nil {
						return err
					}
					field = strings.ToLower(k.(string))
				}
				if err := walk(field); err != nil {
					return err
				}
			}
			_, err = d.Token()
		case nil:
		default:
			switch key {
			case "filepath", "file_path", "path", "paths", "filepaths", "file_paths", "files":
				if p, ok := t.(string); ok && p != "" {
					paths = append(paths, resolvePath(p, r.cwd))
				}
			}
		}
		return err
	}
	// A truncated record still casts doubt on every path reached so far.
	_ = walk("")
	return paths
}
