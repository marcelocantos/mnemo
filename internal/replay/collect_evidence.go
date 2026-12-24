// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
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

var readTools = []string{"Read", "read_file", "read"}

// maxExactLine: a Read result line this long may have been cut by the
// tool, so the read cannot stand as a full image.
const maxExactLine = 2000

type evidenceRow struct {
	id         int64
	useTime    string
	resTime    sql.NullString
	session    string
	source     string
	cwd        string
	sessionCWD string
	repo       string
	tool       string
	toolUseID  string
	input      sql.NullString
	text       sql.NullString
	filePath   string
	command    string
	isErr      sql.NullInt64
	resText    sql.NullString
	result     sql.NullString // toolUseResult JSON
	// requests and results count the calls and results sharing this
	// call's id in its session.
	requests, results int
}

// Timeline stores unknown writers once, not once per file. A script can
// write outside the session's repo, even into a different worktree.
type Timeline struct {
	Paths    map[string][]Evidence
	unknown  []Evidence
	open     []Evidence // ordered by request
	earliest []int      // earliest request in each suffix of unknown
	until    *time.Time
}

// Window selects evidence for a case, retaining one unknown writer between
// observations. A future result cannot supply bytes at the cutoff.
func (t *Timeline) Window(path string, since, until *time.Time) []Evidence {
	var out []Evidence
	// Latest gap before each direct observation is sufficient: at
	// that point the file is already uncertain. Search the shared
	// timeline instead of visiting every command for every file.
	gaps := t.unknown
	var pending *Evidence
	if until != nil {
		n := sort.Search(len(gaps), func(i int) bool { return gaps[i].Time.After(*until) })
		if n < len(gaps) {
			first := &gaps[t.earliest[n]]
			if !first.Requested.After(*until) {
				pending = first
			}
		}
		gaps = gaps[:n]
	}
	if since != nil {
		n := sort.Search(len(gaps), func(i int) bool { return !gaps[i].Time.Before(*since) })
		gaps = gaps[n:]
	}
	appendGap := func(e Evidence) { e.Path = path; out = append(out, e) }
	for _, e := range t.Paths[path] {
		n := sort.Search(len(gaps), func(i int) bool { return !gaps[i].Time.Before(e.Time) })
		if n > 0 {
			appendGap(gaps[n-1])
			gaps = gaps[n:]
		}
		out = append(out, e)
	}
	if len(gaps) > 0 {
		appendGap(gaps[len(gaps)-1])
	}
	if pending != nil {
		appendGap(*pending)
	}
	if len(t.open) > 0 && (until == nil || !t.open[0].Requested.After(*until)) {
		appendGap(t.open[0])
	}
	filtered := out[:0]
	for _, e := range out {
		if since != nil && e.Time.Before(*since) && !e.Unfinished || until != nil && e.Requested.After(*until) {
			continue
		}
		if until != nil && e.Time.After(*until) {
			e.Time, e.Kind, e.Origin, e.Unfinished = *until, EvOpaque, "tool still in progress at cutoff", true
			e.Content, e.Link = nil, false
		}
		filtered = append(filtered, e)
	}
	SortEvidence(filtered)
	return filtered
}

func (d *DB) CollectEvidence(scope EvidenceScope) (map[string][]Evidence, error) {
	t, err := d.CollectTimeline(scope)
	if err != nil {
		return nil, err
	}
	for p := range t.Paths {
		t.Paths[p] = t.Window(p, scope.Since, t.until)
	}
	return t.Paths, nil
}

