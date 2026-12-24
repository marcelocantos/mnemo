// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// EvidenceScope selects the transcripts to read.
type EvidenceScope struct {
	Since     *time.Time
	Until     *time.Time
	SessionID string
	// Paths limits the rebuild to these absolute paths. Empty means every
	// path a file tool or a heredoc wrote in scope.
	Paths []string
}

var (
	readTools  = []string{"Read", "read_file", "read"}
	shellNames = []string{"Bash", "bash", "Shell", "shell", "exec_command", "run_terminal_command", "local_shell_call", "exec"}
)

// maxExactLine: a Read result line this long may have been cut by the
// tool, so the read cannot stand as a full image.
const maxExactLine = 2000

type evidenceRow struct {
	id        int64
	useTime   string
	resTime   sql.NullString
	session   string
	source    string
	cwd       string
	repo      string
	tool      string
	toolUseID string
	input     sql.NullString
	text      sql.NullString
	filePath  string
	command   string
	isErr     sql.NullInt64
	resText   sql.NullString
	result    sql.NullString // toolUseResult JSON
}

type shellEvent struct {
	t       time.Time
	req     time.Time
	seq     int64
	session string
	source  string
	id      string
	scan    *ShellScan
	raw     string
	ok      bool // ran and reported success
	writes  []HeredocWrite
}

