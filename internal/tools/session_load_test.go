// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/mnemo/internal/store"
)

// TestSessionParameterLoadsByContent is 🎯T115: one session argument
// accepts an id, a prefix, a repo or path, or latest/recent, and a
// non-id resolution returns the compacted view.
func TestSessionParameterLoadsByContent(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "t.db")
	s, err := store.New(dbPath, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.AwaitStartup()

	db, err := sql.Open("sqlite3_mnemo_rw", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seed := func(id, repo, project, cwd, ts, text string) {
		t.Helper()
		if _, err := db.Exec(
			`INSERT INTO session_meta (session_id, repo, cwd, source) VALUES (?, ?, ?, 'claude')`,
			id, repo, cwd); err != nil {
			t.Fatal(err)
		}
		for range 4 {
			if _, err := db.Exec(
				`INSERT INTO messages (session_id, project, role, text, timestamp, type)
				 VALUES (?, ?, 'user', ?, ?, 'text')`,
				id, project, text, ts); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed("mnemo", "other/place", "workbench", "/w/exact", "2026-01-01T00:00:00Z", "EXACT-BODY")
	seed("latest", "o/literal", "workbench", "/w/literal", "2026-01-02T00:00:00Z", "LATEST-ID-BODY")
	seed("aaaaaaaa-1111-2222-3333-444444444444", "marcelocantos/mnemo", "workbench", "/w/mnemo-old", "2026-06-01T00:00:00Z", "OLD-MNEMO")
	seed("bbbbbbbb-1111-2222-3333-444444444444", "marcelocantos/mnemo", "workbench", "/w/mnemo-new", "2026-07-01T00:00:00Z", "NEW-MNEMO")
	seed("cccccccc-1111-2222-3333-444444444444", "marcelocantos/mnemo", "subagents", "/w/mnemo-sub", "2026-08-01T00:00:00Z", "SUBAGENT-BODY")
	seed("wwwwwwww-1111-2222-3333-444444444444", "marcelocantos/mnemo", "x-worktrees-y", "/w/mnemo-wt", "2026-09-01T00:00:00Z", "WORKTREE-BODY")
	seed("abc12345-0000-0000-0000-000000000099", "o/short", "workbench", "/w/short", "2026-05-01T00:00:00Z", "SHORT-PREFIX")
	seed("eeeeeeee-1111-2222-3333-444444444444", "unrelated/x", "workbench", "/work/github.com/acme/widget", "2026-04-01T00:00:00Z", "CWD-BODY")
	seed("dddddddd-1111-0000-0000-000000000001", "o/r", "workbench", "/w/a", "2026-02-01T00:00:00Z", "AMB-ONE")
	seed("dddddddd-1111-0000-0000-000000000002", "o/r", "workbench", "/w/b", "2026-02-02T00:00:00Z", "AMB-TWO")

	h := NewHandler(func(string) (store.Backend, error) { return s, nil })
	read := func(args map[string]any) (string, bool) {
		t.Helper()
		text, isErr, err := h.Call(context.Background(), CallContext{}, "mnemo_read_session", args)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		return text, isErr
	}

	t.Run("id", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "aaaaaaaa-1111-2222-3333-444444444444"})
		if isErr || strings.Contains(text, "Compacted view") || !strings.Contains(text, "OLD-MNEMO") {
			t.Fatalf("full id should be the raw transcript, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("prefix", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "bbbbbbbb"})
		if isErr || strings.Contains(text, "Compacted view") || !strings.Contains(text, "NEW-MNEMO") {
			t.Fatalf("prefix should be the raw transcript, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("short prefix", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "abc"})
		if isErr || !strings.Contains(text, "SHORT-PREFIX") {
			t.Fatalf("short prefix, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("repo", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "marcelocantos/mnemo"})
		if isErr || !strings.Contains(text, "Compacted view") || !strings.Contains(text, "NEW-MNEMO") ||
			strings.Contains(text, "SUBAGENT-BODY") || strings.Contains(text, "WORKTREE-BODY") || strings.Contains(text, "OLD-MNEMO") {
			t.Fatalf("repo should be the newest interactive compacted view, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("latest with repo", func(t *testing.T) {
		for _, ref := range []string{"latest mnemo", "latest:mnemo", "recent mnemo"} {
			text, isErr := read(map[string]any{"session_id": ref})
			if isErr || !strings.Contains(text, "Compacted view") || !strings.Contains(text, "NEW-MNEMO") ||
				strings.Contains(text, "SUBAGENT-BODY") {
				t.Fatalf("%q, isErr=%v\n%s", ref, isErr, text)
			}
		}
	})
	t.Run("path fragment", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "acme/widget"})
		if isErr || !strings.Contains(text, "Compacted view") || !strings.Contains(text, "CWD-BODY") {
			t.Fatalf("path fragment, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("empty", func(t *testing.T) {
		text, isErr := read(map[string]any{})
		if !isErr || strings.Contains(text, "NEW-MNEMO") || !strings.Contains(strings.ToLower(text), "session") {
			t.Fatalf("empty should be an explicit error, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("id beats repo", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "mnemo"})
		if isErr || strings.Contains(text, "Compacted view") || !strings.Contains(text, "EXACT-BODY") || strings.Contains(text, "NEW-MNEMO") {
			t.Fatalf("exact id should beat the repo, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("exact id beats latest token", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "latest"})
		if isErr || strings.Contains(text, "Compacted view") || !strings.Contains(text, "LATEST-ID-BODY") || strings.Contains(text, "NEW-MNEMO") {
			t.Fatalf("session id latest, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("alias", func(t *testing.T) {
		text, isErr := read(map[string]any{"session": "latest mnemo"})
		if isErr || !strings.Contains(text, "NEW-MNEMO") {
			t.Fatalf("session alias, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("view raw", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "marcelocantos/mnemo", "view": "raw"})
		if isErr || strings.Contains(text, "Compacted view") || !strings.Contains(text, "NEW-MNEMO") {
			t.Fatalf("view=raw, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("ambiguous prefix", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "dddddddd"})
		if !isErr || (!strings.Contains(text, "ambiguous") && !strings.Contains(text, "longer prefix")) {
			t.Fatalf("ambiguous prefix, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("zero matches", func(t *testing.T) {
		text, isErr := read(map[string]any{"session_id": "nothing-like-this-xyz"})
		if !isErr || strings.Contains(text, "NEW-MNEMO") {
			t.Fatalf("zero matches, isErr=%v\n%s", isErr, text)
		}
	})
	t.Run("both disagree", func(t *testing.T) {
		text, isErr := read(map[string]any{"session": "latest mnemo", "session_id": "bbbbbbbb"})
		if !isErr {
			t.Fatalf("disagreeing session and session_id should error\n%s", text)
		}
	})

	text, isErr, err := h.Call(context.Background(), CallContext{}, "mnemo_compacted_session",
		map[string]any{"session": "latest:mnemo"})
	if err != nil || isErr || !strings.Contains(text, "Compacted view") || !strings.Contains(text, "NEW-MNEMO") ||
		strings.Contains(text, "SUBAGENT-BODY") {
		t.Fatalf("compacted_session alias, err=%v isErr=%v\n%s", err, isErr, text)
	}
}

func TestSessionParameterIsDocumented(t *testing.T) {
	var read, compacted string
	for _, tool := range Definitions() {
		switch tool.Name {
		case "mnemo_read_session":
			read = tool.Description
		case "mnemo_compacted_session":
			compacted = tool.Description
		}
	}
	for _, phrase := range []string{"latest mnemo", "marcelocantos/mnemo", "view=raw"} {
		if !strings.Contains(read, phrase) {
			t.Errorf("mnemo_read_session description lacks %q", phrase)
		}
	}
	if !strings.Contains(compacted, "latest mnemo") {
		t.Error("mnemo_compacted_session description lacks the latest-mnemo example")
	}
}

func TestSessionSchemaAcceptsEitherName(t *testing.T) {
	for _, tool := range Definitions() {
		if tool.Name != "mnemo_read_session" && tool.Name != "mnemo_compacted_session" {
			continue
		}
		for _, required := range tool.InputSchema.Required {
			if required == "session_id" || required == "session" {
				t.Errorf("%s requires %s, rejecting calls using only its alias", tool.Name, required)
			}
		}
		for _, name := range []string{"session_id", "session"} {
			property, ok := tool.InputSchema.Properties[name].(map[string]any)
			if !ok || property["type"] != "string" {
				t.Errorf("%s: %s must remain a string property", tool.Name, name)
			}
		}
	}
}

func TestLegacySessionReadWithoutMetadata(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "db.sqlite")
	s, err := store.New(path, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.AwaitStartup()
	db, err := sql.Open(store.SQLiteDriverName, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO messages (session_id, project, role, type, text, timestamp)
		VALUES ('legacy-no-metadata', 'fixture', 'user', 'text', 'tinybody', '2026-11-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(func(string) (store.Backend, error) { return s, nil })
	for _, tool := range []string{"mnemo_read_session", "mnemo_compacted_session"} {
		for _, ref := range []string{"legacy-no-metadata", "legacy-no-meta"} {
			out, bad, err := h.Call(context.Background(), CallContext{}, tool, map[string]any{"session_id": ref})
			if err != nil || bad || !strings.Contains(out, "tinybody") {
				t.Fatalf("legacy %s read without optional metadata: %q, bad=%v err=%v", tool, out, bad, err)
			}
		}
	}
}