// timelineQuery selects the tool calls, with their results, that can bear
// on the scope's window.
func timelineQuery(scope EvidenceScope) (string, []any) {
	// Select by either endpoint so a call begun before a seed but
	// finished after it cannot silently disappear. Use the indexed
	// timestamps to bound the scan and parse the exact times below.
	// A day's slack covers RFC3339 offsets. Results have no upper
	// bound: a command may span BOTH boundaries of the window.
	var args []any
	var bounds []string
	if scope.Since != nil {
		bounds = append(bounds, "e.timestamp >= ?")
		args = append(args, scope.Since.UTC().Add(-24*time.Hour).Format(time.RFC3339Nano))
	}
	if scope.Until != nil {
		bounds = append(bounds, "(e.timestamp <= ? OR m.content_type = 'tool_result')")
		args = append(args, scope.Until.UTC().Add(24*time.Hour).Format(time.RFC3339Nano))
	}
	if len(bounds) == 0 {
		bounds = append(bounds, "1")
	}
	var filters []string
	if scope.Since != nil {
		filters = append(filters, "(julianday(COALESCE(tr.timestamp,m.timestamp)) >= julianday(?) OR julianday(m.timestamp) >= julianday(?) OR julianday(m.timestamp) IS NULL)")
		lo := scope.Since.UTC().Format(time.RFC3339Nano)
		args = append(args, lo, lo)
	}
	if scope.Until != nil {
		filters = append(filters, "(julianday(m.timestamp) <= julianday(?) OR julianday(m.timestamp) IS NULL)")
		args = append(args, scope.Until.UTC().Format(time.RFC3339Nano))
	}
	if len(filters) == 0 {
		filters = append(filters, "1")
	}
	// CROSS JOIN pins calls as the outer loop. Left to itself the planner
	// scans all of messages (tens of GB) and probes calls for each row.
	return fmt.Sprintf(`
WITH endpoints AS (
	SELECT m.id, m.session_id, m.tool_use_id, m.content_type
	FROM entries e INDEXED BY idx_entries_timestamp
	JOIN messages m ON m.entry_id = e.id
	WHERE %s AND m.content_type IN ('tool_use','tool_result')
), calls AS (
	SELECT id FROM endpoints WHERE content_type = 'tool_use'
	UNION
	SELECT m.id
	FROM endpoints tr
	JOIN messages m ON m.tool_use_id = tr.tool_use_id AND m.session_id = tr.session_id
	WHERE tr.content_type = 'tool_result' AND tr.tool_use_id != '' AND m.content_type = 'tool_use'
)

SELECT m.id, COALESCE(m.timestamp,''), tr.timestamp, m.session_id, COALESCE(sm.source,''),
       CASE WHEN m.tool_name IN ('Write','Edit','MultiEdit','Read','StrReplace','write','edit','search_replace','apply_patch','Delete','NotebookEdit','read','read_file')
            THEN COALESCE(json_extract(mnemo_raw(e.raw,e.raw_z),'$.cwd'),'') ELSE '' END, COALESCE(sm.cwd,''), COALESCE(sm.repo,''),
       COALESCE(m.tool_name,''), COALESCE(m.tool_use_id,''), json(m.tool_input),
       CASE WHEN m.tool_name = 'apply_patch' THEN mnemo_text(m.text, m.text_z) END,
       COALESCE(m.tool_file_path,''), COALESCE(m.tool_command,''),
       tr.is_error,
       CASE WHEN m.tool_name IN ('read_file','read','apply_patch','exec_command','exec','functions.exec','wait','write_stdin',
                                 'Bash','bash','Shell','shell','Write','Edit','MultiEdit') OR (m.tool_name = 'Read' AND tr.is_error = 1)
            THEN mnemo_text(tr.text, tr.text_z) END,
       CASE WHEN m.tool_name IN ('Read','Edit','Write','MultiEdit','Bash') AND re.id IS NOT NULL THEN
         (SELECT CASE WHEN COALESCE(json_type(r, '$.toolUseResult'), 'null') = 'null' THEN NULL
                      -- One record beside several results is no one call's.
                      WHEN (SELECT COUNT(*) FROM json_each(r, '$.message.content') c
                            WHERE c.type = 'object' AND json_extract(c.value, '$.type') = 'tool_result') > 1 THEN '"shared"'
                      WHEN json_type(r, '$.toolUseResult') != 'object' THEN '"unrecognised"'
                      WHEN json_extract(r, '$.toolUseResult.type') = 'image' THEN NULL
                      ELSE json_extract(r, '$.toolUseResult') END
          FROM (SELECT mnemo_raw(re.raw, re.raw_z) AS r))
       END,
       -- The unary + keeps the planner on the tool_use_id index.
       CASE WHEN COALESCE(m.tool_use_id,'') = '' THEN 0 ELSE
         (SELECT COUNT(*) FROM messages x WHERE x.tool_use_id = m.tool_use_id
            AND +x.session_id = m.session_id AND +x.content_type = 'tool_use') END,
       CASE WHEN COALESCE(m.tool_use_id,'') = '' THEN 0 ELSE
         (SELECT COUNT(*) FROM messages x WHERE x.tool_use_id = m.tool_use_id
            AND +x.session_id = m.session_id AND +x.content_type = 'tool_result') END
FROM calls
CROSS JOIN messages m ON m.id = calls.id
JOIN entries e ON e.id = m.entry_id
LEFT JOIN session_meta sm ON sm.session_id = m.session_id
LEFT JOIN messages tr ON tr.tool_use_id = m.tool_use_id AND tr.session_id = m.session_id
  AND tr.content_type = 'tool_result' AND m.tool_use_id IS NOT NULL AND m.tool_use_id != ''
LEFT JOIN entries re ON re.id = tr.entry_id
WHERE %s
ORDER BY m.id, tr.id`, strings.Join(bounds, " AND "), strings.Join(filters, " AND ")), args
}