// CollectEvidence reads every tool call in scope that says something
// about a file and returns the evidence per absolute path.
func (d *DB) CollectEvidence(scope EvidenceScope) (map[string][]Evidence, error) {
	if scope.SessionID != "" {
		resolved, err := d.resolveSessionID(scope.SessionID)
		if err != nil {
			return nil, err
		}
		scope.SessionID = resolved
	}
	fileTools := append(ReplayToolNames(), "MultiEdit")
	var names []string
	names = append(names, fileTools...)
	names = append(names, readTools...)
	names = append(names, shellNames...)
	isFile := toSet(fileTools)
	isRead := toSet(readTools)
	isShell := toSet(shellNames)

	args := make([]any, 0, len(names)+3)
	var where []string
	// entries has the timestamp index; messages does not.
	from := "entries e JOIN messages m ON m.entry_id = e.id"
	if scope.Since != nil || scope.Until != nil {
		from = "entries e INDEXED BY idx_entries_timestamp JOIN messages m ON m.entry_id = e.id"
	}
	if scope.Since != nil {
		// Entry and message stamps can differ slightly; widen, then
		// filter on the message's own stamp below.
		where = append(where, "e.timestamp >= ?")
		args = append(args, scope.Since.Add(-time.Minute).UTC().Format(time.RFC3339Nano))
	}
	if scope.Until != nil {
		where = append(where, "e.timestamp <= ?")
		args = append(args, scope.Until.Add(time.Minute).UTC().Format(time.RFC3339Nano))
	}
	if scope.SessionID != "" {
		where = append(where, "m.session_id = ?")
		args = append(args, scope.SessionID)
	}
	where = append(where, "m.content_type = 'tool_use'", "m.is_noise = 0")
	where = append(where, "m.tool_name IN ("+placeholders(len(names))+")")
	for _, n := range names {
		args = append(args, n)
	}

	q := fmt.Sprintf(`
SELECT m.id, m.timestamp, tr.timestamp, m.session_id, COALESCE(sm.source,''), COALESCE(sm.cwd,''), COALESCE(sm.repo,''),
       m.tool_name, COALESCE(m.tool_use_id,''), json(m.tool_input),
       CASE WHEN m.tool_name = 'apply_patch' THEN mnemo_text(m.text, m.text_z) END,
       COALESCE(m.tool_file_path,''), COALESCE(m.tool_command,''),
       tr.is_error,
       CASE WHEN m.tool_name IN ('read_file','read') THEN mnemo_text(tr.text, tr.text_z) END,
       CASE WHEN m.tool_name IN ('Read','Edit','Write','MultiEdit') AND re.id IS NOT NULL THEN
         (SELECT CASE WHEN json_extract(r, '$.toolUseResult.type') = 'image' THEN NULL
                      WHEN json_type(r, '$.toolUseResult') = 'object' THEN json_extract(r, '$.toolUseResult') END
          FROM (SELECT mnemo_raw(re.raw, re.raw_z) AS r))
       END
FROM %s
LEFT JOIN session_meta sm ON sm.session_id = m.session_id
LEFT JOIN messages tr ON tr.tool_use_id = m.tool_use_id AND tr.session_id = m.session_id
  AND tr.content_type = 'tool_result' AND m.tool_use_id IS NOT NULL AND m.tool_use_id != ''
LEFT JOIN entries re ON re.id = tr.entry_id
WHERE %s
ORDER BY m.id`, from, strings.Join(where, " AND "))

	rs, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()

	byPath := map[string][]Evidence{}
	add := func(e Evidence) {
		if e.Path == "" {
			return
		}
		byPath[e.Path] = append(byPath[e.Path], e)
	}
	var shells []shellEvent
	seen := map[int64]bool{}
	lastCD := map[string]string{}

	for rs.Next() {
		var r evidenceRow
		if err := rs.Scan(&r.id, &r.useTime, &r.resTime, &r.session, &r.source, &r.cwd, &r.repo,
			&r.tool, &r.toolUseID, &r.input, &r.text, &r.filePath, &r.command,
			&r.isErr, &r.resText, &r.result); err != nil {
			return nil, err
		}
		if seen[r.id] {
			continue // a tool_use with two result rows
		}
		seen[r.id] = true
		useT := parseStamp(r.useTime)
		if scope.Since != nil && useT.Before(*scope.Since) || scope.Until != nil && useT.After(*scope.Until) {
			continue
		}
		// A change lands when the tool ran, which is nearer its result
		// than its request (a permission prompt can sit between them).
		at := useT
		if r.resTime.Valid {
			if t := parseStamp(r.resTime.String); !t.IsZero() && !t.Before(useT) {
				at = t
			}
		}
		base := Evidence{Time: at, Requested: useT, Seq: r.id * 8, SessionID: r.session, Source: r.source, ToolUseID: r.toolUseID}

		switch {
		case isShell[r.tool]:
			cmd := r.command
			if cmd == "" {
				cmd = r.input.String
			}
			if cmd == "" {
				continue
			}
			// Where a command runs is rarely stated: the shell keeps
			// its directory between calls. Remember the last absolute
			// `cd` per session as one more place it may be running.
			scan := ScanShell(cmd, r.cwd, lastCD[r.session])
			if d := scan.LastCD(); d != "" {
				lastCD[r.session] = d
			}
			if !scan.Mutating() {
				continue
			}
			ev := shellEvent{t: at, req: useT, seq: base.Seq, session: r.session, source: r.source, id: r.toolUseID,
				scan: scan, raw: cmd, ok: r.isErr.Valid && r.isErr.Int64 == 0}
			if ev.ok {
				ev.writes = HeredocWrites(cmd)
			}
			shells = append(shells, ev)

		case isRead[r.tool]:
			for _, e := range readEvidence(base, r) {
				add(e)
			}

		case isFile[r.tool]:
			for _, e := range fileToolEvidence(base, r) {
				add(e)
			}
		}
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}

	// Which paths to judge.
	want := map[string]bool{}
	if len(scope.Paths) > 0 {
		for _, p := range scope.Paths {
			want[filepath.Clean(p)] = true
		}
		for p := range byPath {
			if !want[p] {
				delete(byPath, p)
			}
		}
	} else {
		for p, evs := range byPath {
			for _, e := range evs {
				if e.Kind == EvFull || e.Kind == EvDelta || e.Kind == EvAbsent || e.Kind == EvOpaque {
					want[p] = true
					break
				}
			}
			if !want[p] {
				delete(byPath, p) // only ever read
			}
		}
		for _, sh := range shells {
			for _, w := range sh.writes {
				want[w.Path] = true
			}
		}
	}

	// Shell commands against the wanted paths. Index paths by base name
	// so each command is searched once per distinct name.
	byBase := map[string][]string{}
	for p := range want {
		byBase[filepath.Base(p)] = append(byBase[filepath.Base(p)], p)
	}
	for _, sh := range shells {
		certain := map[string]HeredocWrite{}
		multi := map[string]bool{}
		for _, w := range sh.writes {
			if _, dup := certain[w.Path]; dup {
				multi[w.Path] = true
			}
			certain[w.Path] = w
		}
		touched := map[string]bool{}
		consider := func(p string) {
			if touched[p] {
				return
			}
			t := sh.scan.Touches(p)
			if !t.Named && !t.TreeWide {
				return
			}
			touched[p] = true
			e := Evidence{Time: sh.t, Requested: sh.req, Seq: sh.seq, SessionID: sh.session, Source: sh.source, ToolUseID: sh.id, Path: p}
			if w, ok := certain[p]; ok && !multi[p] && !t.TreeWide && sh.scan.WritersNaming(p) == 1 {
				if w.Append {
					e.Kind, e.New, e.Append, e.Origin = EvDelta, w.Content, true, "shell heredoc append"
				} else {
					e.Kind, e.Content, e.Origin = EvFull, []byte(w.Content), "shell heredoc write"
				}
				add(e)
				return
			}
			e.Kind = EvOpaque
			switch {
			case !sh.ok && t.Named:
				e.Origin = fmt.Sprintf("shell command naming the file failed or has no recorded result (%s): %s", t.What, excerpt(sh.raw))
			case t.Named:
				e.Origin = fmt.Sprintf("shell command may have changed the file (%s): %s", t.What, excerpt(sh.raw))
			default:
				e.Origin = fmt.Sprintf("%s may have rewritten the work tree: %s", t.What, excerpt(sh.raw))
			}
			add(e)
		}
		for base, paths := range byBase {
			if !strings.Contains(sh.raw, base) {
				continue
			}
			for _, p := range paths {
				consider(p)
			}
		}
		if sh.scan.TreeWide() {
			for p := range want {
				consider(p)
			}
		}
	}
	for p := range byPath {
		SortEvidence(byPath[p])
	}
	return byPath, nil
}

