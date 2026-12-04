// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sort"
	"strings"
	"time"
)

// SourceDriftEntry is one indexed transcript source that has drifted
// from what was ingested.
type SourceDriftEntry struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"` // "deleted" | "truncated" | "rewritten"
	Offset int64  `json:"offset"`
	Size   int64  `json:"size"` // -1 when the file is gone
}

func fingerprintMtime(info os.FileInfo) string {
	return info.ModTime().UTC().Format(time.RFC3339Nano)
}

// statFingerprint stat()s a file and returns (size, mtime) suitable
// for ingest_state.recorded_size/recorded_mtime — the 🎯T68.6
// fingerprint that lets SourceDrift detect same-size in-place
// rewrites (size unchanged, mtime moved). Returns (0, "") when the
// file can't be stat'd, which the writer stores as NULL.
func statFingerprint(path string) (int64, string) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, ""
	}
	return info.Size(), fingerprintMtime(info)
}

// SourceDriftReport summarises lost-source state across the indexed
// transcript files (🎯T68.6).
type SourceDriftReport struct {
	Deleted   int                `json:"deleted"`
	Truncated int                `json:"truncated"`
	Rewritten int                `json:"rewritten"`
	Examples  []SourceDriftEntry `json:"examples"`
}

// ingestCursor is one row from ingest_state with the optional
// fingerprint columns (🎯T68.6).
type ingestCursor struct {
	offset        int64
	recordedSize  sql.NullInt64
	recordedMtime sql.NullString
}

func (c ingestCursor) rewritten(info os.FileInfo) bool {
	if !c.recordedSize.Valid || !c.recordedMtime.Valid || info.Size() != c.recordedSize.Int64 {
		return false
	}
	// RFC3339Nano omits trailing fractional zeros, so strings in this
	// format cannot be compared chronologically.
	recorded, err := time.Parse(time.RFC3339Nano, c.recordedMtime.String)
	return err == nil && info.ModTime().After(recorded)
}

// readIngestCursors snapshots ingest_state into an in-memory map for
// drift detection. Cheap — one query, one pass.
func (s *Store) readIngestCursors() map[string]ingestCursor {
	rows, err := s.readDB.Query(
		`SELECT path, offset, recorded_size, recorded_mtime FROM ingest_state`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]ingestCursor{}
	for rows.Next() {
		var p string
		var c ingestCursor
		if err := rows.Scan(&p, &c.offset, &c.recordedSize, &c.recordedMtime); err != nil {
			continue
		}
		out[p] = c
	}
	return out
}

// SourceDrift detects indexed transcript sources that have drifted
// out from under the index (🎯T68.6). Read-only; never modifies state.
//
//   - file gone                           → "deleted"
//   - current size < the ingested offset  → "truncated"
//   - same size, mtime newer than recorded → "rewritten" (an in-place
//     edit at the same byte count; only detectable when the fingerprint
//     was recorded by ingest)
//
// Under the durable-tier model this is NOT an error: Claude Code prunes
// transcripts, the index is the authoritative durable copy, and the
// state-reconciler (ReconcileSourceState) propagates the condition
// onto session_meta as a tag rather than removing rows.
func (s *Store) SourceDrift() SourceDriftReport {
	cursors := s.readIngestCursors()
	paths := make([]string, 0, len(cursors))
	for p := range cursors {
		paths = append(paths, p)
	}
	sort.Strings(paths)

	const maxExamples = 20
	var rep SourceDriftReport
	for _, p := range paths {
		c := cursors[p]
		info, err := os.Stat(p)
		if err != nil {
			if os.IsNotExist(err) {
				rep.Deleted++
				if len(rep.Examples) < maxExamples {
					rep.Examples = append(rep.Examples,
						SourceDriftEntry{Path: p, Kind: "deleted", Offset: c.offset, Size: -1})
				}
			}
			continue
		}
		if info.Size() < c.offset {
			rep.Truncated++
			if len(rep.Examples) < maxExamples {
				rep.Examples = append(rep.Examples,
					SourceDriftEntry{Path: p, Kind: "truncated", Offset: c.offset, Size: info.Size()})
			}
			continue
		}
		if c.rewritten(info) {
			rep.Rewritten++
			if len(rep.Examples) < maxExamples {
				rep.Examples = append(rep.Examples,
					SourceDriftEntry{Path: p, Kind: "rewritten", Offset: c.offset, Size: info.Size()})
			}
		}
	}
	return rep
}

// ReconcileSourceState propagates the current state of each indexed
// transcript source onto session_meta as a valid-time tag — the Law 2
// (state convergence) reconciler of 🎯T68.6's bitemporal model. It
// never removes rows; it only writes the tag.
//
// For each indexed source path:
//   - file gone                → tag the session "deleted_at=<now>"
//   - size < ingested offset   → tag the session "truncated_at=<now>"
//   - otherwise                → no-op (session stays "live")
//
// Idempotent within a status class: a session already tagged
// "deleted_at=…" is not re-tagged just because the file is still gone;
// only a status-class transition (e.g. live → deleted, truncated →
// deleted) writes. Re-livening (deleted → live when a source returns)
// is intentionally NOT modelled here — a tag is informational and a
// once-pruned source coming back is rare; conservative defer.
//
// Maps source path → session_id via the Claude Code convention
// (basename without ".jsonl"). Paths that don't match the convention
// are skipped.
//
// Returns the number of sessions whose tag was newly written or
// transitioned class.
func (s *Store) ReconcileSourceState(now time.Time) (int, error) {
	return s.ReconcileSourceStateContext(context.Background(), now)
}