// CollectTimeline reads tool calls including concurrent sessions. Only
// the selected session supplies content, other sessions can lower trust.
func (d *DB) CollectTimeline(scope EvidenceScope) (*Timeline, error) {
	if scope.SessionID != "" {
		resolved, err := d.resolveSessionID(scope.SessionID)
		if err != nil {
			return nil, err
		}
		scope.SessionID = resolved
		var first, last string
		if err := d.db.QueryRow(`SELECT timestamp FROM messages WHERE session_id = ? AND timestamp IS NOT NULL ORDER BY julianday(timestamp), timestamp LIMIT 1`, resolved).Scan(&first); err != nil {
			return nil, err
		}
		if err := d.db.QueryRow(`SELECT timestamp FROM messages WHERE session_id = ? AND timestamp IS NOT NULL ORDER BY julianday(timestamp) DESC, timestamp DESC LIMIT 1`, resolved).Scan(&last); err != nil {
			return nil, err
		}
		if scope.Since == nil {
			lo := parseStamp(first)
			scope.Since = &lo
		}
		if scope.Until == nil {
			hi := parseStamp(last)
			scope.Until = &hi
		}
	}
	q, args := timelineQuery(scope)

	isFile := toSet(append(ReplayToolNames(), "MultiEdit", "NotebookEdit"))
	isRead := toSet(readTools)
	rs, err := d.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rs.Close()

	timeline := &Timeline{Paths: map[string][]Evidence{}, until: scope.Until}
	byPath := timeline.Paths
	external := map[string][]Evidence{}
	add := func(e Evidence) {
		other := scope.SessionID != "" && e.SessionID != scope.SessionID
		switch {
		case other && (e.observed || e.Kind == EvCheck):
			e = witness(e)
		case other:
			e = witness(e)
			e.Kind, e.Origin, e.Content = EvOpaque, "another session may have changed the file", nil
		}
		if !filepath.IsAbs(e.Path) {
			if e.Kind != EvCheck {
				if e.Path != "" {
					e.Origin += " with unresolved path " + e.Path
				}
				e.Kind, e.Content, e.Link = EvOpaque, nil, false
				e.Old, e.New = "", ""
				if e.Unfinished {
					timeline.open = append(timeline.open, e)
				} else {
					timeline.unknown = append(timeline.unknown, e)
				}
			}
			return
		}
		if other {
			external[e.Path] = append(external[e.Path], e)
			return
		}
		byPath[e.Path] = append(byPath[e.Path], e)
	}
	var prev int64
	for rs.Next() {
		var r evidenceRow
		if err := rs.Scan(&r.id, &r.useTime, &r.resTime, &r.session, &r.source, &r.cwd, &r.sessionCWD, &r.repo,
			&r.tool, &r.toolUseID, &r.input, &r.text, &r.filePath, &r.command,
			&r.isErr, &r.resText, &r.result, &r.requests, &r.results); err != nil {
			return nil, err
		}
		useT := parseStamp(r.useTime)
		if scope.Until != nil && useT.After(*scope.Until) {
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
		if scope.Since != nil && !at.IsZero() && at.Before(*scope.Since) {
			continue
		}
		base := Evidence{Time: at, Requested: useT, Seq: r.id, SessionID: r.session, Source: r.source, ToolUseID: r.toolUseID}
		base.Unfinished = !r.isErr.Valid || parseStamp(r.resTime.String).Before(useT) || useT.IsZero()
		if r.id == prev {
			base.Kind, base.Origin = EvOpaque, "ambiguous duplicate tool result"
			add(base)
			continue
		}
		prev = r.id
		if ambiguous(r) {
			// Nothing this call's "result" says is known to be its own.
			// Where there are fewer results than calls, one never finished.
			base.Unfinished = base.Unfinished || r.results < r.requests || leftRunning(r)
			r.isErr.Valid, r.result.Valid, r.resText.String = false, false, ""
			if isRead[r.tool] {
				e := readEvidence(base, r)
				if filepath.IsAbs(e.Path) {
					e.Origin = "Read whose result cannot be told from another call's"
					add(e)
				}
				continue
			}
		}
		if isRead[r.tool] {
			// A read with no result saw nothing and changed nothing.
			if base.Unfinished {
				continue
			}
			e := readEvidence(base, r)
			if !filepath.IsAbs(e.Path) {
				// As for writes, the session directory gives a candidate.
				// A guessed path may contradict content, not supply it.
				e = witness(e)
				e.Path = resolvePath(e.Path, r.sessionCWD)
			}
			// A read whose file cannot be named bears on no path.
			if filepath.IsAbs(e.Path) {
				add(e)
			}
			continue
		}
		if isFile[r.tool] {
			if base.Unfinished {
				r.isErr.Valid = false
			}
			for _, e := range fileToolEvidence(base, r) {
				if e.Path != "" && !filepath.IsAbs(e.Path) {
					// Session metadata gives a candidate, not proof of the
					// directory used by a particular tool. The candidate
					// only casts doubt, and so does the unnamed writer
					// across worktrees.
					candidate := resolvePath(e.Path, r.sessionCWD)
					if filepath.IsAbs(candidate) {
						guess := witness(e)
						guess.Path = candidate
						guess.Origin += " with a path resolved from the session directory"
						add(guess)
					}
				}
				add(e)
			}
			continue
		}
		// Unknown tools can execute code too (e.g. functions.exec).
		// Never infer safety from a missing filename or a different cwd.
		cmd := r.command
		if cmd == "" {
			cmd = r.input.String
		}
		if leftRunning(r) {
			base.Unfinished = true
		}
		if r.tool == "Bash" || r.tool == "bash" || r.tool == "exec_command" || r.tool == "Shell" || r.tool == "shell" {
			if plainInspection(cmd) {
				continue
			}
			if inputBool([]byte(r.input.String), "run_in_background") || strings.HasSuffix(strings.TrimSpace(cmd), "&") {
				base.Unfinished = true
			}
			if r.source == "claude" && r.tool == "Bash" {
				if writes := HeredocWrites(cmd); len(writes) == 1 {
					w := writes[0]
					e := base
					e.Path = w.Path
					if succeeded(r) && !e.Unfinished && ranWhole(r) {
						if w.Append {
							e.Kind, e.New, e.Append, e.Origin = EvDelta, w.Content, true, "shell heredoc append"
						} else {
							e.Kind, e.Content, e.Origin = EvFull, []byte(w.Content), "shell heredoc write"
						}
						e.Link = true
						add(e)
						continue
					}
					// List the file, and fall through: the command also
					// counts as one that may have written anything.
					e.Kind, e.Origin = EvOpaque, "shell heredoc not confirmed to have written the file and finished"
					add(e)
				}
			}
			if m := singleSubstitution.FindStringSubmatch(cmd); m != nil {
				base.Path = filepath.Clean(m[1])
			}
		}
		base.Kind, base.Origin = EvOpaque, r.tool+" may have changed the file"
		if base.Path != "" {
			base.Origin += " (sed)"
		}
		add(base)
	}
	if err := rs.Err(); err != nil {
		return nil, err
	}
	// One file can be recorded under two spellings. A change through the
	// other one is a change to this file, with content that is not ours to
	// claim.
	spellings := map[string][]string{}
	for p := range byPath {
		spellings[aliasKey(p)] = append(spellings[aliasKey(p)], p)
	}
	for p := range external {
		if _, ok := byPath[p]; !ok {
			spellings[aliasKey(p)] = append(spellings[aliasKey(p)], p)
		}
	}
	paths := scope.Paths
	if len(paths) == 0 {
		for p, evs := range byPath {
			// A file only ever looked at, with no text (an image, say),
			// gives nothing to rebuild.
			if slices.ContainsFunc(evs, func(e Evidence) bool {
				return !e.observed || e.Kind == EvFull || e.Kind == EvCheck
			}) {
				paths = append(paths, p)
			}
		}
	}
	timeline.Paths = make(map[string][]Evidence, len(paths))
	for _, p := range paths {
		p = filepath.Clean(p)
		evs := append(append([]Evidence(nil), byPath[p]...), external[p]...)
		for _, other := range spellings[aliasKey(p)] {
			if other == p {
				continue
			}
			for _, group := range [][]Evidence{byPath[other], external[other]} {
				for _, e := range group {
					switch {
					case e.confirmed == p:
						continue
					case e.observed || e.Kind == EvCheck:
						e = witness(e)
						e.Origin += " under another spelling of the path, " + other
					default:
						e = witness(e)
						e.Kind, e.Origin = EvOpaque, "changed under another spelling of the path, "+other
						e.Content, e.Old, e.New = nil, "", ""
					}
					e.Path = p
					evs = append(evs, e)
				}
			}
		}
		SortEvidence(evs)
		timeline.Paths[p] = evs
	}
	SortEvidence(timeline.unknown)
	sort.SliceStable(timeline.open, func(i, j int) bool { return timeline.open[i].Requested.Before(timeline.open[j].Requested) })
	// A result beyond a case's cutoff still matters if its request
	// preceded the cutoff. Index the earliest such request once.
	timeline.earliest = make([]int, len(timeline.unknown))
	for i := len(timeline.unknown) - 1; i >= 0; i-- {
		first := i
		if i+1 < len(timeline.unknown) {
			next := timeline.earliest[i+1]
			if timeline.unknown[next].Requested.Before(timeline.unknown[i].Requested) {
				first = next
			}
		}
		timeline.earliest[i] = first
	}
	return timeline, nil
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
	return Evidence{Time: at, Requested: at, Seq: -1, Path: filepath.Clean(path), Kind: EvFull, Link: true,
		Content: body, Origin: "operator seed (" + detail + ")", Seed: true}
}

func toSet(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// aliasKey is equal for spellings that can name one file: letter case,
// which macOS and Windows ignore by default, and macOS's /tmp, /var and
// /etc links into /private. Other symlinks are not visible here.
func aliasKey(p string) string {
	k := strings.ToLower(p)
	for _, dir := range []string{"/tmp/", "/var/", "/etc/"} {
		if strings.HasPrefix(k, "/private"+dir) {
			return strings.TrimPrefix(k, "/private")
		}
	}
	return k
}

func parseStamp(s string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func resolvePath(p, cwd string) string {
	if p == "" {
		return ""
	}
	if filepath.IsAbs(p) || cwd == "" || strings.HasPrefix(p, "~/") {
		return filepath.Clean(p)
	}
	return filepath.Clean(filepath.Join(cwd, p))
}

// claudeResult is the toolUseResult object Claude Code records beside a
// tool result. It carries more than the model saw: the edit as applied,
// the file before it, and exact line counts for a read.
type claudeResult struct {
	Type            string            `json:"type"`
	FilePath        string            `json:"filePath"`
	Content         *string           `json:"content"`
	OldString       *string           `json:"oldString"`
	NewString       *string           `json:"newString"`
	OriginalFile    *string           `json:"originalFile"`
	ReplaceAll      *bool             `json:"replaceAll"`
	StructuredPatch []claudeHunk      `json:"structuredPatch"`
	Edits           []json.RawMessage `json:"edits"`
	UserModified    bool              `json:"userModified"`
	StaleRecovered  bool              `json:"staleRecovered"`

	// Bash
	BackgroundTaskID          string `json:"backgroundTaskId"`
	BackgroundedByUser        bool   `json:"backgroundedByUser"`
	AssistantAutoBackgrounded bool   `json:"assistantAutoBackgrounded"`
	Interrupted               bool   `json:"interrupted"`
	ReturnCodeInterpretation  string `json:"returnCodeInterpretation"`

	File *struct {
		FilePath   string  `json:"filePath"`
		Content    *string `json:"content"`
		NumLines   int     `json:"numLines"`
		StartLine  int     `json:"startLine"`
		TotalLines int     `json:"totalLines"`
		Truncated  bool    `json:"truncatedByTokenCap"`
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

// witness strips evidence of the power to extend the chain. A whole
// image becomes a comparison, which can still contradict the content
// built from elsewhere.
func witness(e Evidence) Evidence {
	if e.Kind == EvFull {
		e.Kind, e.StartLine, e.Lines = EvCheck, 1, strings.Split(string(e.Content), "\n")
		e.TotalLines = len(e.Lines)
		e.Content = nil
	}
	e.Link = false
	return e
}

// readEvidence turns a finished read into exactly one piece of evidence.
// A form it does not know is opaque: the file may not be what was
// rebuilt, and no result of a read is ever dropped.
func readEvidence(base Evidence, r evidenceRow) Evidence {
	path := r.filePath
	if path == "" && r.input.Valid {
		path = pathFromInput([]byte(r.input.String))
	}
	base.Path = resolvePath(path, r.cwd)
	base.observed = true
	as := func(kind EvidenceKind, origin string) Evidence {
		base.Kind, base.Origin = kind, origin
		return base
	}
	if !r.isErr.Valid || r.isErr.Int64 != 0 {
		msg := strings.ToLower(r.resText.String)
		if strings.Contains(msg, "file does not exist") || strings.Contains(msg, "no such file") {
			return as(EvMissing, "Read found no file")
		}
		return as(EvOpaque, "Read failed, so the file's state is unknown")
	}

	if cr := parseClaudeResult(r); cr != nil {
		if cr.Type == "file_unchanged" {
			return as(EvSeen, "Read (unchanged)")
		}
		if f := cr.File; f != nil && cr.Type == "text" {
			if f.FilePath != "" {
				reported := resolvePath(f.FilePath, r.cwd)
				if !samePath(base.Path, reported) {
					return as(EvOpaque, "Read result names a different file")
				}
				base.Path = reported
			}
			if f.Content == nil || f.StartLine < 1 || f.NumLines < 1 || f.TotalLines < f.NumLines || f.StartLine > f.TotalLines-f.NumLines+1 ||
				len(strings.Split(*f.Content, "\n")) != f.NumLines {
				return as(EvOpaque, "incomplete or inconsistent Read result")
			}
			lines := strings.Split(*f.Content, "\n")
			for _, l := range lines {
				if len(l) >= maxExactLine {
					return as(EvOpaque, "Read may contain truncated lines")
				}
			}
			if f.StartLine == 1 && f.NumLines == f.TotalLines && !f.Truncated {
				base.Content, base.TextOnly, base.Link = []byte(*f.Content), true, true
				return as(EvFull, "Read (whole file)")
			}
			base.StartLine, base.Lines, base.TotalLines = f.StartLine, lines, f.TotalLines
			return as(EvCheck, "Read (part of the file)")
		}
	}

	// Grok read_file: "N→first line\nsecond line…". No total, and the
	// final newline is not recorded, so it can compare but never be a base.
	if m := readChunkRe.FindStringSubmatchIndex(r.resText.String); m != nil && m[0] == 0 {
		var n int
		fmt.Sscanf(r.resText.String[m[2]:m[3]], "%d", &n)
		// Every line is compared, the last one too: one that was cut
		// short lowers the verdict, which is the safe mistake. Only the
		// empty tail a final newline leaves is dropped.
		lines := strings.Split(r.resText.String[m[1]:], "\n")
		if len(lines) > 1 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		base.StartLine, base.Lines = n, lines
		return as(EvCheck, "read_file")
	}
	return as(EvOpaque, "Read returned no text to compare (an image or an unrecognised form)")
}

func fileToolEvidence(base Evidence, r evidenceRow) []Evidence {
	input := []byte(r.input.String)
	path := r.filePath
	if path == "" {
		path = pathFromInput(input)
	}
	base.Path = resolvePath(path, r.cwd)
	base.Origin = r.tool

	if r.tool == "apply_patch" {
		return patchEvidence(base, r)
	}
	if r.source == "codex" {
		base.Kind, base.Origin = EvOpaque, "Codex tool result does not confirm a write"
		return []Evidence{base}
	}
	if !r.isErr.Valid {
		base.Kind = EvOpaque
		base.Origin = r.tool + " has no recorded result, so whether it ran is unknown"
		return []Evidence{base}
	}
	if r.isErr.Int64 != 0 {
		base.Kind, base.Origin = EvOpaque, r.tool+" failed and may have changed the file"
		return []Evidence{base}
	}

	switch r.tool {
	case "Edit", "MultiEdit", "Write":
		if cr := parseClaudeResult(r); cr != nil {
			if cr.FilePath != "" {
				actual := resolvePath(cr.FilePath, r.cwd)
				if !samePath(base.Path, actual) {
					// Neither file is known to have been written as asked.
					asked, named := base, base
					asked.Kind, asked.Origin = EvOpaque, r.tool+" result names a different file"
					named.Kind, named.Origin, named.Path = EvOpaque, r.tool+" asked for another file reports this one", actual
					return []Evidence{asked, named}
				}
				if actual != base.Path && base.Path != "" {
					other := base
					other.Kind, other.Origin = EvOpaque, "tool result names a different path"
					other.confirmed = actual
					base.Path = actual
					return append([]Evidence{other}, claudeFileEvidence(base, r, input, cr)...)
				}
				base.Path = actual
			}
			return claudeFileEvidence(base, r, input, cr)
		}
		if r.result.Valid {
			base.Kind, base.Origin = EvOpaque, "malformed "+r.tool+" result"
			return []Evidence{base}
		}
	}
	// With no structured result the bytes can only come from the request.
	if amended(r, nil) {
		base.Kind, base.Origin = EvOpaque, r.tool+" was amended and the result does not say what was written"
		return []Evidence{base}
	}
	var out []Evidence
	if staleOnDisk(r, nil) && r.tool != "Write" {
		stale := base
		stale.Kind, stale.Origin = EvOpaque, r.tool+" found the file changed on disk"
		out = append(out, stale)
	}
	if r.tool == "MultiEdit" {
		return append(out, multiEditEvidence(base, input)...)
	}

	row := ToolRow{Timestamp: base.Time, SessionID: r.session, Source: r.source, ToolName: r.tool,
		ToolUseID: r.toolUseID, ToolInput: input, Text: r.text.String, FilePath: r.filePath,
		CWD: r.cwd, Repo: r.repo}
	ok := false
	row.ResultError = &ok
	ops, reason := OpFromToolRow(row)
	if reason != "" {
		base.Kind = EvOpaque
		base.Origin = r.tool + " could not be read from the transcript (" + reason + ")"
		return []Evidence{base}
	}
	replaceAll := inputBool(input, "replace_all")
	for _, op := range ops {
		e := base
		e.Path = resolvePath(op.Path, op.CWD)
		e.Origin = r.tool
		switch op.Kind {
		case KindWrite:
			e.Kind, e.Content, e.Link = EvFull, op.Body, true
		case KindPatch:
			if _, _, _, ok := strictPatch(input); !ok {
				e.Kind, e.Origin = EvOpaque, r.tool+" has incomplete edit fields"
				break
			}
			e.Kind, e.Old, e.New, e.ReplaceAll, e.Link = EvDelta, op.OldString, op.NewString, replaceAll, true
		case KindDelete:
			e.Kind, e.Link = EvAbsent, true
		default:
			e.Kind, e.Origin = EvOpaque, r.tool+" made a change of an unknown kind"
		}
		out = append(out, e)
	}
	return out
}

func claudeFileEvidence(base Evidence, r evidenceRow, input []byte, cr *claudeResult) []Evidence {
	doubt := func(why string) Evidence {
		e := base
		e.Kind, e.Origin = EvOpaque, r.tool+" "+why
		return e
	}
	changed := amended(r, cr)
	var pre *string
	if cr.OriginalFile != nil && *cr.OriginalFile != "" {
		// Claude leaves a large pre-image out, sometimes as "" beside a
		// hunk far down the file, so an empty one says nothing.
		pre = cr.OriginalFile
	}

	if r.tool == "Write" {
		e := base
		e.Kind, e.Origin, e.Link = EvFull, "Write", true
		req, asked := writeBody(input)
		switch {
		case cr.Content != nil:
			if changed && asked && string(req) == *cr.Content {
				return []Evidence{doubt("says it was amended but reports the requested bytes")}
			}
			e.Content = []byte(*cr.Content)
		case changed:
			return []Evidence{doubt("was amended and the result does not say what was written")}
		case asked:
			e.Content = req
		default:
			return []Evidence{doubt("whose content is not in the transcript")}
		}
		out := []Evidence{e}
		post := string(e.Content)
		if why := contradiction(cr.StructuredPatch, pre, &post); why != "" {
			out = append(out, doubt("result has "+why))
		}
		return out
	}

	var out []Evidence
	if pre != nil {
		e := base
		e.Kind, e.Content, e.Origin, e.Link = EvFull, []byte(*pre), r.tool+" pre-image", true
		// Recorded by the same reader as Read; assume the same loss.
		e.TextOnly = true
		out = append(out, e)
	} else if staleOnDisk(r, cr) {
		out = append(out, doubt("found the file changed on disk"))
	}
	if (cr.OldString == nil) != (cr.NewString == nil) {
		return append(out, doubt("result is incomplete"))
	}

	var deltas []Evidence
	if r.tool == "MultiEdit" || cr.OldString == nil {
		if changed {
			return append(out, doubt("was amended and the result does not say what was applied"))
		}
		if r.tool == "MultiEdit" {
			deltas = multiEditEvidence(base, input)
		} else if old, new, _, ok := strictPatch(input); ok {
			d := base
			d.Kind, d.Old, d.New, d.ReplaceAll, d.Origin = EvDelta, old, new, inputBool(input, "replace_all"), r.tool
			d.Link = true
			deltas = []Evidence{d}
		}
		if len(deltas) == 0 {
			return append(out, doubt("is missing edit fields"))
		}
		if !agreesWithRequest(cr, deltas) {
			return append(out, doubt("result disagrees with the request"))
		}
	} else {
		// The result holds the edit as applied, which differs from the
		// request when the user amended it at the prompt.
		old, haveOld := stringField(input, "old_string")
		new, haveNew := stringField(input, "new_string")
		if changed && haveOld && haveNew && old == *cr.OldString && new == *cr.NewString {
			return append(out, doubt("says it was amended but reports the requested bytes"))
		}
		d := base
		d.Kind, d.Old, d.New, d.Origin, d.Link = EvDelta, *cr.OldString, *cr.NewString, r.tool, true
		if cr.ReplaceAll != nil {
			d.ReplaceAll = *cr.ReplaceAll
		} else {
			d.ReplaceAll = !changed && inputBool(input, "replace_all")
		}
		deltas = []Evidence{d}
	}

	// What the hunks say was there is compared before the edit, and what
	// they say is there now, after it.
	var after []Evidence
	for _, h := range cr.StructuredPatch {
		was, is, ok := h.sides()
		c := base
		c.Kind, c.StartLine, c.Lines, c.noEOL, c.Origin = EvCheck, is.start, is.lines, is.noEOL, r.tool+" result hunk"
		// A hunk with no surviving line, or one that cannot be read, has
		// nothing to compare. It does not show that the file is empty.
		if !ok || is.start < 1 || len(is.lines) == 0 {
			c.Kind, c.Lines, c.Origin = EvOpaque, nil, r.tool+" result hunk that cannot be compared"
		}
		after = append(after, c)
		if ok && len(was.lines) > 0 {
			b := base
			b.Kind, b.StartLine, b.Lines, b.noEOL, b.Origin = EvCheck, was.start, was.lines, was.noEOL, r.tool+" result hunk, before the edit,"
			b.asShown, b.beforeEdit = true, true
			out = append(out, b)
		}
	}
	out = append(append(out, deltas...), after...)

	var post *string
	if pre != nil && !slices.ContainsFunc(deltas, func(e Evidence) bool { return e.Kind != EvDelta }) {
		got, ok := applied(*pre, deltas)
		if !ok {
			return append(out, doubt("result has an edit that does not apply to its pre-image"))
		}
		post = &got
	}
	if why := contradiction(cr.StructuredPatch, pre, post); why != "" {
		out = append(out, doubt("result has "+why))
	}
	return out
}

func strictPatch(input []byte) (string, string, string, bool) {
	var fields struct {
		Old *string `json:"old_string"`
		New *string `json:"new_string"`
		All bool    `json:"replace_all"`
	}
	if json.Unmarshal(input, &fields) != nil || fields.Old == nil || fields.New == nil {
		return "", "", "", false
	}
	return *fields.Old, *fields.New, pathFromInput(input), true
}

func multiEditEvidence(base Evidence, input []byte) []Evidence {
	var m struct {
		Edits []json.RawMessage `json:"edits"`
	}
	if json.Unmarshal(input, &m) != nil || len(m.Edits) == 0 {
		base.Kind, base.Origin = EvOpaque, "missing MultiEdit edits"
		return []Evidence{base}
	}
	var out []Evidence
	for _, ed := range m.Edits {
		e := base
		old, new, _, ok := strictPatch(ed)
		if !ok {
			e.Kind, e.Origin = EvOpaque, "incomplete MultiEdit edit"
		} else {
			e.Kind, e.Old, e.New, e.ReplaceAll, e.Origin = EvDelta, old, new, inputBool(ed, "replace_all"), "MultiEdit"
			e.Link = true
		}
		out = append(out, e)
	}
	return out
}

// The legacy expander discards context, joins unrelated hunks and
// treats an insertion as a replacement with an empty anchor. It cannot
// certify an update. Enumerate every affected path, including moves
// and partially applied failures. Only a confirmed Add has literal bytes.
func patchEvidence(base Evidence, r evidenceRow) []Evidence {
	lines := strings.Split(strings.TrimSpace(r.text.String), "\n")
	var ops []patchOp
	var out []Evidence
	for i, line := range lines {
		for _, prefix := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: ", "*** Move to: "} {
			path, ok := strings.CutPrefix(line, prefix)
			if !ok {
				continue
			}
			path = resolvePath(strings.TrimSpace(path), r.cwd)
			e := base
			e.Path = path
			e.Kind, e.Origin = EvOpaque, "apply_patch: update, move or unconfirmed result"
			out = append(out, e)
			if prefix == "*** Move to: " && len(ops) > 0 {
				ops[len(ops)-1].to = path
				continue
			}
			op := byte('M')
			switch prefix {
			case "*** Add File: ":
				op = 'A'
			case "*** Delete File: ":
				op = 'D'
			}
			ops = append(ops, patchOp{op: op, path: path, line: i})
		}
	}
	if len(out) == 0 {
		base.Kind, base.Origin = EvOpaque, "unreadable apply_patch"
		return []Evidence{base}
	}
	whole := len(lines) >= 3 && lines[0] == "*** Begin Patch" && lines[len(lines)-1] == "*** End Patch"
	if !whole || !patchConfirmed(r, ops) {
		return out
	}
	// A confirmed patch names each path once, so evidence and operation
	// pair by path.
	for _, o := range ops {
		for k := range out {
			e := &out[k]
			if e.Path != o.path {
				continue
			}
			switch o.op {
			case 'D':
				e.Kind, e.Origin, e.Link = EvAbsent, "apply_patch delete", true
			case 'A':
				var body strings.Builder
				j := o.line + 1
				for ; j < len(lines) && strings.HasPrefix(lines[j], "+"); j++ {
					body.WriteString(lines[j][1:])
					body.WriteByte('\n')
				}
				if j > o.line+1 && j < len(lines) && strings.HasPrefix(lines[j], "*** ") {
					e.Kind, e.Content, e.Origin, e.Link = EvFull, []byte(body.String()), "apply_patch add", true
				}
			}
		}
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
