// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/store/fswatch"
)

// TestSafetyPollNoticesNewGrownAndRemoved locks the set of files one
// safetyPoll tick reports. A new transcript and a grown transcript are
// queued; a file removed from disk is examined and not queued (stat
// fails closed); a path dropped from the offset map is not queued even
// if its file then grows.
func TestSafetyPollNoticesNewGrownAndRemoved(t *testing.T) {
	dir := t.TempDir()
	newPath := filepath.Join(dir, "new.jsonl")
	grownPath := filepath.Join(dir, "grown.jsonl")
	removedPath := filepath.Join(dir, "removed.jsonl")
	heldPath := filepath.Join(dir, "held.jsonl")
	otherPath := filepath.Join(dir, "notes.md")

	line := "{\"n\":1}\n"
	for _, p := range []string{newPath, grownPath, removedPath, heldPath, otherPath} {
		writeLines(t, p, line)
	}
	grownBefore := fileSize(t, grownPath)
	removedBefore := fileSize(t, removedPath)
	heldBefore := fileSize(t, heldPath)
	writeLines(t, grownPath, line+line)
	if fileSize(t, grownPath) <= grownBefore {
		t.Fatal("grown fixture did not grow")
	}
	if err := os.Remove(removedPath); err != nil {
		t.Fatal(err)
	}

	s := &Store{offsets: map[string]int64{
		newPath:     0,
		grownPath:   grownBefore,
		removedPath: removedBefore,
		heldPath:    heldBefore,
		otherPath:   0,
	}}
	poller := fswatch.NewPollTracker(time.Minute, 8)
	got := safetyPollPaths(s, poller)

	if !containsPath(got, newPath) {
		t.Fatalf("new file not queued: %v", got)
	}
	if !containsPath(got, grownPath) {
		t.Fatalf("grown file not queued: %v", got)
	}
	if containsPath(got, removedPath) {
		t.Fatalf("removed file was queued: %v", got)
	}
	if !poller.Stated(removedPath) {
		t.Fatal("removed file was not examined")
	}
	if containsPath(got, heldPath) {
		t.Fatalf("caught-up file was queued: %v", got)
	}
	if containsPath(got, otherPath) || poller.Stated(otherPath) {
		t.Fatalf("non-transcript was examined: queued=%v stated=%v", got, poller.Stated(otherPath))
	}

	// Drop held from the offset map and grow it. A stale copy of the
	// old map would still see the previous cursor and queue the path.
	delete(s.offsets, heldPath)
	writeLines(t, heldPath, line+line)
	got = safetyPollPaths(s, poller)
	if containsPath(got, heldPath) {
		t.Fatalf("path removed from offsets was queued: %v", got)
	}
}

// TestSafetyPollKeepsStatBudget is the 500-path cap. One tick of a
// large offset map stats DefaultPollMaxPerTick paths, not the corpus.
func TestSafetyPollKeepsStatBudget(t *testing.T) {
	const paths = 2000
	s := &Store{offsets: make(map[string]int64, paths)}
	for i := range paths {
		s.offsets[fmt.Sprintf("/no/such/t296/budget-%04d.jsonl", i)] = 1
	}
	poller := fswatch.NewPollTracker(time.Minute, 0)
	s.safetyPoll(poller, func(string) {})
	if n := poller.StatCallCount(); n != fswatch.DefaultPollMaxPerTick {
		t.Fatalf("stats = %d, want %d", n, fswatch.DefaultPollMaxPerTick)
	}
}