// ReconcileSourceStateContext is the context-aware form of
// ReconcileSourceState used by the periodic stream reconciler.
//
// Performance invariants:
//   - Non-transcript ingest_state paths (docs, configs, skills) are filtered
//     out via sessionIDFromPath BEFORE calling os.Stat.
//   - Sessions already tagged "deleted_at=..." are terminal (re-livening is
//     not modelled) and are skipped BEFORE calling os.Stat or querying
//     session_meta per row.
//   - Existing non-live status classes are loaded in one query so already-
//     tagged truncated/rewritten sessions do not trigger per-row lookups.
func (s *Store) ReconcileSourceStateContext(ctx context.Context, now time.Time) (int, error) {
	cursors := s.readIngestCursors()
	if len(cursors) == 0 {
		return 0, nil
	}
	existing := s.readNonLiveSourceStatusClasses()

	type tagUpdate struct {
		sessionID string
		class     string
	}
	var candidates []tagUpdate
	statFn := s.sourceStateStat
	if statFn == nil {
		statFn = os.Stat
	}
	checked := 0
	for path, c := range cursors {
		checked++
		if checked&0xff == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		// Derive the id the way the file's OWN parser does (🎯T127) BEFORE
		// stat'ing, so non-transcript entries (docs, plans, skills) never
		// pay a syscall or invent phantom sessions.
		sessionID, ok := sessionIDFromPath(path)
		if !ok {
			continue
		}
		curClass := existing[sessionID]
		// deleted_at is terminal — never re-stat pruned transcripts on every
		// reconcile pass.
		if curClass == "deleted_at" {
			continue
		}
		var newClass string
		info, err := statFn(path)
		switch {
		case os.IsNotExist(err):
			newClass = "deleted_at"
		case err != nil:
			continue
		case info.Size() < c.offset:
			newClass = "truncated_at"
		case c.rewritten(info):
			newClass = "rewritten_at"
		default:
			continue // live; no tag change
		}
		if curClass == newClass {
			continue
		}
		candidates = append(candidates, tagUpdate{sessionID, newClass})
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	tagged := 0
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return tagged, err
		}
		if existing[c.sessionID] == c.class {
			continue
		}
		wrote, err := tagSourceStatus(s.writeDB, c.sessionID, c.class, now)
		if err != nil {
			return tagged, err
		}
		existing[c.sessionID] = c.class
		if wrote {
			tagged++
		}
	}
	return tagged, nil
}

// readNonLiveSourceStatusClasses loads session_id → status class for every
// session_meta row whose source_status is not "live" / empty. One indexed/table
// scan replaces tens of thousands of per-row SELECTs in ReconcileSourceState.
func (s *Store) readNonLiveSourceStatusClasses() map[string]string {
	rows, err := s.readDB.Query(
		`SELECT session_id, source_status FROM session_meta
		 WHERE source_status IS NOT NULL AND source_status != '' AND source_status != 'live'`)
	if err != nil {
		return map[string]string{}
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, st string
		if err := rows.Scan(&id, &st); err != nil {
			continue
		}
		if cls := sourceStatusClass(st); cls != "" {
			out[id] = cls
		}
	}
	return out
}

// statusWriter is the subset of *sql.DB and *sql.Tx that records a tag.
type statusWriter interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// tagSourceStatus writes a 🎯T68.6 source_status tag for class
// ("deleted_at", "truncated_at", or "rewritten_at"). An empty class or
// session does nothing. The same class is left as it is, timestamp
// included, so a later pass does not refresh it. The caller passes the
// open ingest transaction when the tag has to commit with the rows it
// describes: a fresh session_meta INSERT defaults source_status to live,
// so this runs after that upsert.
func tagSourceStatus(q statusWriter, sessionID, class string, now time.Time) (bool, error) {
	if sessionID == "" || class == "" {
		return false, nil
	}
	nowStr := now.UTC().Format(time.RFC3339)
	status := class + "=" + nowStr
	var current string
	err := q.QueryRow(
		`SELECT source_status FROM session_meta WHERE session_id = ?`, sessionID).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if sourceStatusClass(current) == class {
		return false, nil
	}
	if _, err := q.Exec(`
		INSERT INTO session_meta (session_id, source_status, source_state_at)
		VALUES (?, ?, ?)
		ON CONFLICT(session_id) DO UPDATE SET
			source_status = excluded.source_status,
			source_state_at = excluded.source_state_at
	`, sessionID, status, nowStr); err != nil {
		return false, err
	}
	return true, nil
}

// sourceStatusClass returns the status class — the portion before the
// "=" timestamp. "live" / "" stay as-is; "deleted_at=…" → "deleted_at";
// "truncated_at=…" → "truncated_at".
func sourceStatusClass(s string) string {
	if i := strings.Index(s, "="); i >= 0 {
		return s[:i]
	}
	return s
}
