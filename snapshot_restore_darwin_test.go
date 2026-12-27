// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/filesnap"
	"github.com/marcelocantos/mnemo/internal/store"
	"github.com/marcelocantos/mnemo/internal/storetest"
)

// TestRestoreAfterHomeIsDeleted is the 24 December loss in small: agents
// work in a home folder, mostly through scripts, then the folder is
// deleted with mnemo's own index in it.
//
// The deleting is done by a copy of this test in a sandbox that refuses
// every write outside its own temporary folder, and only after that copy
// has seen a write outside refused.
func TestRestoreAfterHomeIsDeleted(t *testing.T) {
	const inside = "MNEMO_TEST_RESTORE_SANDBOX"
	if len(os.Args) > 3 && os.Args[2] == "--" && os.Args[3] == "replay-files" {
		os.Args = append([]string{os.Args[0]}, os.Args[3:]...)
		main()
		return
	}
	if box := os.Getenv(inside); box != "" {
		loseHomeAndRestore(t, box)
		return
	}
	box, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	profile := fmt.Sprintf(`(version 1)(allow default)(deny file-write*)(allow file-write* (subpath %q) (literal "/dev/null"))`, box)
	cmd := exec.Command("/usr/bin/sandbox-exec", "-p", profile, os.Args[0], "-test.run=^TestRestoreAfterHomeIsDeleted$", "-test.v")
	cmd.Env = append(os.Environ(), inside+"="+box, "TMPDIR="+box, "MNEMO_TEST_CANARY="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "restored exactly") {
		t.Fatalf("%v\n%s", err, out)
	}
}

func loseHomeAndRestore(t *testing.T, box string) {
	canary := os.Getenv("MNEMO_TEST_CANARY")
	if !filepath.IsAbs(canary) {
		t.Fatal("missing sandbox canary directory")
	}
	if probe, err := os.CreateTemp(canary, "outside-the-sandbox"); err == nil {
		probe.Close()
		t.Fatal("the sandbox let a write out; refusing to delete anything")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("could not verify sandbox denial: %v", err)
	}
	home, volume := filepath.Join(box, "home"), filepath.Join(box, "volume")
	repo, projects := filepath.Join(home, "work", "repo"), filepath.Join(home, "projects")
	for _, d := range []string{repo, projects, volume, filepath.Join(home, ".mnemo")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("MNEMO_HOME", home)
	sh := func(script string) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-ec", script)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", script, err, out)
		}
	}
	sh(`git init -q; git config user.email t@example.invalid; git config user.name t
		echo .env > .gitignore; echo base > edited.txt; git add .; git commit -qm base
		echo unpublished > local.txt; git add local.txt
		GIT_COMMITTER_DATE=2020-01-01T00:00:00Z git commit -qm local`)

	s, err := store.New(filepath.Join(home, ".mnemo", "mnemo.db"), projects)
	if err != nil {
		t.Fatal(err)
	}
	snaps := filepath.Join(volume, "snaps")
	cfg, _, err := store.FileSnapshotsConfig{Roots: []string{"~/work"}, Dir: snaps}.Resolve(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MinFree = 0
	index, err := store.OpenReadOnly(s.DBPath(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	feed, err := filesnap.NewFeed(context.Background(), index, home)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); filesnap.NewWorker(cfg).Run(ctx, feed.Next) }()

	// What the agent's shell call does, none of it told to anyone.
	sh(`sed -i '' s/base/changed/ edited.txt
		mkdir -p gen; printf 'made\r\n' > gen/made.txt; printf '\377\000bin' > gen/raw.bin
		echo sent > committed.txt; git add committed.txt; git commit -qm work
		echo TOKEN=x > .env; echo k > id_rsa`)
	files := []string{"edited.txt", "gen/made.txt", "gen/raw.bin", "committed.txt", "local.txt"}
	want := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(repo, f))
		if err != nil {
			t.Fatal(err)
		}
		want[f] = string(b)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	storetest.WriteJSONL(t, projects, "repo", "s1", []map[string]any{
		storetest.MetaMsg("user", "go", now, repo, "master"),
		{"type": "assistant", "timestamp": now, "message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": "./generate"}}}}},
	})
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	kept := func() int {
		db, err := filesnap.OpenRead(snaps)
		if err != nil {
			return 0
		}
		defer db.Close()
		u, err := db.Usage()
		if err != nil {
			return 0
		}
		return u.Files
	}
	for end := time.Now().Add(time.Minute); kept() < len(files) && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
	}
	stop()
	<-done
	index.Close()
	s.Close()

	if !filesnap.Within(home, box) || home == box {
		t.Fatalf("%s is not inside the sandbox", home)
	}
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}

	out := filepath.Join(volume, "restored")
	cmd := exec.Command(os.Args[0], "-test.run=^TestRestoreAfterHomeIsDeleted$", "--", "replay-files",
		"--since", time.Now().Add(-time.Hour).UTC().Format(time.RFC3339), "--snapshots", snaps, "--out", out)
	report, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, report)
	}
	found := map[string]string{}
	err = filepath.WalkDir(out, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if _, rel, ok := strings.Cut(p, filepath.Join("work", "repo")+"/"); ok {
				b, err := os.ReadFile(p)
				found[rel] = string(b)
				return err
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for f, body := range want {
		if found[f] != body {
			t.Errorf("%s came back as %q, want %q", f, found[f], body)
		}
	}
	for f := range found {
		if strings.Contains(f, ".env") || strings.Contains(f, "id_rsa") {
			t.Errorf("a secret was kept: %s", f)
		}
	}
	if t.Failed() {
		t.Logf("%s", report)
		return
	}
	t.Logf("%d files restored exactly\n%s", len(want), report)
}