// TestSafetyPollTickDoesNotAllocatePathMap fails when one steady tick
// allocates storage that follows the offset map (🎯T296). Bytes, not
// just the allocation count: the copy is one large map object.
func TestSafetyPollTickDoesNotAllocatePathMap(t *testing.T) {
	small := measureSafetyPollTick(t, 64)
	large := measureSafetyPollTick(t, 8192)
	t.Logf("safetyPoll tick: 64 paths %d B/tick %.2f allocs; 8192 paths %d B/tick %.2f allocs",
		small.bytes, small.allocs, large.bytes, large.allocs)
	// Steady tick overhead (retry map, candidate slices, one stat) does
	// not follow the corpus. A copied path map of 8192 entries is far
	// past this slack; allocator noise is not.
	const slack = 48 << 10
	if large.bytes > small.bytes+slack {
		t.Fatalf("tick allocates a path map: 64 paths %d B/tick (%.2f allocs), 8192 paths %d B/tick (%.2f allocs)",
			small.bytes, small.allocs, large.bytes, large.allocs)
	}
}

type pollTickCost struct {
	bytes  uint64
	allocs float64
}

// measureSafetyPollTick warms one tick (ring build and, after 🎯T296,
// the reused map), then measures steady ticks that do not wrap the ring.
func measureSafetyPollTick(t *testing.T, paths int) pollTickCost {
	t.Helper()
	s := &Store{offsets: make(map[string]int64, paths+1)}
	for i := range paths {
		s.offsets[fmt.Sprintf("/no/such/t296/session-%05d.jsonl", i)] = 128
	}
	s.offsets["/no/such/t296/note.md"] = 1
	// One stat per tick, so stat errors stay O(1) and the path-map copy
	// is what scales. The ring wraps only after `paths` ticks.
	poller := fswatch.NewPollTracker(time.Minute, 1)
	const runs = 20
	s.safetyPoll(poller, func(string) {})

	allocs := testing.AllocsPerRun(runs, func() {
		s.safetyPoll(poller, func(string) {})
	})

	prev := runtime.GOMAXPROCS(1)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range runs {
		s.safetyPoll(poller, func(string) {})
	}
	runtime.ReadMemStats(&after)
	runtime.GOMAXPROCS(prev)

	// warmup + AllocsPerRun's own warmup + 2*runs must stay inside one
	// ring cycle, or a rebuild allocates the key slice and hides the gap.
	ticks := 2 + 2*runs
	if ticks >= paths {
		t.Fatalf("measurement wrapped the ring: %d ticks, %d paths", ticks, paths)
	}
	return pollTickCost{
		bytes:  (after.TotalAlloc - before.TotalAlloc) / uint64(runs),
		allocs: allocs,
	}
}

func safetyPollPaths(s *Store, poller *fswatch.PollTracker) []string {
	var got []string
	s.safetyPoll(poller, func(p string) { got = append(got, p) })
	return got
}

func containsPath(paths []string, want string) bool {
	for _, p := range paths {
		if p == want {
			return true
		}
	}
	return false
}