// RebuildAll judges every path, in path order.
func RebuildAll(byPath map[string][]Evidence) []FileResult {
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]FileResult, 0, len(paths))
	for _, p := range paths {
		out = append(out, Rebuild(p, byPath[p]))
	}
	return out
}

// SeedEvidence is a full image the operator vouches for: a backup of the
// file as it stood at `at`.
func SeedEvidence(path string, body []byte, at time.Time, detail string) Evidence {
	return Evidence{Time: at, Requested: at, Seq: -1, Path: filepath.Clean(path), Kind: EvFull,
		Content: body, Origin: "operator seed (" + detail + ")", Seed: true}
}

func excerpt(cmd string) string {
	cmd = strings.Join(strings.Fields(cmd), " ")
	if len(cmd) > 100 {
		cmd = cmd[:100] + "…"
	}
	return cmd
}

func toSet(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func parseStamp(s string) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

func resolvePath(p, cwd string) string {
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) || cwd == "" {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(cwd, p))
}

// claudeResult is the toolUseResult object Claude Code records beside a
// tool result. It carries more than the model saw: the edit as applied,
// the file before it, and exact line counts for a read.
type claudeResult struct {
	Type            string  `json:"type"`
	FilePath        string  `json:"filePath"`
	Content         *string `json:"content"`
	OldString       *string `json:"oldString"`
	NewString       *string `json:"newString"`
	OriginalFile    *string `json:"originalFile"`
	ReplaceAll      bool    `json:"replaceAll"`
	StructuredPatch []struct {
		NewStart int      `json:"newStart"`
		Lines    []string `json:"lines"`
	} `json:"structuredPatch"`
	File *struct {
		FilePath   string `json:"filePath"`
		Content    string `json:"content"`
		NumLines   int    `json:"numLines"`
		StartLine  int    `json:"startLine"`
		TotalLines int    `json:"totalLines"`
	} `json:"file"`
}

