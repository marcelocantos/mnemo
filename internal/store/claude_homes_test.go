// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestResolvedClaudeHomes(t *testing.T) {
	home := "/Users/alice"
	cfg := Config{
		ClaudeHomes: []string{
			"~/.claude_canticode",
			"~/.claude", // duplicates default — must not appear twice
			"/Users/alice/.claude_canticode/",
			" /opt/claude-alt ",
			"",
		},
	}
	got := cfg.ResolvedClaudeHomes(home)
	want := []string{
		filepath.Join(home, ".claude"),
		filepath.Join(home, ".claude_canticode"),
		filepath.Clean("/opt/claude-alt"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ResolvedClaudeHomes = %v, want %v", got, want)
	}
}

func TestClaudeHomeAccountEmail(t *testing.T) {
	userHome := t.TempDir()
	defaultHome := filepath.Join(userHome, ".claude")
	bizHome := filepath.Join(userHome, ".claude_canticode")
	noEmailHome := filepath.Join(userHome, ".claude_empty")
	for _, d := range []string{defaultHome, bizHome, noEmailHome} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Default ~/.claude layout: ~/.claude/.claude.json lacks oauthAccount,
	// while sibling ~/.claude.json carries oauthAccount.emailAddress.
	if err := os.WriteFile(filepath.Join(defaultHome, ".claude.json"), []byte(`{"userID":"abc"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userHome, ".claude.json"),
		[]byte(`{"oauthAccount":{"emailAddress":"personal@example.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// CLAUDE_CONFIG_DIR layout: <home>/.claude.json carries oauthAccount directly.
	if err := os.WriteFile(filepath.Join(bizHome, ".claude.json"),
		[]byte(`{"oauthAccount":{"emailAddress":"biz@canticode.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Malformed JSON degrades cleanly to "".
	if err := os.WriteFile(filepath.Join(noEmailHome, ".claude.json"), []byte(`{not-json`), 0o600); err != nil {
		t.Fatal(err)
	}

	if got := ClaudeHomeAccountEmail(defaultHome); got != "personal@example.com" {
		t.Errorf("defaultHome email = %q, want personal@example.com", got)
	}
	if got := ClaudeHomeAccountEmail(bizHome); got != "biz@canticode.com" {
		t.Errorf("bizHome email = %q, want biz@canticode.com", got)
	}
	if got := ClaudeHomeAccountEmail(noEmailHome); got != "" {
		t.Errorf("noEmailHome email = %q, want empty", got)
	}
}

func TestMultiClaudeHomesIngestAndProvenance(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)

	defaultHome := filepath.Join(userHome, ".claude")
	bizHome := filepath.Join(userHome, ".claude_canticode")
	extraDir := filepath.Join(t.TempDir(), "remote-projects")

	for _, d := range []string{
		filepath.Join(defaultHome, "projects", "-work-personal", "memory"),
		filepath.Join(defaultHome, "skills", "personal-skill"),
		filepath.Join(defaultHome, "skills", ".trash"),
		filepath.Join(bizHome, "projects", "-work-canticode", "memory"),
		filepath.Join(bizHome, "skills", "synced", "bucket1", "biz-skill"),
		extraDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Credentials/profile files for both homes.
	if err := os.WriteFile(filepath.Join(userHome, ".claude.json"),
		[]byte(`{"oauthAccount":{"emailAddress":"personal@example.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bizHome, ".claude.json"),
		[]byte(`{"oauthAccount":{"emailAddress":"biz@canticode.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Transcripts in personal home, business home, and extra_project_dirs.
	writeJSONL(t, filepath.Join(defaultHome, "projects"), "-work-personal", "sess-personal-1", []map[string]any{
		metaMsg("user", "Personal project question about billing", "2026-12-11T10:00:00Z", "/work/personal/app", "main"),
		msg("assistant", "Here is the personal answer.", "2026-12-11T10:00:05Z"),
	})
	writeJSONL(t, filepath.Join(bizHome, "projects"), "-work-canticode", "sess-canticode-1", []map[string]any{
		metaMsg("user", "Canticode business architecture discussion", "2026-12-11T11:00:00Z", "/work/canticode/platform", "feat/multi-home"),
		msg("assistant", "Here is the Canticode answer.", "2026-12-11T11:00:05Z"),
	})
	writeJSONL(t, extraDir, "-remote-box", "sess-remote-1", []map[string]any{
		metaMsg("user", "Remote machine transcript via extra_project_dirs", "2026-12-11T12:00:00Z", "/remote/box/repo", "main"),
		msg("assistant", "Remote answer.", "2026-12-11T12:00:05Z"),
	})

	// Project memory files in both Claude homes.
	if err := os.WriteFile(filepath.Join(defaultHome, "projects", "-work-personal", "memory", "personal_note.md"),
		[]byte("---\nname: personal note\ndescription: Personal memory\ntype: project\n---\nPersonal memory content.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bizHome, "projects", "-work-canticode", "memory", "canticode_note.md"),
		[]byte("---\nname: canticode note\ndescription: Business memory\ntype: project\n---\nCanticode memory content.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Skills in both Claude homes (including nested SKILL.md and ignored .trash).
	if err := os.WriteFile(filepath.Join(defaultHome, "skills", "personal-skill", "SKILL.md"),
		[]byte("---\nname: personal-skill\ndescription: Personal workflow\n---\nPersonal skill body.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultHome, "skills", ".trash", "deleted.md"),
		[]byte("Should be ignored in .trash.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bizHome, "skills", "synced", "bucket1", "biz-skill", "SKILL.md"),
		[]byte("# Business Skill\nCanticode synced skill body.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Global CLAUDE.md in both Claude homes.
	if err := os.WriteFile(filepath.Join(defaultHome, "CLAUDE.md"),
		[]byte("# Personal Global CLAUDE.md\nPersonal preferences.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bizHome, "CLAUDE.md"),
		[]byte("# Canticode Global CLAUDE.md\nBusiness conventions.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := newTestStore(t, filepath.Join(defaultHome, "projects"))
	s.SetClaudeHomes([]string{defaultHome, bizHome})
	s.SetExtraProjectDirs([]string{extraDir})

	if err := s.IngestAll(); err != nil {
		t.Fatalf("IngestAll: %v", err)
	}
	if err := s.IngestMemories(); err != nil {
		t.Fatalf("IngestMemories: %v", err)
	}
	if err := s.IngestSkills(); err != nil {
		t.Fatalf("IngestSkills: %v", err)
	}
	if err := s.IngestClaudeConfigs(); err != nil {
		t.Fatalf("IngestClaudeConfigs: %v", err)
	}

	// 1. Sessions and account provenance.
	sessions, err := s.ListSessions("all", 1, 30, "", "", "")
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	byID := map[string]SessionInfo{}
	for _, si := range sessions {
		byID[si.SessionID] = si
	}
	if len(byID) != 3 {
		t.Fatalf("got %d sessions (%v), want 3", len(byID), byID)
	}

	if got := byID["sess-personal-1"]; got.ClaudeHome != defaultHome || got.AccountEmail != "personal@example.com" {
		t.Errorf("personal session = (%q, %q), want (%q, personal@example.com)", got.ClaudeHome, got.AccountEmail, defaultHome)
	}
	if got := byID["sess-canticode-1"]; got.ClaudeHome != bizHome || got.AccountEmail != "biz@canticode.com" {
		t.Errorf("canticode session = (%q, %q), want (%q, biz@canticode.com)", got.ClaudeHome, got.AccountEmail, bizHome)
	}
	// extra_project_dirs must NOT be stamped with a local Claude home or account.
	if got := byID["sess-remote-1"]; got.ClaudeHome != "" || got.AccountEmail != "" {
		t.Errorf("extra_project_dirs session = (%q, %q), want empty", got.ClaudeHome, got.AccountEmail)
	}

	// 2. Memories from both homes.
	mems, err := s.SearchMemories("", "", "", 20)
	if err != nil {
		t.Fatalf("SearchMemories: %v", err)
	}
	memNames := map[string]bool{}
	for _, m := range mems {
		memNames[m.Name] = true
	}
	if !memNames["personal note"] || !memNames["canticode note"] {
		t.Errorf("memories = %v, want both personal note and canticode note", memNames)
	}

	// 3. Skills from both homes (and .trash excluded).
	skills, err := s.SearchSkills("", 20)
	if err != nil {
		t.Fatalf("SearchSkills: %v", err)
	}
	skillNames := map[string]bool{}
	for _, sk := range skills {
		skillNames[sk.Name] = true
	}
	if !skillNames["personal-skill"] || !skillNames["biz skill"] {
		t.Errorf("skills = %v, want personal-skill and biz skill", skillNames)
	}
	if skillNames["deleted"] {
		t.Errorf(".trash skill was unexpectedly ingested: %v", skillNames)
	}

	// 4. Global CLAUDE.md from both homes without colliding.
	rows, err := s.readDB.Query(`SELECT repo, file_path FROM claude_configs`)
	if err != nil {
		t.Fatalf("query claude_configs: %v", err)
	}
	defer rows.Close()
	cfgByRepo := map[string]string{}
	for rows.Next() {
		var repo, fp string
		if err := rows.Scan(&repo, &fp); err != nil {
			t.Fatal(err)
		}
		cfgByRepo[repo] = fp
	}
	if cfgByRepo["global"] != filepath.Join(defaultHome, "CLAUDE.md") {
		t.Errorf("global CLAUDE.md = %q, want %q", cfgByRepo["global"], filepath.Join(defaultHome, "CLAUDE.md"))
	}
	if cfgByRepo["global:.claude_canticode"] != filepath.Join(bizHome, "CLAUDE.md") {
		t.Errorf("canticode global CLAUDE.md = %q, want %q", cfgByRepo["global:.claude_canticode"], filepath.Join(bizHome, "CLAUDE.md"))
	}
}

func TestRepairSessionSourcesBackfillsClaudeHomeAndEmail(t *testing.T) {
	userHome := t.TempDir()
	defaultHome := filepath.Join(userHome, ".claude")
	bizHome := filepath.Join(userHome, ".claude_canticode")
	if err := os.MkdirAll(filepath.Join(defaultHome, "projects", "-work-a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(bizHome, "projects", "-work-b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(userHome, ".claude.json"),
		[]byte(`{"oauthAccount":{"emailAddress":"personal@example.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bizHome, ".claude.json"),
		[]byte(`{"oauthAccount":{"emailAddress":"biz@canticode.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestStore(t, filepath.Join(defaultHome, "projects"))
	s.SetClaudeHomes([]string{defaultHome, bizHome})

	pPath := filepath.Join(defaultHome, "projects", "-work-a", "old-personal.jsonl")
	bPath := filepath.Join(bizHome, "projects", "-work-b", "old-biz.jsonl")
	for _, row := range []struct{ sid, path string }{
		{"old-personal", pPath},
		{"old-biz", bPath},
	} {
		if _, err := s.writeDB.Exec(`INSERT INTO session_meta (session_id, source) VALUES (?, 'claude')`, row.sid); err != nil {
			t.Fatal(err)
		}
		if _, err := s.writeDB.Exec(`INSERT INTO ingest_state (path, offset) VALUES (?, 10)`, row.path); err != nil {
			t.Fatal(err)
		}
	}

	retagged, removed, err := s.RepairSessionSources()
	if err != nil {
		t.Fatalf("RepairSessionSources: %v", err)
	}
	if retagged != 2 || removed != 0 {
		t.Fatalf("retagged=%d removed=%d, want 2/0", retagged, removed)
	}

	for _, tc := range []struct {
		sid, wantHome, wantEmail string
	}{
		{"old-personal", defaultHome, "personal@example.com"},
		{"old-biz", bizHome, "biz@canticode.com"},
	} {
		var h, e string
		if err := s.readDB.QueryRow(`SELECT claude_home, account_email FROM session_meta WHERE session_id = ?`, tc.sid).Scan(&h, &e); err != nil {
			t.Fatal(err)
		}
		if h != tc.wantHome || e != tc.wantEmail {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", tc.sid, h, e, tc.wantHome, tc.wantEmail)
		}
	}

	// Second run must be idempotent.
	retagged, removed, err = s.RepairSessionSources()
	if err != nil {
		t.Fatal(err)
	}
	if retagged != 0 || removed != 0 {
		t.Errorf("second run changed %d/%d rows; want 0/0", retagged, removed)
	}
}

func TestWatchAdditionalClaudeHome(t *testing.T) {
	userHome := t.TempDir()
	defaultHome := filepath.Join(userHome, ".claude")
	bizHome := filepath.Join(userHome, ".claude_canticode")
	for _, d := range []string{
		filepath.Join(defaultHome, "projects"),
		filepath.Join(defaultHome, "skills"),
		filepath.Join(bizHome, "projects", "-work-live", "memory"),
		filepath.Join(bizHome, "skills", "live-skill"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bizHome, ".claude.json"),
		[]byte(`{"oauthAccount":{"emailAddress":"biz@canticode.com"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	s := newTestStore(t, filepath.Join(defaultHome, "projects"))
	s.SetClaudeHomes([]string{defaultHome, bizHome})

	// This is a deadlock bound, not a latency assertion. FSEvents gives no
	// delivery time: on 2026-12-25, with fseventsd saturated (load average
	// 139), a raw stream that had already delivered one event took 13 s
	// for the next create and lost another outright.
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	watchDone := make(chan error, 1)
	go func() { watchDone <- s.Watch(ctx) }()
	await := func(message string, ready func() bool) {
		t.Helper()
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for !ready() {
			select {
			case <-tick.C:
			case <-ctx.Done():
				t.Fatalf("%s (watch telemetry: %+v)", message, s.WatchTelemetrySnapshot())
			}
		}
	}
	await("watcher did not start", func() bool { return s.WatchTelemetrySnapshot().Running })

	// Write a transcript, a memory, and a skill into the additional Claude home.
	live := []string{
		writeJSONL(t, filepath.Join(bizHome, "projects"), "-work-live", "live-biz-sess", []map[string]any{
			metaMsg("user", "Live watched business transcript", "2026-12-11T13:00:00Z", "/work/canticode/live", "main"),
			msg("assistant", "Watched reply.", "2026-12-11T13:00:02Z"),
		}),
		filepath.Join(bizHome, "projects", "-work-live", "memory", "live_mem.md"),
		filepath.Join(bizHome, "skills", "live-skill", "SKILL.md"),
	}
	if err := os.WriteFile(live[1],
		[]byte("---\nname: live biz mem\ndescription: watched\ntype: project\n---\nWatched memory.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(live[2],
		[]byte("---\nname: live-biz-skill\ndescription: watched skill\n---\nSkill body.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Wait until all three arrive via the watcher. A single notification
	// may be late or lost, so keep signalling the files: this tests that
	// the additional home is routed, not one event's delivery. Leave more
	// than Watch's 300ms debounce between signals.
	const signalInterval = time.Second
	nextSignal := time.Now().Add(signalInterval)
	var gotHome, gotEmail string
	var gotMem, gotSkill int
	await("the additional home's files never reached the index", func() bool {
		_ = s.readDB.QueryRow(`SELECT claude_home, account_email FROM session_meta WHERE session_id = 'live-biz-sess'`).Scan(&gotHome, &gotEmail)
		_ = s.readDB.QueryRow(`SELECT COUNT(*) FROM memories WHERE name = 'live biz mem'`).Scan(&gotMem)
		_ = s.readDB.QueryRow(`SELECT COUNT(*) FROM skills WHERE name = 'live-biz-skill'`).Scan(&gotSkill)
		if gotHome == bizHome && gotEmail == "biz@canticode.com" && gotMem == 1 && gotSkill == 1 {
			return true
		}
		if now := time.Now(); !now.Before(nextSignal) {
			for _, p := range live {
				if err := os.Chtimes(p, now, now); err != nil {
					t.Fatal(err)
				}
			}
			nextSignal = now.Add(signalInterval)
		}
		return false
	})
	cancel()
	<-watchDone

	if gotHome != bizHome || gotEmail != "biz@canticode.com" {
		t.Errorf("watched session provenance = (%q, %q), want (%q, biz@canticode.com)", gotHome, gotEmail, bizHome)
	}
	if gotMem != 1 {
		t.Errorf("watched memory count = %d, want 1", gotMem)
	}
	if gotSkill != 1 {
		t.Errorf("watched skill count = %d, want 1", gotSkill)
	}
}
