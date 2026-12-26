// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/diag"
	"github.com/marcelocantos/mnemo/internal/filesnap"
	"github.com/marcelocantos/mnemo/internal/store"
	"github.com/marcelocantos/mnemo/internal/storetest"
)

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

// Turning backups off must not turn off the only worker that truncates
// the write-ahead log.
func TestWALMaintenanceRunsWithBackupsOff(t *testing.T) {
	projects := t.TempDir()
	cfg := store.Config{Backup: store.BackupConfig{Disabled: true}}
	cfg.Summariser.Disabled = true
	r := NewRegistry(context.Background(), cfg, "")
	defer r.Close()
	e := &userEntry{store: storetest.NewStore(t, projects), homeDir: t.TempDir(), projectDir: projects}
	r.mu.Lock()
	r.stores["u"] = e
	r.mu.Unlock()
	// ForUser starts the workers with the registry's lock held, so none of
	// them may take it on the way.
	started := make(chan struct{})
	go func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.startWorkers("u", projects, e)
		close(started)
	}()
	select {
	case <-started:
	case <-time.After(30 * time.Second):
		t.Fatal("starting the workers deadlocked on the registry's lock")
	}
	running := func() bool {
		buf := make([]byte, 4<<20)
		return strings.Contains(string(buf[:runtime.Stack(buf, true)]), "StartWALMaintenance")
	}
	for end := time.Now().Add(5 * time.Second); !running(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("backups are off and nothing maintains the write-ahead log")
		}
	}
}

// Adding a root to the config of a running daemon starts snapshots, a
// call that arrives through the index is followed to the files a script
// wrote, and removing the root stops them.
func TestReloadStartsAndStopsFileSnapshots(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	home, projects := t.TempDir(), t.TempDir()
	repo := filepath.Join(home, "work", "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	made := filepath.Join(repo, "made.txt")
	if err := os.WriteFile(made, []byte("by a script\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	made, err := filepath.EvalSymlinks(made)
	if err != nil {
		t.Fatal(err)
	}

	s := storetest.NewStore(t, projects)
	r := NewRegistry(context.Background(), store.Config{}, "")
	defer r.Close()
	e := &userEntry{store: s, homeDir: home, projectDir: projects, bgStarted: true}
	r.mu.Lock()
	r.stores["u"] = e
	r.mu.Unlock()

	dir := filepath.Join(t.TempDir(), "snaps")
	report := r.Reload(store.Config{FileSnapshots: store.FileSnapshotsConfig{Roots: []string{"~/work"}, Dir: dir}})
	if !contains(report.Adopted, "file_snapshots") {
		t.Errorf("Adopted = %v, want file_snapshots", report.Adopted)
	}
	health := func() diag.CheckResult {
		w, err := e.fileSnapshots()
		return fileSnapshotsHealth(w, err, home)
	}
	// Following starts at the newest message, so wait until it has begun.
	eventually(t, "store opened", func() bool { return strings.Contains(health().Detail, dir) })
	now := time.Now().UTC().Format(time.RFC3339)
	storetest.WriteJSONL(t, projects, "repo", "s1", []map[string]any{
		storetest.MetaMsg("user", "go", now, repo, "master"),
		{"type": "assistant", "timestamp": now, "message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": "./generate"}}}}},
	})
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the script's file kept", func() bool {
		db, err := filesnap.OpenRead(dir)
		if err != nil {
			return false
		}
		defer db.Close()
		h, err := db.History([]string{made}, time.Time{})
		if err != nil || len(h[made]) == 0 {
			return false
		}
		b, err := h[made][0].Bytes()
		return err == nil && string(b) == "by a script\n"
	})
	if h := health(); h.Severity != diag.OK {
		t.Errorf("health: %+v", h)
	}

	r.Reload(store.Config{})
	if w, _ := e.fileSnapshots(); w != nil {
		t.Error("still running after its root was removed")
	}
	r.Reload(store.Config{FileSnapshots: store.FileSnapshotsConfig{Roots: []string{"~"}}})
	if h := health(); h.Severity == diag.OK || !strings.Contains(h.Detail, "too broad") {
		t.Errorf("a refused root must show in the health check: %+v", h)
	}
}

// A worker stuck on a disk must not hold a config change up, nor the
// shutdown that waits for the same lock. The next one waits its turn.
func TestReloadDoesNotWaitForAStuckWorker(t *testing.T) {
	r := NewRegistry(context.Background(), store.Config{}, "")
	defer r.Close()
	home := t.TempDir()
	stuck := make(chan struct{})
	e := &userEntry{store: storetest.NewStore(t, t.TempDir()), homeDir: home, bgStarted: true, snapDone: stuck, snapCancel: func() {}}
	r.mu.Lock()
	r.stores["u"] = e
	r.mu.Unlock()
	dir := filepath.Join(t.TempDir(), "snaps")
	reloaded := make(chan struct{})
	go func() {
		defer close(reloaded)
		r.Reload(store.Config{FileSnapshots: store.FileSnapshotsConfig{Roots: []string{"~/work"}, Dir: dir}})
	}()
	select {
	case <-reloaded:
	case <-time.After(20 * time.Second):
		t.Fatal("Reload waits for the stuck worker")
	}
	if w, err := e.fileSnapshots(); w == nil || err != nil || w.Status().Dir != "" {
		t.Errorf("the new worker went ahead of the old one: %v %v", w, err)
	}
	close(stuck)
	eventually(t, "the new worker takes over", func() bool {
		w, _ := e.fileSnapshots()
		return w != nil && w.Status().Dir == dir
	})
}

// The doctor speaks of file snapshots, not of the backup code they borrow.
func TestAwayIsNotReportedAsABackupProblem(t *testing.T) {
	r := NewRegistry(context.Background(), store.Config{}, "")
	defer r.Close()
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".mnemo"), 0o700); err != nil {
		t.Fatal(err)
	}
	e := &userEntry{store: storetest.NewStore(t, t.TempDir()), homeDir: home}
	r.startFileSnapshots(e, store.FileSnapshotsConfig{Roots: []string{"~/work"}, Dir: filepath.Join(t.TempDir(), "volume", "snaps")})
	defer r.stopFileSnapshots(e)
	var h diag.CheckResult
	eventually(t, "the fallback in use", func() bool {
		w, err := e.fileSnapshots()
		h = fileSnapshotsHealth(w, err, home)
		return strings.Contains(h.Detail, "fallback")
	})
	if h.Severity == diag.OK || strings.Contains(h.Detail, "backup") {
		t.Errorf("%+v", h)
	}
}