func parseClaudeResult(r evidenceRow) *claudeResult {
	if !r.result.Valid || r.result.String == "" {
		return nil
	}
	var cr claudeResult
	if json.Unmarshal([]byte(r.result.String), &cr) != nil {
		return nil
	}
	return &cr
}

func readEvidence(base Evidence, r evidenceRow) []Evidence {
	if !r.isErr.Valid || r.isErr.Int64 != 0 {
		return nil
	}
	path := r.filePath
	if path == "" && r.input.Valid {
		path = pathFromInput([]byte(r.input.String))
	}
	base.Path = resolvePath(path, r.cwd)
	base.Kind = EvCheck

	if cr := parseClaudeResult(r); cr != nil && cr.File != nil && cr.Type == "text" {
		f := cr.File
		lines := strings.Split(f.Content, "\n")
		whole := f.StartLine == 1 && f.TotalLines > 0 && f.NumLines == f.TotalLines && len(lines) == f.TotalLines
		for _, l := range lines {
			if len(l) >= maxExactLine {
				whole = false
			}
		}
		if whole {
			base.Kind, base.Content, base.Origin = EvFull, []byte(f.Content), "Read (whole file)"
			base.TextOnly = true
			return []Evidence{base}
		}
		base.StartLine, base.Lines, base.TotalLines, base.Origin = f.StartLine, lines, f.TotalLines, "Read (part of the file)"
		if len(lines) != f.NumLines {
			// content and line count disagree; keep it as a weak check
			base.TotalLines = 0
		}
		return []Evidence{base}
	}

	// Grok read_file: "N→first line\nsecond line…". No total, and the
	// final newline is not recorded, so it can check but never be a base.
	if r.resText.Valid {
		if m := readChunkRe.FindStringSubmatchIndex(r.resText.String); m != nil && m[0] == 0 {
			var n int
			fmt.Sscanf(r.resText.String[m[2]:m[3]], "%d", &n)
			lines := strings.Split(r.resText.String[m[1]:], "\n")
			if len(lines) > 1 {
				lines = lines[:len(lines)-1] // the last line may be cut or be the final newline
			}
			base.StartLine, base.Lines, base.Origin = n, lines, "read_file"
			return []Evidence{base}
		}
	}
	return nil
}

func fileToolEvidence(base Evidence, r evidenceRow) []Evidence {
	input := []byte(r.input.String)
	path := r.filePath
	if path == "" {
		path = pathFromInput(input)
	}
	base.Path = resolvePath(path, r.cwd)

	if !r.isErr.Valid {
		if base.Path == "" {
			return nil
		}
		base.Kind = EvOpaque
		base.Origin = r.tool + " has no recorded result, so whether it ran is unknown"
		return []Evidence{base}
	}
	if r.isErr.Int64 != 0 {
		return nil // the tool refused; nothing changed
	}

	switch r.tool {
	case "Edit", "MultiEdit", "Write":
		if cr := parseClaudeResult(r); cr != nil {
			return claudeFileEvidence(base, r, input, cr)
		}
	}
	if r.tool == "MultiEdit" {
		return multiEditEvidence(base, input)
	}

	row := ToolRow{Timestamp: base.Time, SessionID: r.session, Source: r.source, ToolName: r.tool,
		ToolUseID: r.toolUseID, ToolInput: input, Text: r.text.String, FilePath: r.filePath,
		CWD: r.cwd, Repo: r.repo}
	ok := false
	row.ResultError = &ok
	ops, reason := OpFromToolRow(row)
	if reason != "" {
		if base.Path == "" {
			return nil
		}
		base.Kind = EvOpaque
		base.Origin = r.tool + " could not be read from the transcript (" + reason + ")"
		return []Evidence{base}
	}
	replaceAll := inputBool(input, "replace_all")
	var out []Evidence
	for i, op := range ops {
		e := base
		e.Seq += int64(i)
		e.Path = resolvePath(op.Path, op.CWD)
		e.Origin = r.tool
		switch op.Kind {
		case KindWrite:
			e.Kind, e.Content = EvFull, op.Body
			if r.tool == "apply_patch" && len(op.Body) > 0 {
				// Add File lines are whole lines; the expander drops
				// the last newline.
				e.Content = append(append([]byte(nil), op.Body...), '\n')
			}
		case KindPatch:
			e.Kind, e.Old, e.New, e.ReplaceAll = EvDelta, op.OldString, op.NewString, replaceAll
		case KindDelete:
			e.Kind = EvAbsent
		default:
			continue
		}
		out = append(out, e)
	}
	return out
}