// TestSafetyPollParityWithCopyingPoll pins what a tick notices for the
// cases a snapshot reuse could change (🎯T296 review): a cursor moved
// by ingest between ticks (forward and backward), a file that shrinks,
// a same-size replacement, a rename, and a transcript that appears and
// disappears between ticks. The expectations are those of the
// per-tick-copy implementation this replaced.
func TestSafetyPollParityWithCopyingPoll(t *testing.T) {
	dir := t.TempDir()
	line := "{\"n\":1}\n"
	// Each tick must stat every path, so the budget covers them all.
	newPoller := func() *fswatch.PollTracker { return fswatch.NewPollTracker(time.Minute, 64) }
	tick := func(s *Store, p *fswatch.PollTracker) []string { return safetyPollPaths(s, p) }

	t.Run("cursor advanced by ingest between ticks", func(t *testing.T) {
		p := filepath.Join(dir, "adv.jsonl")
		writeLines(t, p, line+line)
		s := &Store{offsets: map[string]int64{p: 0}}
		poller := newPoller()
		if got := tick(s, poller); !containsPath(got, p) {
			t.Fatalf("behind file not queued: %v", got)
		}
		s.mu.Lock()
		s.offsets[p] = fileSize(t, p)
		s.mu.Unlock()
		if got := tick(s, poller); containsPath(got, p) {
			t.Fatalf("caught-up file queued from a stale cursor: %v", got)
		}
	})

	t.Run("cursor moved backwards", func(t *testing.T) {
		p := filepath.Join(dir, "back.jsonl")
		writeLines(t, p, line+line)
		s := &Store{offsets: map[string]int64{p: fileSize(t, p)}}
		poller := newPoller()
		if got := tick(s, poller); containsPath(got, p) {
			t.Fatalf("caught-up file queued: %v", got)
		}
		s.mu.Lock()
		s.offsets[p] = 0
		s.mu.Unlock()
		if got := tick(s, poller); !containsPath(got, p) {
			t.Fatalf("file behind a reset cursor not queued: %v", got)
		}
	})

	t.Run("shrunk file is not queued by the poll", func(t *testing.T) {
		p := filepath.Join(dir, "shrunk.jsonl")
		writeLines(t, p, line+line)
		s := &Store{offsets: map[string]int64{p: fileSize(t, p)}}
		poller := newPoller()
		writeLines(t, p, line)
		if got := tick(s, poller); containsPath(got, p) {
			t.Fatalf("shrunk file queued: %v", got)
		}
	})

	t.Run("same-size replacement with new mtime is not queued", func(t *testing.T) {
		p := filepath.Join(dir, "same.jsonl")
		writeLines(t, p, line)
		s := &Store{offsets: map[string]int64{p: fileSize(t, p)}}
		poller := newPoller()
		repl := filepath.Join(dir, "same.new")
		writeLines(t, repl, "{\"n\":2}\n")
		future := time.Now().Add(time.Hour)
		if err := os.Chtimes(repl, future, future); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(repl, p); err != nil {
			t.Fatal(err)
		}
		if got := tick(s, poller); containsPath(got, p) {
			t.Fatalf("same-size replacement queued: %v", got)
		}
	})

	t.Run("rename moves interest to the new path only once it has a cursor", func(t *testing.T) {
		oldP := filepath.Join(dir, "ren-old.jsonl")
		newP := filepath.Join(dir, "ren-new.jsonl")
		writeLines(t, oldP, line+line)
		s := &Store{offsets: map[string]int64{oldP: 0}}
		poller := newPoller()
		if got := tick(s, poller); !containsPath(got, oldP) {
			t.Fatalf("old path not queued: %v", got)
		}
		if err := os.Rename(oldP, newP); err != nil {
			t.Fatal(err)
		}
		if got := tick(s, poller); containsPath(got, oldP) || containsPath(got, newP) {
			t.Fatalf("renamed file queued without a cursor (old=%s new=%s): %v", oldP, newP, got)
		}
		// The tracker rebuilds its rotation ring when the key count
		// changes (a same-size swap waits for its 5 minute rebuild), so
		// the rename also adds a second transcript, as a live daemon would.
		s.mu.Lock()
		delete(s.offsets, oldP)
		s.offsets[newP] = 0
		s.offsets[filepath.Join(dir, "ren-other.jsonl")] = 0
		s.mu.Unlock()
		if got := tick(s, poller); !containsPath(got, newP) {
			t.Fatalf("new path not queued: %v", got)
		}
	})

	t.Run("appears and disappears between ticks", func(t *testing.T) {
		p := filepath.Join(dir, "blink.jsonl")
		writeLines(t, p, line+line)
		s := &Store{offsets: map[string]int64{}}
		poller := newPoller()
		if got := tick(s, poller); containsPath(got, p) {
			t.Fatalf("unknown path queued: %v", got)
		}
		s.mu.Lock()
		s.offsets[p] = 0
		s.mu.Unlock()
		if got := tick(s, poller); !containsPath(got, p) {
			t.Fatalf("appeared path not queued: %v", got)
		}
		s.mu.Lock()
		delete(s.offsets, p)
		s.mu.Unlock()
		// The tracker keeps a path it already queued in its incomplete
		// set, so only a fresh tracker shows the snapshot itself.
		if got := tick(s, newPoller()); containsPath(got, p) {
			t.Fatalf("disappeared path still queued: %v", got)
		}
	})
}
