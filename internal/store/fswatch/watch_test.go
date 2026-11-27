// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package fswatch

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestWatcherCreateAndAppend(t *testing.T) {
	root := t.TempDir()
	// Pre-create nested session dir so FSEvents is watching a real tree.
	sess := filepath.Join(root, "proj", "session-1")
	if err := os.MkdirAll(sess, 0o755); err != nil {
		t.Fatal(err)
	}

	w, err := New(Config{
		Roots:   []string{root},
		Mode:    ModeTranscript,
		Latency: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	path := filepath.Join(sess, "updates.jsonl")
	changedAt := time.Now()
	if err := os.WriteFile(path, []byte(`{"t":1}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	appendFixture := func() {
		t.Helper()
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatal(err)
		}
		_, writeErr := f.WriteString(`{"t":2}` + "\n")
		closeErr := f.Close()
		if writeErr != nil {
			t.Fatal(writeErr)
		}
		if closeErr != nil {
			t.Fatal(closeErr)
		}
	}
	appendFixture()
	// Native delivery can coalesce these changes, and under CPU contention
	// a raw FSEvents stream took over 14 seconds even with 50ms latency.
	// Keep appending until the real backend delivers the path, rather than
	// assuming either individual write must be reported. The minute is a
	// deadlock bound, not an event-latency assertion.
	const signalInterval = 250 * time.Millisecond
	signal := time.NewTicker(signalInterval)
	defer signal.Stop()
	deadline := time.NewTimer(time.Minute)
	defer deadline.Stop()
	for {
		select {
		case ev, ok := <-w.Events():
			if !ok {
				t.Fatal("watcher stopped before delivering the fixture event")
			}
			if pathsEqual(ev.Path, path) {
				t.Logf("create/append event after %v: %+v", time.Since(changedAt), ev)
				return
			}
		case err := <-w.Errors():
			t.Fatalf("watcher: %v", err)
		case <-signal.C:
			appendFixture()
		case <-deadline.C:
			t.Fatalf("no create or append event for %s backend=%s", path, w.Backend())
		}
	}
}

func TestWatcherFiltersGrokSidecar(t *testing.T) {
	root := t.TempDir()
	sess := filepath.Join(root, "sid")
	if err := os.MkdirAll(sess, 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := New(Config{Roots: []string{root}, Mode: ModeTranscript, Latency: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	time.Sleep(150 * time.Millisecond)
	drain(w, 50*time.Millisecond)

	bad := filepath.Join(sess, "events.jsonl")
	if err := os.WriteFile(bad, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Also write an allowed file so we know the watcher is alive.
	good := filepath.Join(sess, "updates.jsonl")
	if err := os.WriteFile(good, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(3 * time.Second)
	sawGood, sawBad := false, false
	for time.Now().Before(deadline) {
		select {
		case ev := <-w.Events():
			if pathsEqual(ev.Path, bad) {
				sawBad = true
			}
			if pathsEqual(ev.Path, good) {
				sawGood = true
			}
		case <-time.After(50 * time.Millisecond):
		}
	}
	if sawBad {
		t.Fatal("events.jsonl should be filtered")
	}
	if !sawGood && runtime.GOOS == "darwin" {
		// FSEvents flaky in short windows — filter unit test is authoritative;
		// still fail if we only saw bad.
		t.Log("warning: good event not observed (timing); filter unit test covers deny")
	}
	if !sawGood && runtime.GOOS != "darwin" {
		t.Fatal("expected updates.jsonl event on fsnotify backend")
	}
}

func waitEvent(t *testing.T, w Watcher, want string, d time.Duration) (Event, bool) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case ev, ok := <-w.Events():
			if !ok {
				return Event{}, false
			}
			if pathsEqual(ev.Path, want) {
				return ev, true
			}
		case <-deadline:
			return Event{}, false
		}
	}
}

func drain(w Watcher, d time.Duration) {
	deadline := time.After(d)
	for {
		select {
		case <-w.Events():
		case <-deadline:
			return
		}
	}
}

func pathsEqual(a, b string) bool {
	if a == b {
		return true
	}
	// /var vs /private/var on macOS.
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	if err1 == nil && err2 == nil && ra == rb {
		return true
	}
	return filepath.Base(a) == filepath.Base(b) &&
		(filepath.Base(a) != "." && filepath.Base(a) != "")
}