func claudeFileEvidence(base Evidence, r evidenceRow, input []byte, cr *claudeResult) []Evidence {
	var out []Evidence
	if r.tool == "Write" {
		e := base
		e.Kind, e.Origin = EvFull, "Write"
		switch {
		case cr.Content != nil:
			e.Content = []byte(*cr.Content)
		default:
			body, ok := writeBody(input)
			if !ok {
				e.Kind, e.Origin = EvOpaque, "Write whose content is not in the transcript"
			}
			e.Content = body
		}
		return []Evidence{e}
	}
	if cr.OriginalFile != nil {
		e := base
		e.Kind, e.Content, e.Origin = EvFull, []byte(*cr.OriginalFile), r.tool+" pre-image"
		// Recorded by the same reader as Read; assume the same loss.
		e.TextOnly = true
		out = append(out, e)
	}
	if r.tool == "MultiEdit" || cr.OldString == nil || cr.NewString == nil {
		deltas := multiEditEvidence(base, input)
		if len(deltas) == 0 {
			if old, new, _, ok := patchFields(input); ok {
				d := base
				d.Kind, d.Old, d.New, d.ReplaceAll, d.Origin = EvDelta, old, new, inputBool(input, "replace_all"), r.tool
				deltas = []Evidence{d}
			}
		}
		for i := range deltas {
			deltas[i].Seq = base.Seq + 1 + int64(i)
		}
		out = append(out, deltas...)
	} else {
		d := base
		d.Seq++
		// The result holds the edit as applied, which differs from the
		// request when the user amended it at the prompt.
		d.Kind, d.Old, d.New, d.Origin = EvDelta, *cr.OldString, *cr.NewString, r.tool
		d.ReplaceAll = cr.ReplaceAll || inputBool(input, "replace_all")
		out = append(out, d)
	}
	for i, h := range cr.StructuredPatch {
		c := base
		c.Seq = base.Seq + 6
		c.Kind, c.StartLine, c.Origin = EvCheck, h.NewStart, r.tool+" result hunk"
		for _, l := range h.Lines {
			if l == "" || l[0] == '-' || l[0] == '\\' {
				continue
			}
			c.Lines = append(c.Lines, l[1:])
		}
		_ = i
		if len(c.Lines) > 0 {
			out = append(out, c)
		}
	}
	return out
}

func multiEditEvidence(base Evidence, input []byte) []Evidence {
	var m struct {
		Edits []struct {
			Old        string `json:"old_string"`
			New        string `json:"new_string"`
			ReplaceAll bool   `json:"replace_all"`
		} `json:"edits"`
	}
	if json.Unmarshal(input, &m) != nil {
		return nil
	}
	var out []Evidence
	for i, ed := range m.Edits {
		e := base
		e.Seq += int64(i)
		e.Kind, e.Old, e.New, e.ReplaceAll, e.Origin = EvDelta, ed.Old, ed.New, ed.ReplaceAll, "MultiEdit"
		out = append(out, e)
	}
	return out
}

func inputBool(input []byte, key string) bool {
	var m map[string]any
	if json.Unmarshal(input, &m) != nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}
