// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

func TestRetiredQueryAPIsAbsent(t *testing.T) {
	for _, name := range []string{"WhoRan", "DefineTemplate", "EvaluateTemplate", "ListTemplates"} {
		if _, exists := reflect.TypeOf((*Store)(nil)).MethodByName(name); exists {
			t.Errorf("removed tool API %s remains exported", name)
		}
	}
}

// writeJSONL writes transcript entries as a JSONL file and returns the path.
func writeJSONL(t *testing.T, dir, project, sessionID string, entries []map[string]any) string {
	t.Helper()
	projDir := filepath.Join(dir, project)
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(projDir, sessionID+".jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// appendJSONL adds lines to an existing fixture transcript, simulating a
// live session growing between ingest passes.
func appendJSONL(t *testing.T, dir, project, sessionID string, entries []map[string]any) {
	t.Helper()
	path := filepath.Join(dir, project, sessionID+".jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
}

func msg(typ, text, ts string) map[string]any {
	return map[string]any{
		"type":      typ,
		"timestamp": ts,
		"message":   map[string]any{"content": text},
	}
}

func metaMsg(typ, text, ts, cwd, branch string) map[string]any {
	m := msg(typ, text, ts)
	if cwd != "" {
		m["cwd"] = cwd
	}
	if branch != "" {
		m["gitBranch"] = branch
	}
	return m
}

func noiseMsg(ts string) map[string]any {
	return msg("user", "Tool loaded.", ts)
}

// testRateCard prices the models the fixtures use. Pricing is a real
// dependency of usage accounting now (🎯T135): with no rate card nothing
// is priceable, which is correct behaviour but makes cost assertions
// vacuous. Rates match published values so the arithmetic is meaningful.
func testRateCard() map[string]ModelRate {
	sonnet := ModelRate{
		Input: 3e-6, Output: 15e-6, CacheRead: 0.3e-6,
		CacheWrite5m: 3.75e-6, CacheWrite1h: 6e-6, ContextThreshold: 200000,
	}
	opus := ModelRate{
		Input: 5e-6, Output: 25e-6, CacheRead: 0.5e-6,
		CacheWrite5m: 6.25e-6, CacheWrite1h: 10e-6, ContextThreshold: 200000,
	}
	m := map[string]ModelRate{}
	for _, n := range []string{
		"claude-opus-4-5", "claude-opus-4-6", "claude-opus-4-7", "claude-opus-4-8",
		"claude-opus-5",
	} {
		m[n] = opus
	}
	for _, n := range []string{
		"claude-sonnet-4-5", "claude-sonnet-4-6", "claude-sonnet-5",
		"claude-haiku-4-5", "claude-fable-5",
	} {
		m[n] = sonnet
	}
	return m
}

func newTestStore(t *testing.T, projectDir string) *Store {
	t.Helper()
	installTestRateCard(t, testRateCard())
	dbPath := filepath.Join(t.TempDir(), "test.db")
	s, err := New(dbPath, projectDir)
	if err != nil {
		t.Fatal(err)
	}
	// Startup writes (dictionary auto-train, the 🎯T152 entries
	// materialisation cursor, image backfills); settle all of it before
	// the test observes the database (🎯T154).
	s.AwaitStartup()
	s.credentialCheck = func() error { return nil }
	t.Cleanup(func() { s.Close() })
	return s
}

func TestWriteParsedFileDoesNotRegressOffset(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	path := filepath.Join(t.TempDir(), "sess.jsonl")

	writeParsed := func(off int64) {
		t.Helper()
		ws, err := s.newWriterState()
		if err != nil {
			t.Fatal(err)
		}
		if err := s.writeParsedFile(ws, parsedFile{path: path, sessionID: "sess", project: "proj", newOffset: off}); err != nil {
			_ = ws.tx.Rollback()
			t.Fatal(err)
		}
		if err := s.commitIngest(ws); err != nil {
			t.Fatal(err)
		}
	}

	writeParsed(200)
	writeParsed(100)

	var got int64
	if err := s.readDB.QueryRow("SELECT offset FROM ingest_state WHERE path = ?", path).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != 200 {
		t.Fatalf("ingest_state offset regressed to %d, want 200", got)
	}
	if got := s.offsets[path]; got != 200 {
		t.Fatalf("in-memory offset regressed to %d, want 200", got)
	}
}

func TestIngestAndSearch(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "myproject", "sess-abc123", []map[string]any{
		metaMsg("user", "How do I fix the authentication bug?", "2026-04-01T10:00:00Z",
			"/Users/dev/work/github.com/acme/webapp", "fix/auth-bug"),
		msg("assistant", "The authentication bug is in the login handler. You need to check the session token expiry.", "2026-04-01T10:00:05Z"),
		msg("user", "That fixed it, thanks!", "2026-04-01T10:01:00Z"),
		noiseMsg("2026-04-01T10:01:05Z"),
		msg("assistant", "Glad it worked. The root cause was an off-by-one in the expiry check.", "2026-04-01T10:01:10Z"),
	})

	writeJSONL(t, projectDir, "otherproject", "sess-def456", []map[string]any{
		metaMsg("user", "Let's refactor the database layer", "2026-04-02T09:00:00Z",
			"/Users/dev/work/github.com/acme/backend", "refactor/db-layer"),
		msg("assistant", "I'll start by extracting the query builder into its own package.", "2026-04-02T09:00:05Z"),
		msg("user", "Sounds good, go ahead", "2026-04-02T09:01:00Z"),
		msg("assistant", "Done. The database queries are now in pkg/querybuilder.", "2026-04-02T09:02:00Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Search for "authentication" should find the first session.
	results, err := s.Search("authentication", 10, "all", "", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected search results for 'authentication'")
	}
	if results[0].SessionID != "sess-abc123" {
		t.Errorf("expected session sess-abc123, got %s", results[0].SessionID)
	}

	// Search for "database" should find the second session.
	results, err = s.Search("database", 10, "all", "", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected search results for 'database'")
	}
	found := false
	for _, r := range results {
		if r.SessionID == "sess-def456" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected sess-def456 in search results for 'database'")
	}

	// "Tool loaded." is noise — should not appear in search.
	results, err = s.Search(`"Tool loaded"`, 10, "all", "", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Errorf("expected no results for noise search, got %d", len(results))
	}

	// Search with repo filter — bare name.
	results, err = s.Search("authentication", 10, "all", "webapp", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Error("expected results for repo filter 'webapp'")
	}

	// Search with repo filter — org/repo.
	results, err = s.Search("authentication", 10, "all", "acme/webapp", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Error("expected results for repo filter 'acme/webapp'")
	}

	// Search with repo filter — no match.
	results, err = s.Search("authentication", 10, "all", "nonexistent", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Errorf("expected no results for repo filter 'nonexistent', got %d", len(results))
	}

	// Search with context.
	results, err = s.Search("authentication", 10, "all", "", 1, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected results with context")
	}
	r := results[0]
	if r.MessageID == 0 {
		t.Error("expected non-zero message ID")
	}
	// The hit is "authentication bug" from the user. There should be
	// context after (the assistant response).
	if len(r.After) == 0 {
		t.Error("expected at least 1 context message after hit")
	}
}

func TestSearchReturnsAdjacentSubstantiveContextInOrder(t *testing.T) {
	root := t.TempDir()
	const marker = "uniquecontextsearchmarker"
	writeJSONL(t, root, "proj", "context-fixture", []map[string]any{
		msg("user", "earliest surrounding line", "2026-04-01T10:00:00Z"),
		msg("assistant", "closest previous line", "2026-04-01T10:00:01Z"),
		msg("user", marker, "2026-04-01T10:00:02Z"),
		noiseMsg("2026-04-01T10:00:03Z"),
		msg("assistant", "first following line", "2026-04-01T10:00:04Z"),
		msg("user", "last following line", "2026-04-01T10:00:05Z"),
	})
	s := newTestStore(t, root)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	hits, err := s.Search(marker, 10, "all", "", 2, 2, true)
	if err != nil || len(hits) != 1 {
		t.Fatalf("search hits = %v, err = %v, want one hit", hits, err)
	}
	hit := hits[0]
	if got := hit.Before; len(got) != 2 || got[0].Text != "earliest surrounding line" || got[1].Text != "closest previous line" {
		t.Errorf("before context = %v, want the two preceding lines in order", got)
	}
	if got := hit.After; len(got) != 2 || got[0].Text != "first following line" || got[1].Text != "last following line" {
		t.Errorf("after context = %v, want both following lines without the noise", got)
	}
}

func TestFuzzySearch(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "myproject", "sess-fuzzy1", []map[string]any{
		msg("user", "How does the QR transfer work?", "2026-04-01T10:00:00Z"),
		msg("assistant", "The QR transfer uses a token-based handoff.", "2026-04-01T10:00:05Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// "QR pairing protocol" — no message contains "pairing" or "protocol",
	// but with OR semantics, "QR" alone should match.
	results, err := s.Search("QR pairing protocol", 10, "all", "", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected fuzzy search to find partial matches via OR")
	}
	found := false
	for _, r := range results {
		if r.SessionID == "sess-fuzzy1" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected sess-fuzzy1 in fuzzy search results")
	}

	// Explicit AND should still require all terms — this should find nothing.
	results, err = s.Search("QR AND pairing AND protocol", 10, "all", "", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Errorf("expected no results for explicit AND with missing terms, got %d", len(results))
	}
}

func TestListSessions(t *testing.T) {
	projectDir := t.TempDir()

	// Create a session with enough messages to pass the default min_messages filter.
	entries := []map[string]any{
		metaMsg("user", "Working on the API endpoint", "2026-04-01T10:00:00Z",
			"/Users/dev/work/github.com/acme/webapp", "feature/api"),
	}
	for i := range 8 {
		ts := "2026-04-01T10:0" + string(rune('1'+i)) + ":00Z"
		if i%2 == 0 {
			entries = append(entries, msg("assistant", "Here is the implementation for step "+string(rune('1'+i)), ts))
		} else {
			entries = append(entries, msg("user", "Looks good, continue with next step "+string(rune('1'+i)), ts))
		}
	}
	writeJSONL(t, projectDir, "myproject", "sess-big", entries)

	// Create a small session (should be filtered by min_messages=6).
	writeJSONL(t, projectDir, "myproject", "sess-tiny", []map[string]any{
		msg("user", "hello", "2026-04-02T10:00:00Z"),
		msg("assistant", "hi there", "2026-04-02T10:00:05Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Default min_messages=6 should only return the big session.
	sessions, err := s.ListSessions("all", 6, 30, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session with >=6 messages, got %d", len(sessions))
	}
	if sessions[0].SessionID != "sess-big" {
		t.Errorf("expected sess-big, got %s", sessions[0].SessionID)
	}

	// min_messages=1 should return both.
	sessions, err = s.ListSessions("all", 1, 30, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Errorf("expected 2 sessions with min_messages=1, got %d", len(sessions))
	}

	// Filter by repo.
	sessions, err = s.ListSessions("all", 1, 30, "", "acme/webapp", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session for repo acme/webapp, got %d", len(sessions))
	}

	// Filter by work type.
	sessions, err = s.ListSessions("all", 1, 30, "", "", "feature")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session for work_type=feature, got %d", len(sessions))
	}
}

func TestReadSession(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "myproject", "sess-read-test", []map[string]any{
		msg("user", "first message", "2026-04-01T10:00:00Z"),
		msg("assistant", "second message", "2026-04-01T10:00:05Z"),
		noiseMsg("2026-04-01T10:00:06Z"),
		msg("user", "third message", "2026-04-01T10:00:10Z"),
		msg("assistant", "fourth message", "2026-04-01T10:00:15Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Read all messages (including noise).
	msgs, err := s.ReadSession("sess-read-test", "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 5 {
		t.Fatalf("expected 5 messages, got %d", len(msgs))
	}

	// Noise message should be flagged.
	if !msgs[2].IsNoise {
		t.Error("expected message 3 to be noise")
	}
	if msgs[0].IsNoise {
		t.Error("expected message 1 to not be noise")
	}

	// Filter by role.
	msgs, err = s.ReadSession("sess-read-test", "user", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 3 { // 2 real user + 1 noise user
		t.Errorf("expected 3 user messages, got %d", len(msgs))
	}

	// Pagination: offset=1, limit=2.
	msgs, err = s.ReadSession("sess-read-test", "", 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages with offset=1 limit=2, got %d", len(msgs))
	}
	if msgs[0].Text != "second message" {
		t.Errorf("expected 'second message', got %q", msgs[0].Text)
	}

	// Prefix resolution.
	msgs, err = s.ReadSession("sess-read", "", 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 1 {
		t.Fatalf("expected prefix resolution to work, got %d messages", len(msgs))
	}
}

func TestStats(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "myproject", "sess-stats", []map[string]any{
		msg("user", "a real message", "2026-04-01T10:00:00Z"),
		msg("assistant", "a real response", "2026-04-01T10:00:05Z"),
		noiseMsg("2026-04-01T10:00:06Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	stats, err := s.Stats()
	if err != nil {
		t.Fatal(err)
	}
	if stats.TotalSessions != 1 {
		t.Errorf("expected 1 session, got %d", stats.TotalSessions)
	}
	if stats.TotalMessages != 3 {
		t.Errorf("expected 3 total messages, got %d", stats.TotalMessages)
	}
	if len(stats.ByType) != 1 {
		t.Fatalf("expected 1 session type, got %d", len(stats.ByType))
	}
	if stats.ByType[0].SubstantiveMsgs != 2 {
		t.Errorf("expected 2 substantive messages, got %d", stats.ByType[0].SubstantiveMsgs)
	}
	if stats.ByType[0].NoiseMsgs != 1 {
		t.Errorf("expected 1 noise message, got %d", stats.ByType[0].NoiseMsgs)
	}
}

func TestQuery(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "myproject", "sess-query", []map[string]any{
		msg("user", "test query message", "2026-04-01T10:00:00Z"),
		msg("assistant", "test query response", "2026-04-01T10:00:05Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	rows, err := s.Query("SELECT COUNT(*) AS cnt FROM messages_v WHERE session_id = 'sess-query'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	cnt, ok := rows[0]["cnt"].(int64)
	if !ok || cnt != 2 {
		t.Errorf("expected count=2, got %v", rows[0]["cnt"])
	}

	// Write queries must be rejected by the SQLite query_only layer,
	// not by Go-side string-prefix sniffing.
	for _, q := range []string{
		"DELETE FROM messages",
		"DROP TABLE messages",
		"INSERT INTO messages (session_id, project, role, text) VALUES ('x','y','user','z')",
		"UPDATE messages SET text = 'x'",
		// 🎯T103: the guard must not be defeatable by turning
		// PRAGMA query_only back off within the same submission.
		"PRAGMA query_only=0; DELETE FROM messages",
		"PRAGMA query_only=0; DROP TABLE messages",
	} {
		if _, err := s.Query(q); err == nil {
			t.Errorf("expected error for write query %q", q)
		}
	}

	// Writes through Query must not have actually mutated state.
	rows, err = s.Query("SELECT COUNT(*) AS cnt FROM messages_v WHERE session_id = 'sess-query'")
	if err != nil {
		t.Fatal(err)
	}
	if cnt, _ := rows[0]["cnt"].(int64); cnt != 2 {
		t.Errorf("expected count still 2 after blocked writes, got %v", rows[0]["cnt"])
	}

	// WITH (CTE) queries should work.
	rows, err = s.Query("WITH s AS (SELECT COUNT(*) AS c FROM messages_v) SELECT c FROM s")
	if err != nil {
		t.Fatalf("expected WITH query to work, got %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row from CTE, got %d", len(rows))
	}

	// After a Query, subsequent writes via the normal store path
	// must still work — query_only must not leak into the shared pool.
	if _, err := s.writeDB.Exec("CREATE TEMP TABLE _t (x INT)"); err != nil {
		t.Errorf("query_only leaked into shared connection: %v", err)
	}
}

// TestQueryRejectsAttach verifies the read-only query surface cannot
// ATTACH a database — neither to read an arbitrary local SQLite file
// (info disclosure) nor to create a file at a chosen path (🎯T106).
func TestSessionReadHonoursExplicitAssistantRole(t *testing.T) {
	root := t.TempDir()
	const session = "role-filter-fixture"
	const assistant = "assistant fixture response"
	writeJSONL(t, root, "proj", session, []map[string]any{
		msg("user", "user fixture prompt", "2026-04-01T10:00:00Z"),
		msg("assistant", assistant, "2026-04-01T10:00:01Z"),
	})
	s := newTestStore(t, root)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	rows, err := s.ReadSession(session, "assistant", 0, 10)
	if err != nil || len(rows) != 1 || rows[0].Text != assistant {
		t.Fatalf("assistant page = %v, err = %v, want only the assistant response", rows, err)
	}
}

func TestSessionWindowStartsAfterCursorAndSkipsNoise(t *testing.T) {
	root := t.TempDir()
	const session = "session-cursor-fixture"
	writeJSONL(t, root, "proj", session, []map[string]any{
		msg("user", "the last message of the prior window", "2026-04-01T10:00:00Z"),
		noiseMsg("2026-04-01T10:00:01Z"),
		msg("assistant", "the first message of the next window", "2026-04-01T10:00:02Z"),
	})
	s := newTestStore(t, root)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	prior, err := s.ReadSession(session, "", 0, 1)
	if err != nil || len(prior) != 1 {
		t.Fatalf("prior page = %v, err = %v, want one message", prior, err)
	}
	next, err := s.ReadSessionAfter(session, int64(prior[0].ID), 1)
	if err != nil || len(next) != 1 || next[0].Text != "the first message of the next window" {
		t.Fatalf("next page = %v, err = %v, want exactly the next non-noise message", next, err)
	}
}

func TestReadSessionRejectsAmbiguousIDPrefix(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	for _, id := range []string{"ambiguous-fixture-first", "ambiguous-fixture-second"} {
		seedSession(t, s, id, "owner/project", "project", "/work/project", "claude", "2026-04-01T10:00:00Z", 2)
	}
	rows, err := s.ReadSession("ambiguous-fixture-", "", 0, 10)
	if len(rows) != 0 || err == nil || !strings.Contains(err.Error(), "ambiguous session prefix") {
		t.Fatalf("read returned %v, err = %v, want an ambiguous prefix error", rows, err)
	}
}

func TestAdHocQueryCapsResultsAtOneHundred(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	rows, err := s.Query(`WITH RECURSIVE numbers(n) AS (
		VALUES (1) UNION ALL SELECT n + 1 FROM numbers WHERE n < 150
	) SELECT n FROM numbers ORDER BY n`)
	// 150 source rows must not look like a complete result (🎯T157).
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Fatalf("query error = %v, want a truncation marker; got %d rows", err, len(rows))
	}
	if len(rows) != 100 || rows[99]["n"] != int64(100) {
		t.Fatalf("query returned %d rows, want the first 100", len(rows))
	}
}

func TestExtractMetaFromFileReadsPastScannerCap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	// Bigger than bufio.Scanner's 1 MiB token cap, which T104 removed
	// from ingest and extractMetaFromFile still had (🎯T148.9).
	pad := strings.Repeat("y", 1<<20)
	line := `{"type":"user","cwd":"/work/github.com/acme/widget","gitBranch":"feature","message":{"content":"please remember ` + pad + ` the topic"}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	cwd, branch, topic := extractMetaFromFile(path)
	if cwd != "/work/github.com/acme/widget" || branch != "feature" || !strings.Contains(topic, "please remember") {
		t.Fatalf("oversized line was dropped: cwd=%q branch=%q topic=%q", cwd, branch, topic)
	}
}

func TestAdHocQueryUnderCapIsNotTruncated(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	for _, n := range []int{3, 100} {
		q := fmt.Sprintf(`WITH RECURSIVE numbers(n) AS (
			VALUES (1) UNION ALL SELECT n + 1 FROM numbers WHERE n < %d
		) SELECT n FROM numbers ORDER BY n`, n)
		rows, err := s.Query(q)
		if err != nil || len(rows) != n {
			t.Fatalf("n=%d: %d rows, err %v; a result at or under the cap must be unmarked", n, len(rows), err)
		}
	}
}

func TestMetadataBackfillReadsPastScannerCap(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	s.AwaitStartup()
	projects := t.TempDir()
	project := filepath.Join(projects, "fixture")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","cwd":"/work/github.com/acme/widget","gitBranch":"feature","padding":"` + strings.Repeat("x", 1<<20) + `","message":{"content":"backfilled metadata topic"}}`
	if err := os.WriteFile(filepath.Join(project, "large-meta.jsonl"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.writeDB.Exec(`INSERT INTO messages (session_id, project, role, text, timestamp, type)
		VALUES ('large-meta', 'fixture', 'user', 'backfilled metadata topic', '2026-01-01T00:00:00Z', 'text')`); err != nil {
		t.Fatal(err)
	}
	backfillSessionMeta(s.writeDB, projects)
	var cwd, repo, topic string
	if err := s.readDB.QueryRow(`SELECT cwd, repo, topic FROM session_meta WHERE session_id = 'large-meta'`).Scan(&cwd, &repo, &topic); err != nil {
		t.Fatal(err)
	}
	if cwd != "/work/github.com/acme/widget" || repo != "acme/widget" || topic != "backfilled metadata topic" {
		t.Fatalf("metadata backfill lost the oversized record: cwd=%q repo=%q topic=%q", cwd, repo, topic)
	}
}

func TestAdHocQueryPassesBoundParameters(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	const value = "bound fixture value"
	rows, err := s.Query(`SELECT ? AS label`, value)
	if err != nil || len(rows) != 1 || rows[0]["label"] != value {
		t.Fatalf("query rows = %v, err = %v, want the bound parameter", rows, err)
	}
}

func TestAdHocQueryDropsPartialResultsOnIterationError(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	rows, err := s.Query(`SELECT 'first valid row' AS label UNION ALL SELECT json('invalid fixture')`)
	if err == nil || !strings.Contains(err.Error(), "malformed JSON") {
		t.Fatalf("query error = %v, want the SQLite iteration error", err)
	}
	if rows != nil {
		t.Fatalf("failed query returned partial rows: %v", rows)
	}
}

func TestQueryRejectsAttach(t *testing.T) {
	projectDir := t.TempDir()
	writeJSONL(t, projectDir, "myproject", "sess-attach", []map[string]any{
		msg("user", "hello", "2026-04-01T10:00:00Z"),
		msg("assistant", "hi there", "2026-04-01T10:00:05Z"),
	})
	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// A victim database holding a secret, distinct from mnemo's own DB.
	victim := filepath.Join(t.TempDir(), "victim.db")
	vdb, err := sql.Open(writerDriverName, victim)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vdb.Exec("CREATE TABLE secret(v TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := vdb.Exec("INSERT INTO secret VALUES ('TOPSECRET')"); err != nil {
		t.Fatal(err)
	}
	vdb.Close()

	// ATTACH-for-read must be denied, and nothing must leak even if a
	// follow-up query tries to read the alias.
	if _, err := s.Query("ATTACH DATABASE '" + victim + "' AS v"); err == nil {
		t.Error("expected ATTACH to be rejected")
	}
	if rows, err := s.Query("SELECT v FROM v.secret"); err == nil && len(rows) > 0 {
		t.Errorf("read an arbitrary attached DB through the read-only surface: %v", rows)
	}

	// ATTACH against a nonexistent path must be denied and must not
	// create a file.
	newPath := filepath.Join(t.TempDir(), "created.db")
	if _, err := s.Query("ATTACH DATABASE '" + newPath + "' AS c"); err == nil {
		t.Error("expected ATTACH (create) to be rejected")
	}
	if _, err := os.Stat(newPath); !os.IsNotExist(err) {
		t.Errorf("ATTACH created a file at %s (stat err=%v)", newPath, err)
	}
}

func TestSessionMetadata(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "myproject", "sess-meta", []map[string]any{
		metaMsg("user", "Implementing the new caching layer for the API",
			"2026-04-01T10:00:00Z",
			"/Users/dev/work/github.com/acme/service", "feature/caching"),
		msg("assistant", "Starting with the cache invalidation strategy.", "2026-04-01T10:00:05Z"),
		msg("user", "Good approach, proceed", "2026-04-01T10:01:00Z"),
		msg("assistant", "Cache layer is implemented.", "2026-04-01T10:02:00Z"),
		msg("user", "Let's add some tests", "2026-04-01T10:03:00Z"),
		msg("assistant", "Tests added and passing.", "2026-04-01T10:04:00Z"),
		msg("user", "Ship it", "2026-04-01T10:05:00Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	sessions, err := s.ListSessions("all", 1, 10, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(sessions))
	}

	si := sessions[0]
	if si.Repo != "acme/service" {
		t.Errorf("expected repo acme/service, got %q", si.Repo)
	}
	if si.WorkType != "feature" {
		t.Errorf("expected work_type feature, got %q", si.WorkType)
	}
	if si.Topic != "Implementing the new caching layer for the API" {
		t.Errorf("unexpected topic: %q", si.Topic)
	}
}

func TestSessionTypeFiltering(t *testing.T) {
	projectDir := t.TempDir()

	// Interactive session (project name doesn't match subagent/worktree/ephemeral patterns).
	writeJSONL(t, projectDir, "myproject", "sess-interactive", []map[string]any{
		msg("user", "interactive message one", "2026-04-01T10:00:00Z"),
		msg("assistant", "interactive response one", "2026-04-01T10:00:05Z"),
	})

	// Subagent session (project = "subagents").
	writeJSONL(t, projectDir, "subagents", "sess-sub", []map[string]any{
		msg("user", "subagent task message", "2026-04-01T11:00:00Z"),
		msg("assistant", "subagent task response", "2026-04-01T11:00:05Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Default (interactive) should only return the interactive session.
	sessions, err := s.ListSessions("interactive", 1, 30, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected 1 interactive session, got %d", len(sessions))
	}
	if sessions[0].SessionID != "sess-interactive" {
		t.Errorf("expected sess-interactive, got %s", sessions[0].SessionID)
	}

	// "all" should return both.
	sessions, err = s.ListSessions("all", 1, 30, "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Errorf("expected 2 sessions with type=all, got %d", len(sessions))
	}

	// Search defaults to interactive.
	results, err := s.Search("subagent", 10, "", "", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Errorf("expected no results for subagent search in interactive mode, got %d", len(results))
	}

	// Search with "all" should find it.
	results, err = s.Search("subagent", 10, "all", "", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Error("expected results for subagent search with type=all")
	}
}

func TestIncrementalIngest(t *testing.T) {
	projectDir := t.TempDir()

	// Write initial file with 2 messages.
	path := writeJSONL(t, projectDir, "myproject", "sess-incr", []map[string]any{
		msg("user", "first message", "2026-04-01T10:00:00Z"),
		msg("assistant", "first response", "2026-04-01T10:00:05Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	msgs, err := s.ReadSession("sess-incr", "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 2 {
		t.Fatalf("expected 2 messages after first ingest, got %d", len(msgs))
	}

	// Append more messages to the same file.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	enc.Encode(msg("user", "second question", "2026-04-01T10:01:00Z"))
	enc.Encode(msg("assistant", "second answer", "2026-04-01T10:01:05Z"))
	f.Close()

	// Re-ingest — should only pick up new messages.
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	msgs, err = s.ReadSession("sess-incr", "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("expected 4 messages after incremental ingest, got %d", len(msgs))
	}
}

func TestToolUseIngest(t *testing.T) {
	projectDir := t.TempDir()

	// Build a transcript with tool_use and tool_result content blocks.
	writeJSONL(t, projectDir, "myproject", "sess-tools", []map[string]any{
		{
			"type":      "user",
			"timestamp": "2026-04-01T10:00:00Z",
			"message": map[string]any{
				"role":    "user",
				"content": "Edit the store.go file",
			},
		},
		{
			"type":      "assistant",
			"timestamp": "2026-04-01T10:00:05Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type":     "thinking",
						"thinking": "I need to edit store.go to fix the bug.",
					},
					map[string]any{
						"type": "tool_use",
						"id":   "toolu_abc123",
						"name": "Edit",
						"input": map[string]any{
							"file_path":  "/Users/dev/store.go",
							"old_string": "foo",
							"new_string": "bar",
						},
					},
				},
			},
		},
		{
			"type":      "user",
			"timestamp": "2026-04-01T10:00:10Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_abc123",
						"content":     "File edited successfully.",
						"is_error":    false,
					},
				},
			},
		},
		{
			"type":      "assistant",
			"timestamp": "2026-04-01T10:00:15Z",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type": "tool_use",
						"id":   "toolu_def456",
						"name": "Bash",
						"input": map[string]any{
							"command":     "go test ./...",
							"description": "Run tests",
						},
					},
				},
			},
		},
		{
			"type":      "user",
			"timestamp": "2026-04-01T10:00:20Z",
			"message": map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "toolu_def456",
						"content":     "FAIL: tests failed",
						"is_error":    true,
					},
				},
			},
		},
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Query for Edit tool uses via the computed file_path column.
	rows, err := s.Query("SELECT tool_name, tool_file_path FROM messages_v WHERE tool_name = 'Edit'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 Edit tool_use, got %d", len(rows))
	}
	if rows[0]["tool_file_path"] != "/Users/dev/store.go" {
		t.Errorf("expected file_path '/Users/dev/store.go', got %v", rows[0]["tool_file_path"])
	}

	// Query for Bash commands via the computed command column.
	rows, err = s.Query("SELECT tool_command FROM messages_v WHERE tool_name = 'Bash'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 Bash tool_use, got %d", len(rows))
	}
	if rows[0]["tool_command"] != "go test ./..." {
		t.Errorf("expected command 'go test ./...', got %v", rows[0]["tool_command"])
	}

	// Query for failed tool results.
	rows, err = s.Query("SELECT text, is_error FROM messages_v WHERE content_type = 'tool_result' AND is_error = 1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 failed tool_result, got %d", len(rows))
	}

	// Query for thinking blocks.
	rows, err = s.Query("SELECT text FROM messages_v WHERE content_type = 'thinking'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 thinking block, got %d", len(rows))
	}
	if rows[0]["text"] != "I need to edit store.go to fix the bug." {
		t.Errorf("unexpected thinking text: %v", rows[0]["text"])
	}

	// Join tool_use to tool_result via tool_use_id.
	rows, err = s.Query(`
		SELECT tu.tool_name, tr.text AS result, tr.is_error
		FROM messages_v tu
		JOIN messages_v tr ON tr.tool_use_id = tu.tool_use_id AND tr.content_type = 'tool_result'
		WHERE tu.content_type = 'tool_use'
		ORDER BY tu.id
	`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 tool_use/result pairs, got %d", len(rows))
	}
}

func TestSnapshotFiles(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "myproject", "sess-snap", []map[string]any{
		msg("user", "working on files", "2026-04-01T10:00:00Z"),
		{
			"type": "file-history-snapshot",
			"snapshot": map[string]any{
				"messageId": "msg-123",
				"trackedFileBackups": map[string]any{
					"internal/store/store.go": map[string]any{
						"backupFileName": "abc123@v1",
						"version":        1,
						"backupTime":     "2026-04-01T10:00:05Z",
					},
					"main.go": map[string]any{
						"backupFileName": "def456@v1",
						"version":        1,
						"backupTime":     "2026-04-01T10:00:06Z",
					},
				},
				"timestamp": "2026-04-01T10:00:05Z",
			},
			"isSnapshotUpdate": false,
		},
		// Empty snapshot (no tracked files).
		{
			"type": "file-history-snapshot",
			"snapshot": map[string]any{
				"messageId":          "msg-456",
				"trackedFileBackups": map[string]any{},
				"timestamp":          "2026-04-01T10:01:00Z",
			},
		},
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Two files should be extracted from the first snapshot.
	rows, err := s.Query("SELECT COUNT(*) AS cnt FROM snapshot_files")
	if err != nil {
		t.Fatal(err)
	}
	if cnt, ok := rows[0]["cnt"].(int64); !ok || cnt != 2 {
		t.Fatalf("expected 2 snapshot_files, got %v", rows[0]["cnt"])
	}

	// Check file paths.
	rows, err = s.Query("SELECT file_path, backup_time FROM snapshot_files ORDER BY file_path")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows, got %d", len(rows))
	}
	if rows[0]["file_path"] != "internal/store/store.go" {
		t.Errorf("expected internal/store/store.go, got %v", rows[0]["file_path"])
	}
	if rows[1]["file_path"] != "main.go" {
		t.Errorf("expected main.go, got %v", rows[1]["file_path"])
	}
	if rows[0]["backup_time"] != "2026-04-01T10:00:05Z" {
		t.Errorf("expected backup_time, got %v", rows[0]["backup_time"])
	}

	// FTS search for store.go.
	rows, err = s.Query("SELECT file_path FROM snapshot_files WHERE id IN (SELECT rowid FROM snapshot_files_fts WHERE snapshot_files_fts MATCH 'store')")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 FTS match, got %d", len(rows))
	}
	if rows[0]["file_path"] != "internal/store/store.go" {
		t.Errorf("expected store.go from FTS, got %v", rows[0]["file_path"])
	}

	// Join with session_meta.
	rows, err = s.Query(`
		SELECT sf.file_path, sf.session_id
		FROM snapshot_files sf
		WHERE sf.file_path LIKE '%main.go'
	`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row for main.go, got %d", len(rows))
	}
	if rows[0]["session_id"] != "sess-snap" {
		t.Errorf("expected session sess-snap, got %v", rows[0]["session_id"])
	}
}

func TestEntriesTable(t *testing.T) {
	projectDir := t.TempDir()

	// Build a transcript with multiple entry types: user, assistant (with model/usage),
	// progress, and system.
	writeJSONL(t, projectDir, "myproject", "sess-entries", []map[string]any{
		// System entry (gitStatus).
		{
			"type":      "system",
			"timestamp": "2026-04-01T10:00:00Z",
			"cwd":       "/Users/dev/work/github.com/acme/webapp",
			"gitBranch": "feature/entries",
			"version":   "2.1.81",
			"message":   map[string]any{"content": "system init"},
		},
		// User message.
		{
			"type":      "user",
			"timestamp": "2026-04-01T10:00:01Z",
			"cwd":       "/Users/dev/work/github.com/acme/webapp",
			"gitBranch": "feature/entries",
			"version":   "2.1.81",
			"message":   map[string]any{"content": "Build the new feature"},
		},
		// Assistant with model and usage.
		{
			"type":      "assistant",
			"timestamp": "2026-04-01T10:00:05Z",
			"cwd":       "/Users/dev/work/github.com/acme/webapp",
			"gitBranch": "feature/entries",
			"version":   "2.1.81",
			"slug":      "myproject-sess-entries",
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{
						"type": "text",
						"text": "I'll build the feature now.",
					},
				},
				"model":       "claude-opus-4-6",
				"stop_reason": "end_turn",
				"usage": map[string]any{
					"input_tokens":                50000,
					"output_tokens":               500,
					"cache_read_input_tokens":     45000,
					"cache_creation_input_tokens": 1000,
				},
			},
		},
		// Progress event (bash).
		{
			"type":            "progress",
			"timestamp":       "2026-04-01T10:00:10Z",
			"parentToolUseID": "toolu_abc123",
			"agentId":         "agent-xyz",
			"data": map[string]any{
				"type":    "bash_progress",
				"command": "make build",
				"output":  "Building...",
			},
		},
		// Progress event (hook).
		{
			"type":            "progress",
			"timestamp":       "2026-04-01T10:00:15Z",
			"parentToolUseID": "toolu_abc123",
			"data": map[string]any{
				"type":      "hook_progress",
				"hookEvent": "PostToolUse",
				"command":   "python3 hook.py",
			},
		},
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// All 5 JSONL lines should be in entries.
	rows, err := s.Query("SELECT COUNT(*) AS cnt FROM entries_v")
	if err != nil {
		t.Fatal(err)
	}
	if cnt, ok := rows[0]["cnt"].(int64); !ok || cnt != 5 {
		t.Fatalf("expected 5 entries, got %v", rows[0]["cnt"])
	}

	// Verify entry types.
	rows, err = s.Query("SELECT type, COUNT(*) AS cnt FROM entries_v GROUP BY type ORDER BY type")
	if err != nil {
		t.Fatal(err)
	}
	typeCounts := map[string]int64{}
	for _, r := range rows {
		typeCounts[r["type"].(string)] = r["cnt"].(int64)
	}
	if typeCounts["assistant"] != 1 {
		t.Errorf("expected 1 assistant entry, got %d", typeCounts["assistant"])
	}
	if typeCounts["progress"] != 2 {
		t.Errorf("expected 2 progress entries, got %d", typeCounts["progress"])
	}
	if typeCounts["system"] != 1 {
		t.Errorf("expected 1 system entry, got %d", typeCounts["system"])
	}

	// Verify the hot entry fields on the assistant entry. Read through
	// entries_v (🎯T152): the base table's generated columns are NULL once
	// a row is compressed, and this is the agent-facing SQL path.
	rows, err = s.Query("SELECT model, stop_reason, input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, version, slug FROM entries_v WHERE type = 'assistant'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 assistant entry, got %d", len(rows))
	}
	r := rows[0]
	if r["model"] != "claude-opus-4-6" {
		t.Errorf("expected model claude-opus-4-6, got %v", r["model"])
	}
	if r["stop_reason"] != "end_turn" {
		t.Errorf("expected stop_reason end_turn, got %v", r["stop_reason"])
	}
	if r["input_tokens"] != int64(50000) {
		t.Errorf("expected input_tokens 50000, got %v", r["input_tokens"])
	}
	if r["output_tokens"] != int64(500) {
		t.Errorf("expected output_tokens 500, got %v", r["output_tokens"])
	}
	if r["cache_read_tokens"] != int64(45000) {
		t.Errorf("expected cache_read_tokens 45000, got %v", r["cache_read_tokens"])
	}
	if r["cache_creation_tokens"] != int64(1000) {
		t.Errorf("expected cache_creation_tokens 1000, got %v", r["cache_creation_tokens"])
	}
	if r["version"] != "2.1.81" {
		t.Errorf("expected version 2.1.81, got %v", r["version"])
	}
	if r["slug"] != "myproject-sess-entries" {
		t.Errorf("expected slug myproject-sess-entries, got %v", r["slug"])
	}

	// Verify progress event virtual columns.
	rows, err = s.Query("SELECT data_type, agent_id, parent_tool_use_id FROM entries_v WHERE type = 'progress' AND data_type = 'bash_progress'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 bash_progress entry, got %d", len(rows))
	}
	if rows[0]["agent_id"] != "agent-xyz" {
		t.Errorf("expected agent_id agent-xyz, got %v", rows[0]["agent_id"])
	}
	if rows[0]["parent_tool_use_id"] != "toolu_abc123" {
		t.Errorf("expected parent_tool_use_id toolu_abc123, got %v", rows[0]["parent_tool_use_id"])
	}

	// Verify hook progress.
	rows, err = s.Query("SELECT data_type, data_hook_event, data_command FROM entries_v WHERE data_type = 'hook_progress'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 hook_progress entry, got %d", len(rows))
	}
	if rows[0]["data_hook_event"] != "PostToolUse" {
		t.Errorf("expected hookEvent PostToolUse, got %v", rows[0]["data_hook_event"])
	}
	if rows[0]["data_command"] != "python3 hook.py" {
		t.Errorf("expected command 'python3 hook.py', got %v", rows[0]["data_command"])
	}

	// Only user/assistant should produce messages (2 entries → content blocks).
	rows, err = s.Query("SELECT COUNT(*) AS cnt FROM messages_v")
	if err != nil {
		t.Fatal(err)
	}
	if cnt, ok := rows[0]["cnt"].(int64); !ok || cnt != 2 {
		t.Fatalf("expected 2 messages (user+assistant), got %v", rows[0]["cnt"])
	}

	// Messages should be linked to entries via entry_id.
	rows, err = s.Query(`
		SELECT m.text, e.model, e.version
		FROM messages_v m
		JOIN entries_v e ON e.id = m.entry_id
		WHERE m.role = 'assistant'
	`)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 joined row, got %d", len(rows))
	}
	if rows[0]["model"] != "claude-opus-4-6" {
		t.Errorf("expected model from join, got %v", rows[0]["model"])
	}

	// Verify raw JSON access via json_extract.
	rows, err = s.Query("SELECT json_extract(raw, '$.data.output') AS output FROM entries_v WHERE data_type = 'bash_progress'")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row for raw json_extract, got %d", len(rows))
	}
	if rows[0]["output"] != "Building..." {
		t.Errorf("expected raw output 'Building...', got %v", rows[0]["output"])
	}
}

func TestMemoryIngest(t *testing.T) {
	projectDir := t.TempDir()

	// Create a memory directory structure mimicking ~/.claude/projects/<project>/memory/
	memDir := filepath.Join(projectDir, "myproject", "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Write a memory file with frontmatter.
	memContent := `---
name: QR transfer protocol
description: Design decisions for QR-based session transfer in HMS
type: project
---

The QR transfer uses a token-based handoff. The phone scans the QR code
which contains a transfer token. The server validates the token and
creates a new session for the mobile device.
`
	if err := os.WriteFile(filepath.Join(memDir, "qr_transfer.md"), []byte(memContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write a MEMORY.md index file.
	indexContent := "- [QR transfer](qr_transfer.md) — QR-based session transfer design\n"
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(indexContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Also need a JSONL file so the store has a valid project.
	writeJSONL(t, projectDir, "myproject", "sess-mem1", []map[string]any{
		msg("user", "hello", "2026-04-01T10:00:00Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if err := s.IngestMemories(); err != nil {
		t.Fatal(err)
	}

	// Search for "QR transfer" should find the memory.
	results, err := s.SearchMemories("QR transfer", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected memory search results for 'QR transfer'")
	}
	for i, r := range results {
		t.Logf("result[%d]: name=%q type=%q project=%q path=%q content=%.60q", i, r.Name, r.MemoryType, r.Project, r.FilePath, r.Content)
	}
	// Find the actual qr_transfer.md result (MEMORY.md index may also match).
	found := false
	for _, r := range results {
		if r.Name == "QR transfer protocol" {
			found = true
			if r.MemoryType != "project" {
				t.Errorf("expected type 'project', got %q", r.MemoryType)
			}
			break
		}
	}
	if !found {
		t.Error("expected to find memory 'QR transfer protocol'")
	}

	// Search for "pairing" — not in the memory, but "transfer" is.
	// With OR semantics, "pairing transfer" should still find it via "transfer".
	results, err = s.SearchMemories("pairing transfer", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected fuzzy memory search to find partial match")
	}

	// Filter by type.
	results, err = s.SearchMemories("", "project", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected results for type filter 'project'")
	}

	// Filter by type — no match.
	results, err = s.SearchMemories("", "reference", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 0 {
		t.Errorf("expected no results for type 'reference', got %d", len(results))
	}

	// Update the memory file and re-ingest.
	updatedContent := `---
name: QR transfer protocol (revised)
description: Updated design for QR-based session transfer
type: project
---

The revised protocol uses ECDH key exchange after QR scan.
`
	if err := os.WriteFile(filepath.Join(memDir, "qr_transfer.md"), []byte(updatedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.IngestMemories(); err != nil {
		t.Fatal(err)
	}

	results, err = s.SearchMemories("ECDH", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected results for updated content 'ECDH'")
	}
	if results[0].Name != "QR transfer protocol (revised)" {
		t.Errorf("expected updated name, got %q", results[0].Name)
	}
}

func TestGetMemory(t *testing.T) {
	projectDir := t.TempDir()

	memDir := filepath.Join(projectDir, "myproject", "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Memory file with frontmatter.
	topicContent := `---
name: QR transfer protocol
description: Design decisions for QR-based session transfer
type: project
---

The QR transfer uses a token-based handoff.
`
	if err := os.WriteFile(filepath.Join(memDir, "qr_transfer.md"), []byte(topicContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// MEMORY.md index file (no frontmatter, plain markdown).
	indexContent := "- [QR transfer](qr_transfer.md) — QR-based session transfer design\n"
	if err := os.WriteFile(filepath.Join(memDir, "MEMORY.md"), []byte(indexContent), 0o644); err != nil {
		t.Fatal(err)
	}

	writeJSONL(t, projectDir, "myproject", "sess-get-mem", []map[string]any{
		msg("user", "hello", "2026-04-01T10:00:00Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if err := s.IngestMemories(); err != nil {
		t.Fatal(err)
	}

	// Retrieve by frontmatter name substring.
	m, err := s.GetMemory("myproject", "QR transfer")
	if err != nil {
		t.Fatal(err)
	}
	if m == nil {
		t.Fatal("expected memory, got nil")
	}
	if m.Name != "QR transfer protocol" {
		t.Errorf("expected name %q, got %q", "QR transfer protocol", m.Name)
	}
	if m.MemoryType != "project" {
		t.Errorf("expected type %q, got %q", "project", m.MemoryType)
	}
	if !strings.Contains(m.Content, "token-based handoff") {
		t.Errorf("expected content to contain 'token-based handoff', got %q", m.Content)
	}

	// Retrieve by file stem (case-insensitive).
	m2, err := s.GetMemory("myproject", "qr_transfer")
	if err != nil {
		t.Fatal(err)
	}
	if m2 == nil {
		t.Fatal("expected memory via file stem lookup, got nil")
	}
	if m2.Name != "QR transfer protocol" {
		t.Errorf("expected name via stem %q, got %q", "QR transfer protocol", m2.Name)
	}

	// Retrieve MEMORY.md by file stem.
	mIdx, err := s.GetMemory("myproject", "MEMORY")
	if err != nil {
		t.Fatal(err)
	}
	if mIdx == nil {
		t.Fatal("expected MEMORY.md to be retrievable by stem, got nil")
	}

	// Not found — wrong name.
	mMissing, err := s.GetMemory("myproject", "nonexistent_memory_xyz")
	if err != nil {
		t.Fatal(err)
	}
	if mMissing != nil {
		t.Errorf("expected nil for unknown memory, got %+v", mMissing)
	}

	// Not found — wrong project.
	mWrongProj, err := s.GetMemory("no-such-project", "QR transfer")
	if err != nil {
		t.Fatal(err)
	}
	if mWrongProj != nil {
		t.Errorf("expected nil for unknown project, got %+v", mWrongProj)
	}

	// Error — empty project.
	_, errEmpty := s.GetMemory("", "QR transfer")
	if errEmpty == nil {
		t.Error("expected error for empty project, got nil")
	}

	// Error — empty name.
	_, errEmptyName := s.GetMemory("myproject", "")
	if errEmptyName == nil {
		t.Error("expected error for empty name, got nil")
	}
}

func TestRelaxQuery(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		// Single word — unchanged.
		{"hello", "hello"},
		// Multiple words — OR-joined.
		{"QR code pairing", "QR OR code OR pairing"},
		// Explicit OR — unchanged.
		{"QR OR pairing", "QR OR pairing"},
		// Explicit AND — unchanged.
		{"QR AND pairing", "QR AND pairing"},
		// Explicit NOT — unchanged.
		{"QR NOT test", "QR NOT test"},
		// Quoted phrase — becomes a prefix phrase so the last word also
		// matches its plural (🎯T191).
		{`"QR transfer"`, `"QR transfer"*`},
		// Already starred — unchanged.
		{`"QR transfer"*`, `"QR transfer"*`},
		// Last word too short to prefix — unchanged.
		{`"QR db"`, `"QR db"`},
		// Phrase alongside an operator — only the phrase changes.
		{`"QR transfer" AND test`, `"QR transfer"* AND test`},
		{`NOT "QR transfer"`, `NOT "QR transfer"*`},
		// Two phrases — both.
		{`"QR transfer" OR "pairing code"`, `"QR transfer"* OR "pairing code"*`},
		// Column filter — exact value, unchanged.
		{`role:"user"`, `role:"user"`},
		{`{role project}: "user"`, `{role project}: "user"`},
		// Phrase inside NEAR — unchanged.
		{`NEAR("QR transfer" code, 5)`, `NEAR("QR transfer" code, 5)`},
		// Escaped quote inside the phrase — still one phrase.
		{`"say ""hello"" there"`, `"say ""hello"" there"*`},
		// Unbalanced quote — passed through for FTS5 to reject.
		{`"QR transfer`, `"QR transfer`},
		// Trailing punctuation inside the phrase does not count as a word.
		{`"QR transfer."`, `"QR transfer."*`},
		{`"QR ..."`, `"QR ..."`},
		// NEAR — unchanged.
		{"NEAR(QR transfer)", "NEAR(QR transfer)"},
		// Case-insensitive operator detection.
		{"hello or world", "hello or world"},
		// Empty — unchanged.
		{"", ""},
		// Whitespace only.
		{"   ", ""},
	}
	for _, tt := range tests {
		got := relaxQuery(tt.input)
		if got != tt.want {
			t.Errorf("relaxQuery(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestSkillIngest(t *testing.T) {
	projectDir := t.TempDir()
	skillsDir := t.TempDir()

	// Write a skill file with YAML frontmatter.
	skillContent := `---
name: release workflow
description: Steps to publish a new release with CI and Homebrew tap
---

1. Bump the version constant in main.go.
2. Run the release CI workflow via GitHub Actions.
3. Update the Homebrew tap formula with the new sha256 checksums.
`
	if err := os.WriteFile(filepath.Join(skillsDir, "release.md"), []byte(skillContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write a skill file without frontmatter — name derived from filename.
	plainContent := `Use this skill to audit the codebase for code quality,
security issues, and documentation gaps.`
	if err := os.WriteFile(filepath.Join(skillsDir, "audit-codebase.md"), []byte(plainContent), 0o644); err != nil {
		t.Fatal(err)
	}

	s := newTestStore(t, projectDir)

	// Directly ingest from the temp skills dir using ingestSkillFile.
	for _, name := range []string{"release.md", "audit-codebase.md"} {
		if err := s.ingestSkillFile(filepath.Join(skillsDir, name)); err != nil {
			t.Fatalf("ingest skill %s: %v", name, err)
		}
	}

	// Search for "release" should find the release skill.
	results, err := s.SearchSkills("release", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected results for 'release'")
	}
	found := false
	for _, r := range results {
		t.Logf("result: name=%q description=%.60q", r.Name, r.Description)
		if r.Name == "release workflow" {
			found = true
			if r.Description != "Steps to publish a new release with CI and Homebrew tap" {
				t.Errorf("unexpected description: %q", r.Description)
			}
		}
	}
	if !found {
		t.Error("expected to find skill 'release workflow'")
	}

	// Filename-derived name for the plain skill.
	results, err = s.SearchSkills("audit codebase", 10)
	if err != nil {
		t.Fatal(err)
	}
	found = false
	for _, r := range results {
		if r.Name == "audit codebase" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected to find skill 'audit codebase'")
	}

	// List all (empty query).
	results, err = s.SearchSkills("", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) < 2 {
		t.Errorf("expected at least 2 skills, got %d", len(results))
	}

	// Update a skill file and re-ingest.
	updatedContent := `---
name: release workflow
description: Updated release steps including signing
---

Updated content.
`
	if err := os.WriteFile(filepath.Join(skillsDir, "release.md"), []byte(updatedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.ingestSkillFile(filepath.Join(skillsDir, "release.md")); err != nil {
		t.Fatal(err)
	}

	results, err = s.SearchSkills("signing", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected updated skill to be searchable by new description")
	}

	// Delete the skill.
	s.deleteSkillFile(filepath.Join(skillsDir, "release.md"))
	results, err = s.SearchSkills("release workflow", 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Name == "release workflow" {
			t.Error("expected deleted skill to be removed from index")
		}
	}
}

func TestClaudeConfigIngest(t *testing.T) {
	projectDir := t.TempDir()

	// Create a fake repo directory with a .git marker and CLAUDE.md.
	repoDir := filepath.Join(t.TempDir(), "work", "github.com", "acme", "myrepo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	claudeContent := `# myrepo

## Build & Run

` + "```bash\nmake build\n```" + `

## Delivery

Merged to master via squash PR.
`
	if err := os.WriteFile(filepath.Join(repoDir, "CLAUDE.md"), []byte(claudeContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write a session_meta row pointing cwd into the repo.
	writeJSONL(t, projectDir, "myproject", "sess-cfg1", []map[string]any{
		metaMsg("user", "let's build this", "2026-04-01T10:00:00Z",
			filepath.Join(repoDir, "internal", "store"), "master"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if err := s.IngestClaudeConfigs(); err != nil {
		t.Fatal(err)
	}

	// Search for "squash" should find the CLAUDE.md.
	results, err := s.SearchClaudeConfigs("squash", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected results for 'squash' in CLAUDE.md")
	}
	found := false
	for _, r := range results {
		if r.FilePath == filepath.Join(repoDir, "CLAUDE.md") {
			found = true
			if r.Repo == "" {
				t.Error("expected non-empty repo in ClaudeConfigInfo")
			}
			t.Logf("found config: repo=%q path=%q content=%.80q", r.Repo, r.FilePath, r.Content)
			break
		}
	}
	if !found {
		t.Errorf("expected to find config at %s", filepath.Join(repoDir, "CLAUDE.md"))
	}

	// List all (no query).
	all, err := s.SearchClaudeConfigs("", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) == 0 {
		t.Fatal("expected at least one config in list-all mode")
	}

	// Repo filter — should find by fragment.
	filtered, err := s.SearchClaudeConfigs("", "myrepo", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) == 0 {
		t.Fatal("expected results for repo filter 'myrepo'")
	}

	// Repo filter — no match.
	none, err := s.SearchClaudeConfigs("", "doesnotexist", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Errorf("expected no results for repo filter 'doesnotexist', got %d", len(none))
	}

	// Update the CLAUDE.md and re-ingest.
	updatedContent := claudeContent + "\n## Gates\nprofile: library\n"
	if err := os.WriteFile(filepath.Join(repoDir, "CLAUDE.md"), []byte(updatedContent), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.IngestClaudeConfigs(); err != nil {
		t.Fatal(err)
	}

	results, err = s.SearchClaudeConfigs("library", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected results for updated content 'library'")
	}
}

func TestAuditLogIngest(t *testing.T) {
	projectDir := t.TempDir()

	// Create a fake repo with a .git marker and docs/audit-log.md.
	repoDir := filepath.Join(t.TempDir(), "myorg", "myrepo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	docsDir := filepath.Join(repoDir, "docs")
	if err := os.MkdirAll(docsDir, 0o755); err != nil {
		t.Fatal(err)
	}

	auditContent := `# Audit Log

Chronological record of maintenance activities.

## 2026-04-06 — /release v0.1.0

- **Commit**: ` + "`" + `abc123` + "`" + `
- **Outcome**: Released v0.1.0 with initial features.

## 2026-04-07 — /audit

- Reviewed code quality and security.
- No critical issues found.

## 2026-04-08 — /release v0.2.0

- **Commit**: ` + "`" + `def456` + "`" + `
- **Outcome**: Released v0.2.0 with bug fixes.
`
	auditPath := filepath.Join(docsDir, "audit-log.md")
	if err := os.WriteFile(auditPath, []byte(auditContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a session with cwd pointing to the repo so IngestAuditLogs can discover it.
	writeJSONL(t, projectDir, "myproject", "sess-audit", []map[string]any{
		metaMsg("user", "working on repo", "2026-04-08T10:00:00Z",
			repoDir, "master"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if err := s.IngestAuditLogs(); err != nil {
		t.Fatal(err)
	}

	// Should have 3 entries.
	rows, err := s.Query("SELECT COUNT(*) AS cnt FROM audit_entries")
	if err != nil {
		t.Fatal(err)
	}
	if cnt, ok := rows[0]["cnt"].(int64); !ok || cnt != 3 {
		t.Fatalf("expected 3 audit entries, got %v", rows[0]["cnt"])
	}

	// Verify parsed fields for the first release entry.
	results, err := s.SearchAuditLogs("", "", "release", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 release entries, got %d", len(results))
	}
	// Results are ordered by date DESC.
	first := results[0]
	if first.Date != "2026-04-08" {
		t.Errorf("expected date 2026-04-08, got %q", first.Date)
	}
	if first.Skill != "release" {
		t.Errorf("expected skill 'release', got %q", first.Skill)
	}
	if first.Version != "v0.2.0" {
		t.Errorf("expected version v0.2.0, got %q", first.Version)
	}

	// Verify the audit entry (no version).
	auditResults, err := s.SearchAuditLogs("", "", "audit", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(auditResults) != 1 {
		t.Fatalf("expected 1 audit entry, got %d", len(auditResults))
	}
	if auditResults[0].Version != "" {
		t.Errorf("expected empty version for audit entry, got %q", auditResults[0].Version)
	}
	if auditResults[0].Date != "2026-04-07" {
		t.Errorf("expected date 2026-04-07, got %q", auditResults[0].Date)
	}

	// FTS search.
	ftsResults, err := s.SearchAuditLogs("bug fixes", "", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(ftsResults) == 0 {
		t.Fatal("expected FTS search to find 'bug fixes'")
	}
	found := false
	for _, r := range ftsResults {
		if r.Version == "v0.2.0" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected to find v0.2.0 entry via FTS 'bug fixes'")
	}

	// Filter by repo.
	repoResults, err := s.SearchAuditLogs("", "myrepo", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(repoResults) != 3 {
		t.Fatalf("expected 3 results for repo filter 'myrepo', got %d", len(repoResults))
	}

	// Re-ingest should replace all entries (not duplicate them).
	if err := s.IngestAuditLogs(); err != nil {
		t.Fatal(err)
	}
	rows, err = s.Query("SELECT COUNT(*) AS cnt FROM audit_entries")
	if err != nil {
		t.Fatal(err)
	}
	if cnt, ok := rows[0]["cnt"].(int64); !ok || cnt != 3 {
		t.Fatalf("expected 3 audit entries after re-ingest (no duplicates), got %v", rows[0]["cnt"])
	}
}

func TestTargetIngest(t *testing.T) {
	// Create a fake repo with .git and docs/targets.md.
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoDir, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}

	targetsContent := `# Convergence Targets

### 🎯T1 All tests pass on CI

- **Status**: converging
- **Weight**: 8

The CI pipeline should run all unit and integration tests and report green
on every pull request before merge.

### 🎯T2 Documentation is complete

- **Status**: identified
- **Weight**: 5

All public APIs and user-facing features must have documentation.

### 🎯T3 Achieved target example

- **Status**: achieved
- **Weight**: 3

This target has already been completed.
`
	if err := os.WriteFile(filepath.Join(repoDir, "docs", "targets.md"), []byte(targetsContent), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a session that uses this repo as cwd.
	projectDir := t.TempDir()
	writeJSONL(t, projectDir, "myproject", "sess-targets", []map[string]any{
		metaMsg("user", "working on CI", "2026-04-01T10:00:00Z", repoDir, "master"),
		msg("assistant", "OK, I'll look at CI.", "2026-04-01T10:00:05Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	if err := s.IngestTargets(); err != nil {
		t.Fatal(err)
	}

	// List all targets.
	results, err := s.SearchTargets("", "", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 targets, got %d", len(results))
	}

	// Find T1 and verify parsed fields.
	var t1 *TargetInfo
	for i := range results {
		if results[i].TargetID == "🎯T1" {
			t1 = &results[i]
			break
		}
	}
	if t1 == nil {
		t.Fatal("expected to find 🎯T1")
	}
	if t1.Name != "All tests pass on CI" {
		t.Errorf("T1 name = %q, want %q", t1.Name, "All tests pass on CI")
	}
	if t1.Status != "converging" {
		t.Errorf("T1 status = %q, want %q", t1.Status, "converging")
	}
	if t1.Weight != 8 {
		t.Errorf("T1 weight = %v, want 8", t1.Weight)
	}
	if t1.Description == "" {
		t.Error("T1 description should not be empty")
	}
	if t1.RawText == "" {
		t.Error("T1 raw_text should not be empty")
	}
	if t1.Repo == "" {
		t.Error("T1 repo should not be empty")
	}

	// Filter by status.
	results, err = s.SearchTargets("", "", "identified", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 {
		t.Fatalf("expected 1 target with status=identified, got %d", len(results))
	}
	if results[0].TargetID != "🎯T2" {
		t.Errorf("expected 🎯T2, got %s", results[0].TargetID)
	}

	// Filter by status=achieved.
	results, err = s.SearchTargets("", "", "achieved", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].TargetID != "🎯T3" {
		t.Errorf("expected 🎯T3 with status=achieved, got %v", results)
	}

	// FTS search.
	results, err = s.SearchTargets("documentation APIs", "", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected FTS results for 'documentation APIs'")
	}
}

func TestPlanIngest(t *testing.T) {
	projectDir := t.TempDir()

	// Create a fake repo with a .git directory to make findRepoRoot work.
	repoRoot := filepath.Join(projectDir, "work", "github.com", "testorg", "myrepo")
	if err := os.MkdirAll(filepath.Join(repoRoot, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Create .planning/ structure:
	//   .planning/phase-1/PLAN.md
	//   .planning/milestone-v2/phase-1/PLAN.md
	//   .planning/OVERVIEW.md
	planDir := filepath.Join(repoRoot, ".planning")
	if err := os.MkdirAll(filepath.Join(planDir, "phase-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(planDir, "milestone-v2", "phase-1"), 0o755); err != nil {
		t.Fatal(err)
	}

	writeFile := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(filepath.Join(planDir, "phase-1", "PLAN.md"),
		"# Phase 1\n\nImplement the widget factory using dependency injection.\n")
	writeFile(filepath.Join(planDir, "milestone-v2", "phase-1", "PLAN.md"),
		"# Milestone v2 Phase 1\n\nRefactor widget factory for performance.\n")
	writeFile(filepath.Join(planDir, "OVERVIEW.md"),
		"# Overview\n\nHigh-level architecture for the widget system.\n")

	// Seed session_meta so IngestPlans can discover the repo root.
	writeJSONL(t, projectDir, "testorg-myrepo", "sess-plan1", []map[string]any{
		msg("user", "hello", "2026-04-01T10:00:00Z"),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Manually insert a session_meta row pointing at the repo.
	if _, err := s.writeDB.Exec(
		"INSERT OR IGNORE INTO session_meta (session_id, cwd) VALUES (?, ?)",
		"sess-plan1", repoRoot,
	); err != nil {
		t.Fatal(err)
	}

	if err := s.IngestPlans(); err != nil {
		t.Fatal(err)
	}

	// Search for "widget factory" — should find phase-1 PLAN.md.
	results, err := s.SearchPlans("widget factory", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) == 0 {
		t.Fatal("expected plan search results for 'widget factory'")
	}
	t.Logf("found %d results", len(results))

	// Verify phase parsing.
	phaseMap := map[string]string{}
	for _, r := range results {
		t.Logf("  file=%q phase=%q repo=%q", r.FilePath, r.Phase, r.Repo)
		phaseMap[r.Phase] = r.FilePath
	}

	// phase-1/PLAN.md → phase "1"
	if _, ok := phaseMap["1"]; !ok {
		t.Errorf("expected phase '1' in results, got: %v", phaseMap)
	}

	// List all plans (no query).
	all, err := s.SearchPlans("", "", 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) < 3 {
		t.Errorf("expected at least 3 plans (3 files), got %d", len(all))
	}

	// Check milestone-v2/phase-1 → phase "v2/1"
	foundMilestone := false
	for _, r := range all {
		if r.Phase == "v2/1" {
			foundMilestone = true
		}
	}
	if !foundMilestone {
		t.Error("expected phase 'v2/1' for milestone-v2/phase-1/PLAN.md")
	}

	// Filter by repo.
	filtered, err := s.SearchPlans("", "testorg/myrepo", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(filtered) == 0 {
		t.Error("expected results when filtering by repo 'testorg/myrepo'")
	}

	// Fuzzy OR search — "performance architecture" should match via OR.
	fuzzy, err := s.SearchPlans("performance architecture", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(fuzzy) == 0 {
		t.Error("expected fuzzy OR results for 'performance architecture'")
	}
}

func TestUsageHourlyRate(t *testing.T) {
	projectDir := t.TempDir()

	// Create a session with multiple assistant messages spread over time.
	// Messages at T+0, T+10min, T+20min → 20 minutes of active time.
	writeJSONL(t, projectDir, "myproject", "sess-usage-rate", []map[string]any{
		{
			"type":      "system",
			"timestamp": now(),
			"cwd":       "/Users/dev/work/github.com/acme/app",
			"version":   "2.1.81",
			"message":   map[string]any{"content": "system init"},
		},
		assistantWithUsage(now(), "claude-opus-4-6", 50000, 500, 45000, 1000),
		assistantWithUsage(nowPlus(10), "claude-opus-4-6", 60000, 600, 50000, 2000),
		assistantWithUsage(nowPlus(20), "claude-opus-4-6", 40000, 400, 35000, 500),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	result, err := s.Usage(UsageParams{Days: 30, GroupBy: "day"})
	if err != nil {
		t.Fatal(err)
	}

	if result.HourlyRate == nil {
		t.Fatal("expected HourlyRate to be populated")
	}

	hr := result.HourlyRate
	// 20 minutes ≈ 0.333 hours of active time.
	if hr.ActiveHours < 0.3 || hr.ActiveHours > 0.4 {
		t.Errorf("expected ~0.333 active hours, got %f", hr.ActiveHours)
	}

	// Total input: 150000 tokens over ~0.333h → ~450000/h
	if hr.InputPerHour < 400000 || hr.InputPerHour > 500000 {
		t.Errorf("expected input/hour ~450000, got %f", hr.InputPerHour)
	}

	if hr.CostPerHour <= 0 {
		t.Error("expected positive cost per hour")
	}

	if hr.MessagesPerHour <= 0 {
		t.Error("expected positive messages per hour")
	}
}

// assistantWithUsage creates an assistant entry with usage fields at the given timestamp.
func assistantWithUsage(ts string, model string, input, output, cacheRead, cacheCreate int) map[string]any {
	return map[string]any{
		"type":      "assistant",
		"timestamp": ts,
		"cwd":       "/Users/dev/work/github.com/acme/app",
		"version":   "2.1.81",
		"message": map[string]any{
			"role": "assistant",
			// See fixtureID: usage accounting quarantines records with no
			// message id, because they cannot be deduplicated (🎯T135).
			"id": "msg_" + fixtureID(ts, model),
			"content": []any{
				map[string]any{"type": "text", "text": "Working on it."},
			},
			"model":       model,
			"stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens":                input,
				"output_tokens":               output,
				"cache_read_input_tokens":     cacheRead,
				"cache_creation_input_tokens": cacheCreate,
			},
		},
	}
}

// testAnchor is the per-process reference midnight (UTC) for date-bound
// test fixtures. Anchored 3 days before "today" so all fixtures land
// comfortably inside the 30-day recency window queried by Usage tests.
// Stable within a single test run; advances day-by-day across runs so
// the fixtures never rot out of the window.
var testAnchor = time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -3)

// now returns testAnchor at 10:00:00 UTC formatted for JSONL timestamps.
func now() string {
	return nowAt(0, 10, 0, 0)
}

// nowPlus returns testAnchor at 10:00:00 + minutes UTC.
func nowPlus(minutes int) string {
	return nowAt(0, 10, minutes, 0)
}

// nowAt returns testAnchor + dayOffset days, at h:m:s UTC, as RFC3339.
// dayOffset and any of h/m/s may overflow (e.g. m=60) and time.Time
// normalises them.
func nowAt(dayOffset, h, m, s int) string {
	return testAnchor.
		AddDate(0, 0, dayOffset).
		Add(time.Duration(h)*time.Hour +
			time.Duration(m)*time.Minute +
			time.Duration(s)*time.Second).
		Format(time.RFC3339)
}

// nowDate returns testAnchor + dayOffset days as YYYY-MM-DD (for
// UpsertReconciledCost date keys and source-map lookups).
func nowDate(dayOffset int) string {
	return testAnchor.AddDate(0, 0, dayOffset).Format("2006-01-02")
}

// msgWithUUID creates a user/assistant message entry with a uuid field.
func msgWithUUID(typ, text, ts, uuid string) map[string]any {
	return map[string]any{
		"type":      typ,
		"timestamp": ts,
		"uuid":      uuid,
		"message":   map[string]any{"content": text},
	}
}

// TestIngestIdempotent verifies that indexing the same JSONL file twice
// produces no duplicate rows in entries or messages — satisfying 🎯T35.
func TestIngestIdempotent(t *testing.T) {
	projectDir := t.TempDir()

	entries := []map[string]any{
		msgWithUUID("user", "How do I fix the auth bug?", "2026-04-01T10:00:00Z", "uuid-001"),
		msgWithUUID("assistant", "Check the session token expiry.", "2026-04-01T10:00:05Z", "uuid-002"),
		msgWithUUID("user", "That fixed it, thanks!", "2026-04-01T10:01:00Z", "uuid-003"),
		// A file-history-snapshot entry: no uuid but has messageId, which
		// the uuid generated column falls back to for deduplication.
		{
			"type":      "file-history-snapshot",
			"messageId": "snapshot-mid-001",
			"timestamp": "2026-04-01T10:01:01Z",
			"snapshot":  map[string]any{"trackedFileBackups": map[string]any{}},
		},
	}

	writeJSONL(t, projectDir, "myproject", "sess-idem", entries)

	s := newTestStore(t, projectDir)

	// First ingest.
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Count rows after first ingest.
	var entriesAfterFirst, messagesAfterFirst int
	s.writeDB.QueryRow("SELECT COUNT(*) FROM entries_v WHERE session_id = 'sess-idem'").Scan(&entriesAfterFirst)
	s.writeDB.QueryRow("SELECT COUNT(*) FROM messages_v WHERE session_id = 'sess-idem'").Scan(&messagesAfterFirst)

	if entriesAfterFirst == 0 {
		t.Fatal("expected entries after first ingest")
	}

	// Reset the in-memory offset so IngestAll re-reads the file from the
	// beginning, simulating what happens after a schema-version rebuild
	// (where ingest_state is wiped).
	s.mu.Lock()
	for k := range s.offsets {
		delete(s.offsets, k)
	}
	s.mu.Unlock()
	s.writeDB.Exec("DELETE FROM ingest_state")

	// Second ingest of the same file.
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Row counts must be identical — no duplicates introduced.
	var entriesAfterSecond, messagesAfterSecond int
	s.writeDB.QueryRow("SELECT COUNT(*) FROM entries_v WHERE session_id = 'sess-idem'").Scan(&entriesAfterSecond)
	s.writeDB.QueryRow("SELECT COUNT(*) FROM messages_v WHERE session_id = 'sess-idem'").Scan(&messagesAfterSecond)

	if entriesAfterSecond != entriesAfterFirst {
		t.Errorf("entries duplicated: first=%d second=%d", entriesAfterFirst, entriesAfterSecond)
	}
	if messagesAfterSecond != messagesAfterFirst {
		t.Errorf("messages duplicated: first=%d second=%d", messagesAfterFirst, messagesAfterSecond)
	}
}

// TestUsageGroupBySession verifies 🎯T43: group_by="session" returns one row
// per Claude Code session ID.
func TestUsageGroupBySession(t *testing.T) {
	projectDir := t.TempDir()

	// Two sessions with different models and token counts.
	writeJSONL(t, projectDir, "proj", "sess-A", []map[string]any{
		{
			"type": "system", "timestamp": nowAt(0, 10, 0, 0),
			"cwd": "/Users/dev/work/github.com/acme/app", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
		assistantWithUsage(nowAt(0, 10, 0, 5), "claude-sonnet-4-5", 1000, 100, 500, 50),
		assistantWithUsage(nowAt(0, 10, 1, 0), "claude-sonnet-4-5", 2000, 200, 800, 100),
	})
	writeJSONL(t, projectDir, "proj", "sess-B", []map[string]any{
		{
			"type": "system", "timestamp": nowAt(1, 8, 0, 0),
			"cwd": "/Users/dev/work/github.com/acme/app", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
		assistantWithUsage(nowAt(1, 8, 0, 5), "claude-opus-4-5", 5000, 500, 2000, 200),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	result, err := s.Usage(UsageParams{Days: 30, GroupBy: "session"})
	if err != nil {
		t.Fatal(err)
	}

	if len(result.Rows) != 2 {
		t.Fatalf("expected 2 session rows, got %d", len(result.Rows))
	}

	// Verify each row has a SessionID and non-zero tokens.
	for i, r := range result.Rows {
		if r.SessionID == "" {
			t.Errorf("row %d: empty session_id", i)
		}
		if r.Messages == 0 {
			t.Errorf("row %d: zero messages", i)
		}
		if r.InputTokens == 0 {
			t.Errorf("row %d: zero input_tokens", i)
		}
		if r.Source == "" {
			t.Errorf("row %d: empty source", i)
		}
	}

	// Total should match sum across all sessions.
	if result.Total.Messages != 3 {
		t.Errorf("expected 3 total messages, got %d", result.Total.Messages)
	}
}

// TestUsageGroupByRepo is the dashboard Cost-by-Repo path: group_by=repo must
// not 500 with "no such column: sm.repo" (outer billable CTE loses sm).
func TestUsageGroupByRepo(t *testing.T) {
	projectDir := t.TempDir()
	writeJSONL(t, projectDir, "proj-a", "sess-ra", []map[string]any{
		{
			"type": "system", "timestamp": nowAt(0, 10, 0, 0),
			"cwd": "/Users/dev/work/github.com/acme/alpha", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
		assistantWithUsage(nowAt(0, 10, 0, 5), "claude-sonnet-4-5", 1000, 100, 0, 0),
	})
	writeJSONL(t, projectDir, "proj-b", "sess-rb", []map[string]any{
		{
			"type": "system", "timestamp": nowAt(0, 11, 0, 0),
			"cwd": "/Users/dev/work/github.com/acme/beta", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
		assistantWithUsage(nowAt(0, 11, 0, 5), "claude-sonnet-4-5", 2000, 200, 0, 0),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	result, err := s.Usage(UsageParams{Days: 30, GroupBy: "repo"})
	if err != nil {
		t.Fatalf("Usage group_by=repo: %v", err)
	}
	if len(result.Rows) == 0 {
		t.Fatal("expected at least one repo row")
	}
	for i, r := range result.Rows {
		if r.Period == "" {
			t.Errorf("row %d: empty period (repo key)", i)
		}
		if r.Messages == 0 {
			t.Errorf("row %d: zero messages", i)
		}
	}
	if result.Total.Messages != 2 {
		t.Errorf("total messages=%d want 2", result.Total.Messages)
	}
}

// TestUsageGroupByBlock verifies 🎯T43: group_by="block" groups messages into
// 5-hour billing blocks with the ccusage-compatible boundary algorithm.
func TestUsageGroupByBlock(t *testing.T) {
	projectDir := t.TempDir()

	// Messages that fall into two distinct 5-hour blocks:
	// Block 1: 10:00 → start at 10:00 UTC, messages at 10:00, 11:00, 14:00 (all within 5h)
	// Block 2: 16:00 → start at 16:00 UTC (15:01 is >5h from 10:00)
	writeJSONL(t, projectDir, "proj", "sess-blocks", []map[string]any{
		{
			"type": "system", "timestamp": nowAt(0, 10, 0, 0),
			"cwd": "/Users/dev/work/github.com/acme/app", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
		assistantWithUsage(nowAt(0, 10, 0, 5), "claude-sonnet-4-5", 1000, 100, 0, 0),
		assistantWithUsage(nowAt(0, 11, 0, 0), "claude-sonnet-4-5", 2000, 200, 0, 0),
		assistantWithUsage(nowAt(0, 14, 30, 0), "claude-sonnet-4-5", 500, 50, 0, 0),
		// This message is >5h from the block start (10:00 + 5h = 15:00); starts a new block.
		assistantWithUsage(nowAt(0, 16, 0, 0), "claude-sonnet-4-5", 3000, 300, 0, 0),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	result, err := s.Usage(UsageParams{Days: 30, GroupBy: "block"})
	if err != nil {
		t.Fatal(err)
	}

	if len(result.Rows) != 2 {
		t.Fatalf("expected 2 billing blocks, got %d: %+v", len(result.Rows), result.Rows)
	}

	// Blocks are returned newest-first.
	block1 := result.Rows[0] // newer block (16:00)
	block2 := result.Rows[1] // older block (10:00)

	if block1.Messages != 1 {
		t.Errorf("block1 expected 1 message, got %d", block1.Messages)
	}
	if block2.Messages != 3 {
		t.Errorf("block2 expected 3 messages, got %d", block2.Messages)
	}

	// Period should be "start/end" RFC3339 range.
	if !strings.Contains(block1.Period, "/") {
		t.Errorf("block period should be start/end range, got %q", block1.Period)
	}
	if block1.Source != "estimated" {
		t.Errorf("expected source=estimated, got %q", block1.Source)
	}

	// Total messages should equal all 4 assistant messages.
	if result.Total.Messages != 4 {
		t.Errorf("expected 4 total messages, got %d", result.Total.Messages)
	}

	// Freshness must reflect the most-recent assistant timestamp so real-time
	// consumers (e.g. the claudia broker) can bound indexer lag.
	if result.Freshness == "" {
		t.Errorf("expected non-empty freshness for block grouping")
	} else {
		ts, err := time.Parse(time.RFC3339Nano, result.Freshness)
		if err != nil {
			t.Errorf("freshness not RFC3339Nano: %q (%v)", result.Freshness, err)
		} else {
			want, _ := time.Parse(time.RFC3339, nowAt(0, 16, 0, 0))
			if !ts.Equal(want) {
				t.Errorf("freshness = %s, want %s", ts.Format(time.RFC3339), want.Format(time.RFC3339))
			}
		}
	}
}

// TestUsageSinceUntil verifies 🎯T44: since/until params create a sub-day window.
func TestUsageSinceUntil(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "proj", "sess-window", []map[string]any{
		{
			"type": "system", "timestamp": "2026-04-09T10:00:00Z",
			"cwd": "/Users/dev/work/github.com/acme/app", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
		assistantWithUsage("2026-04-09T10:00:05Z", "claude-sonnet-4-5", 1000, 100, 0, 0),
		// Outside the window we'll query:
		assistantWithUsage("2026-04-09T12:00:00Z", "claude-sonnet-4-5", 9999, 9999, 0, 0),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Query only the first hour.
	result, err := s.Usage(UsageParams{
		Since:   "2026-04-09T10:00:00Z",
		Until:   "2026-04-09T11:00:00Z",
		GroupBy: "day",
	})
	if err != nil {
		t.Fatal(err)
	}

	if result.Days != 0 {
		t.Errorf("expected days=0 when since/until supplied, got %d", result.Days)
	}
	if result.Since == "" {
		t.Error("expected Since to be populated")
	}
	if result.Total.Messages != 1 {
		t.Errorf("expected 1 message in window, got %d", result.Total.Messages)
	}
	if result.Total.InputTokens != 1000 {
		t.Errorf("expected 1000 input tokens, got %d", result.Total.InputTokens)
	}
	// Freshness should be set.
	if result.Freshness == "" {
		t.Error("expected Freshness to be populated")
	}
}

// TestUsageSinceUntilOverridesDays verifies that since/until take precedence over days.
func TestUsageSinceUntilOverridesDays(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "proj", "sess-override", []map[string]any{
		{
			"type": "system", "timestamp": "2026-04-09T10:00:00Z",
			"cwd": "/Users/dev/work/github.com/acme/app", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
		assistantWithUsage("2026-04-09T10:00:05Z", "claude-sonnet-4-5", 500, 50, 0, 0),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// days=0 but since/until set — should use since/until window.
	result, err := s.Usage(UsageParams{
		Days:    0,
		Since:   "2026-04-09T10:00:00Z",
		Until:   "2026-04-09T11:00:00Z",
		GroupBy: "day",
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Days != 0 {
		t.Errorf("expected days=0 in result, got %d", result.Days)
	}
	if result.Total.Messages != 1 {
		t.Errorf("expected 1 message, got %d", result.Total.Messages)
	}
}

// TestUsageReconciledCosts verifies 🎯T45: UpsertReconciledCost stores
// authoritative costs and Usage surfaces them with source="reconciled".
func TestUsageReconciledCosts(t *testing.T) {
	projectDir := t.TempDir()

	writeJSONL(t, projectDir, "proj", "sess-reconc", []map[string]any{
		{
			"type": "system", "timestamp": nowAt(0, 10, 0, 0),
			"cwd": "/Users/dev/work/github.com/acme/app", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
		assistantWithUsage(nowAt(0, 10, 0, 5), "claude-sonnet-4-5", 1000, 100, 0, 0),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Without reconciliation, source should be "estimated".
	result, err := s.Usage(UsageParams{Days: 30, GroupBy: "day"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Rows) == 0 {
		t.Fatal("expected at least one row")
	}
	if result.Rows[0].Source != "estimated" {
		t.Errorf("expected source=estimated before reconciliation, got %q", result.Rows[0].Source)
	}

	// Insert a reconciled cost for that date.
	if err := s.UpsertReconciledCost(nowDate(0), 99.99); err != nil {
		t.Fatal(err)
	}

	// Now source should be "reconciled" and cost should match the upserted value.
	result2, err := s.Usage(UsageParams{Days: 30, GroupBy: "day"})
	if err != nil {
		t.Fatal(err)
	}
	if len(result2.Rows) == 0 {
		t.Fatal("expected at least one row after reconciliation")
	}
	row := result2.Rows[0]
	if row.Source != "reconciled" {
		t.Errorf("expected source=reconciled after upsert, got %q", row.Source)
	}
	if row.CostUSD != 99.99 {
		t.Errorf("expected CostUSD=99.99, got %f", row.CostUSD)
	}
}

// TestUsageReconciledMixedSource verifies that "mixed" source is reported when
// a date range spans both reconciled and estimated rows.
func TestUsageReconciledMixedSource(t *testing.T) {
	projectDir := t.TempDir()

	// Two days of activity (day -1 = "yesterday relative to fixtures", day 0 = "today").
	writeJSONL(t, projectDir, "proj", "sess-mixed", []map[string]any{
		{
			"type": "system", "timestamp": nowAt(-1, 9, 0, 0),
			"cwd": "/Users/dev/work/github.com/acme/app", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
		assistantWithUsage(nowAt(-1, 9, 0, 5), "claude-sonnet-4-5", 100, 10, 0, 0),
		assistantWithUsage(nowAt(0, 10, 0, 5), "claude-sonnet-4-5", 200, 20, 0, 0),
	})

	s := newTestStore(t, projectDir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}

	// Reconcile only the "today" fixture day; leave the previous day as estimated.
	if err := s.UpsertReconciledCost(nowDate(0), 50.0); err != nil {
		t.Fatal(err)
	}

	// Query with group_by=day — should see two rows with different sources.
	result, err := s.Usage(UsageParams{Days: 30, GroupBy: "day"})
	if err != nil {
		t.Fatal(err)
	}

	sourceMap := map[string]string{}
	for _, r := range result.Rows {
		sourceMap[r.Period] = r.Source
	}
	reconciledDay, estimatedDay := nowDate(0), nowDate(-1)
	if sourceMap[reconciledDay] != "reconciled" {
		t.Errorf("%s: expected reconciled, got %q", reconciledDay, sourceMap[reconciledDay])
	}
	if sourceMap[estimatedDay] != "estimated" {
		t.Errorf("%s: expected estimated, got %q", estimatedDay, sourceMap[estimatedDay])
	}
	// Total should be "mixed" since it spans both types.
	if result.Total.Source != "mixed" {
		t.Errorf("total expected mixed, got %q", result.Total.Source)
	}
}

// BenchmarkUsageSinceUntilMinuteWindow benchmarks 🎯T44's acceptance criterion:
// a 1-minute window query should complete within 250ms on a warm index.
// Run with: go test -tags sqlite_fts5 -bench BenchmarkUsageSinceUntilMinuteWindow ./internal/store/
func BenchmarkUsageSinceUntilMinuteWindow(b *testing.B) {
	projectDir := b.TempDir()

	// Seed with 1000 messages spread over several days.
	entries := []map[string]any{
		{
			"type": "system", "timestamp": "2026-04-09T10:00:00Z",
			"cwd": "/Users/dev/work/github.com/acme/app", "version": "2.1.81",
			"message": map[string]any{"content": "init"},
		},
	}
	for i := 0; i < 1000; i++ {
		// Spread across 10 hours, some within the query window.
		h := i / 100
		m := i % 60
		ts := fmt.Sprintf("2026-04-09T%02d:%02d:00Z", 8+h, m)
		entries = append(entries, assistantWithUsage(ts, "claude-sonnet-4-5", 1000, 100, 500, 50))
	}
	writeBenchJSONL(b, projectDir, "proj", "sess-bench", entries)

	dbPath := filepath.Join(b.TempDir(), "bench.db")
	s, err := New(dbPath, projectDir)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { s.Close() })

	if err := s.IngestAll(); err != nil {
		b.Fatal(err)
	}

	// Warm index: run once before timing.
	since := "2026-04-09T10:00:00Z"
	until := "2026-04-09T10:01:00Z"
	if _, err := s.Usage(UsageParams{Since: since, Until: until, GroupBy: "day"}); err != nil {
		b.Fatal(err)
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Usage(UsageParams{Since: since, Until: until, GroupBy: "day"}); err != nil {
			b.Fatal(err)
		}
	}
}

// writeBenchJSONL is a benchmark-compatible version of writeJSONL (which only accepts *testing.T).
func writeBenchJSONL(b *testing.B, dir, project, sessionID string, entries []map[string]any) string {
	b.Helper()
	projDir := filepath.Join(dir, project)
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		b.Fatal(err)
	}
	path := filepath.Join(projDir, sessionID+".jsonl")
	f, err := os.Create(path)
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			b.Fatal(err)
		}
	}
	return path
}

// TestCheckpointTruncatesWAL proves Store.Checkpoint runs a TRUNCATE
// checkpoint (🎯T97.1): after writes grow the -wal, Checkpoint flushes the
// frames into the main database and truncates the -wal to zero bytes while
// the store is still open. This is the durability guarantee a clean drain
// relies on — the default PASSIVE checkpoint on last-connection-close would
// not reset the -wal mid-life.
func TestCheckpointTruncatesWAL(t *testing.T) {
	projectDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "ckpt.db")
	s, err := New(dbPath, projectDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Disable autocheckpoint so the seed writes below stay resident in the
	// WAL until our explicit Checkpoint flushes them — otherwise SQLite's
	// 1000-page automatic checkpoint may reset the log first, making the
	// moved-frame count non-deterministic.
	if _, err := s.writeDB.Exec("PRAGMA wal_autocheckpoint = 0"); err != nil {
		t.Fatalf("disable autocheckpoint: %v", err)
	}

	// Grow the write-ahead log with a batch of autocommitted writes.
	for i := 0; i < 50; i++ {
		if _, err := s.writeDB.Exec(
			"INSERT INTO ingest_state(path, offset) VALUES(?, ?)",
			fmt.Sprintf("/fake/path/%d", i), int64(i),
		); err != nil {
			t.Fatalf("seed write %d: %v", i, err)
		}
	}

	walPath := dbPath + "-wal"
	if fi, err := os.Stat(walPath); err != nil {
		t.Fatalf("stat -wal before checkpoint: %v", err)
	} else if fi.Size() == 0 {
		t.Fatal("expected a non-empty -wal before checkpoint, got 0 bytes")
	}

	res, err := s.Checkpoint()
	if err != nil {
		t.Fatalf("Checkpoint: %v", err)
	}
	if res.Busy != 0 {
		t.Errorf("checkpoint busy = %d, want 0 (idle read pool must not block TRUNCATE)", res.Busy)
	}
	// NOTE: on a successful TRUNCATE this SQLite build reports the log/
	// checkpointed frame counters as 0 rather than the frames actually moved,
	// so the reliable success signal is Busy == 0 plus a -wal reset to zero
	// bytes below — not res.Checkpointed. (A PASSIVE checkpoint on the same
	// state reports the true 100-frame count; TRUNCATE flushes those frames
	// and truncates, then zeroes the counters.)

	// TRUNCATE resets the -wal to zero bytes (a missing file is an equally
	// valid truncation outcome on some platforms/driver builds). The -wal
	// was non-empty above, so a zero here proves the flush+truncate ran.
	if fi, err := os.Stat(walPath); err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("stat -wal after checkpoint: %v", err)
		}
	} else if fi.Size() != 0 {
		t.Errorf("-wal not truncated: size = %d bytes, want 0", fi.Size())
	}
}

func TestDefectMessageInsertErrorIsPermanent(t *testing.T) {
	for _, reader := range []jsonlReaderKind{readerClaudeWatch, readerClaudeBatch} {
		t.Run(string(reader), func(t *testing.T) { checkMessageInsertRetry(t, reader) })
	}
}

func checkMessageInsertRetry(t *testing.T, reader jsonlReaderKind) {
	projectDir := t.TempDir()
	path := writeJSONL(t, projectDir, "proj", "sess-poison", []map[string]any{
		msg("user", "before poison marker", "2026-04-01T10:00:00Z"),
		msg("user", "POISONMARKER please drop me", "2026-04-01T10:00:01Z"),
		msg("user", "after poison marker", "2026-04-01T10:00:02Z"),
	})
	s := newTestStore(t, projectDir)
	ingest := func() error { return s.ingestFile(path) }
	if reader == readerClaudeBatch {
		ingest = s.IngestAll
	}
	if _, err := s.writeDB.Exec(`
		CREATE TRIGGER defect_poison_msg BEFORE INSERT ON messages
		WHEN new.text LIKE '%POISONMARKER%'
		BEGIN
			SELECT RAISE(ABORT, 'poison');
		END`); err != nil {
		t.Fatal(err)
	}
	err1 := ingest()
	var off int64
	_ = s.readDB.QueryRow(`SELECT offset FROM ingest_state WHERE path = ?`, path).Scan(&off)
	info, _ := os.Stat(path)
	if _, err := s.writeDB.Exec(`DROP TRIGGER defect_poison_msg`); err != nil {
		t.Fatal(err)
	}
	if err := ingest(); err != nil {
		t.Fatal(err)
	}
	if n := countText(t, s, "POISONMARKER"); n != 1 {
		t.Fatalf("message that failed to insert is still absent after the cause is gone (hits=%d, first err=%v, offset=%d, file=%d)", n, err1, off, info.Size())
	}
	if err1 == nil || off >= info.Size() {
		t.Fatalf("failed insert committed past the line (err=%v offset=%d file=%d)", err1, off, info.Size())
	}
}

func TestRawEntryInsertFailureLeavesWatchCursorBeforeTheRecord(t *testing.T) {
	root := t.TempDir()
	path := readerClaudeWatch.pathFor(t, root)
	const marker = "raw insert must be retried"
	writeLines(t, path, readerClaudeWatch.line(marker))
	s := newTestStore(t, root)
	if _, err := s.writeDB.Exec(`CREATE TRIGGER reject_fixture_entry BEFORE INSERT ON entries
		WHEN new.session_id = 'sess-jsonl' BEGIN SELECT RAISE(ABORT, 'fixture raw insert'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ingestFile(path); err == nil || !strings.Contains(err.Error(), "fixture raw insert") {
		t.Fatalf("ingest error = %v, want the raw entry failure", err)
	}
	var offset int64
	if err := s.readDB.QueryRow(`SELECT offset FROM ingest_state WHERE path = ?`, path).Scan(&offset); err != sql.ErrNoRows {
		t.Fatalf("failed entry acquired cursor %d, err %v", offset, err)
	}
	if _, err := s.writeDB.Exec(`DROP TRIGGER reject_fixture_entry`); err != nil {
		t.Fatal(err)
	}
	readerClaudeWatch.ingest(t, s, path)
	expectOnce(t, s, marker)
}

func TestIngestCursorSurvivesCommitFailure(t *testing.T) {
	for _, reader := range []jsonlReaderKind{readerClaudeWatch, readerClaudeBatch, readerCodex} {
		t.Run(string(reader), func(t *testing.T) {
			root := t.TempDir()
			s := newReaderStore(t, reader, root)
			path := reader.pathFor(t, root)
			reader.prepare(t, s, root, path)
			writeLines(t, path, reader.line("record retried after failed commit"))
			if _, err := s.writeDB.Exec(`
				PRAGMA foreign_keys = ON;
				CREATE TABLE cursor_parent(id INTEGER PRIMARY KEY);
				CREATE TABLE cursor_child(id INTEGER REFERENCES cursor_parent(id) DEFERRABLE INITIALLY DEFERRED);
				CREATE TRIGGER fail_cursor_commit AFTER INSERT ON ingest_state
				BEGIN INSERT INTO cursor_child VALUES (1); END;`); err != nil {
				t.Fatal(err)
			}
			ingest := func() error { return s.ingestFile(path) }
			if reader == readerClaudeBatch {
				ingest = s.IngestAll
			}
			if err := ingest(); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
				t.Fatalf("ingest commit error = %v, want deferred foreign-key failure", err)
			}
			var n int
			if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM ingest_state WHERE path = ?`, path).Scan(&n); err != nil || n != 0 {
				t.Fatalf("failed commit left %d cursor rows, err=%v", n, err)
			}
			if _, err := s.writeDB.Exec(`DROP TRIGGER fail_cursor_commit`); err != nil {
				t.Fatal(err)
			}
			reader.ingest(t, s, path)
			expectOnce(t, s, "record retried after failed commit")
		})
	}
}
