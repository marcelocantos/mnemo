// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"context"
	"database/sql"
	"path/filepath"
	"regexp"
	"strings"
)

// Feed reads the paths tool calls name out of mnemo's index, as they
// arrive. It asks the database, not the ingest code, so every provider
// mnemo indexes is covered and a slow disk cannot hold ingest up.
type Feed struct {
	db     *sql.DB
	home   string
	cursor int64
}

// NewFeed starts at the newest indexed message: older calls describe
// files as they no longer are.
func NewFeed(ctx context.Context, db *sql.DB, home string) (*Feed, error) {
	f := &Feed{db: db, home: home}
	return f, db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM messages").Scan(&f.cursor)
}

// feedBatch bounds one poll, so a backfill of old transcripts is walked
// in short reads that do not pin the write-ahead log.
const feedBatch = 5000

// A call is reported when it is made and again when it returns: its
// result row carries no path of its own.
//
// The time limit keeps a backfill of old transcripts from sending mnemo
// round every work tree it ever knew.
const feedQuery = `
SELECT m.id, COALESCE(u.tool_file_path, m.tool_file_path, ''), COALESCE(u.tool_command, m.tool_command, ''),
       COALESCE(sm.cwd, ''), COALESCE(m.timestamp, '') >= strftime('%Y-%m-%dT%H:%M:%SZ', 'now', '-1 hour')
FROM messages m
LEFT JOIN messages u ON m.content_type = 'tool_result' AND u.tool_use_id = m.tool_use_id AND m.tool_use_id != ''
     AND +u.session_id = m.session_id AND +u.content_type = 'tool_use'
LEFT JOIN session_meta sm ON sm.session_id = m.session_id
WHERE m.id > ? AND m.id <= ? AND +m.content_type IN ('tool_use', 'tool_result')`

// Next returns the paths named since the last call, without duplicates.
func (f *Feed) Next(ctx context.Context) ([]string, error) {
	var top int64
	if err := f.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(id), 0) FROM messages").Scan(&top); err != nil || top <= f.cursor {
		return nil, err
	}
	top = min(top, f.cursor+feedBatch)
	rows, err := f.db.QueryContext(ctx, feedQuery, f.cursor, top)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []string
	for rows.Next() {
		var id int64
		var file, command, cwd string
		var fresh bool
		if err := rows.Scan(&id, &file, &command, &cwd, &fresh); err != nil {
			return nil, err
		}
		if !fresh {
			continue
		}
		for _, p := range NamedPaths(f.home, cwd, file, command) {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	f.cursor = top
	return out, nil
}

var pathWord = regexp.MustCompile(`(?:^|[\s'"=(:,;<>&|\[])(~/|\$HOME/|\$\{HOME\}/|/)([^\s'"();|&<>$` + "`" + `*?{}\\,\]]+)`)

// maxNamed bounds what one command can ask for: a generated script can
// hold thousands of paths.
const maxNamed = 200

// NamedPaths returns the absolute paths a tool call names, the session's
// directory first. A path that means nothing costs a failed lookup, so
// this reads the text loosely, inline scripts included.
func NamedPaths(home, cwd, file, command string) []string {
	var out []string
	add := func(p string) {
		if filepath.IsAbs(p) && len(p) < 1024 {
			out = append(out, filepath.Clean(p))
		}
	}
	add(cwd)
	if strings.HasPrefix(file, "~/") {
		file = filepath.Join(home, file[2:])
	} else if file != "" && !filepath.IsAbs(file) && cwd != "" {
		file = filepath.Join(cwd, file)
	}
	add(file)
	for _, m := range pathWord.FindAllStringSubmatch(command, maxNamed) {
		if m[1] == "/" {
			add("/" + m[2])
		} else if home != "" {
			add(filepath.Join(home, m[2]))
		}
	}
	return out
}
