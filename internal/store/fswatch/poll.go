// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package fswatch

import (
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// DefaultPollMaxPerTick bounds how many paths one poll cycle may stat.
const DefaultPollMaxPerTick = 500

// PollTracker records hot paths and round-robins known offsets so silent
// appends (open/write/close with no tree event) are eventually recovered
// without statting the full cold archive every tick.
//
// Each Candidates call states at most maxPerTick paths, in priority order:
//  1. live paths (caller-supplied)
//  2. recent tree-event paths (NoteEvent)
//  3. previously incomplete (size > offset)
//  4. round-robin sample of remaining keys in Offsets (jsonl preferred)
//
// Cold fully-caught-up paths are only stated when their turn in the rotation
// arrives — O(maxPerTick) stats per tick, not O(|Offsets|) every interval.
type PollTracker struct {
	mu          sync.Mutex
	recent      map[string]time.Time
	incomplete  map[string]struct{}
	recentFor   time.Duration
	maxPerTick  int
	samplePos   int // cursor into cached sorted offset ring
	ring        []string
	ringMapLen  int
	ringBuilt   time.Time
	statCalls   int
	pathsStated map[string]int
}

// NewPollTracker returns a tracker with the given recent window and max paths
// per tick. Zero values use 2 minutes and DefaultPollMaxPerTick.
func NewPollTracker(recentFor time.Duration, maxPerTick int) *PollTracker {
	if recentFor <= 0 {
		recentFor = 2 * time.Minute
	}
	if maxPerTick <= 0 {
		maxPerTick = DefaultPollMaxPerTick
	}
	return &PollTracker{
		recent:      make(map[string]time.Time),
		incomplete:  make(map[string]struct{}),
		recentFor:   recentFor,
		maxPerTick:  maxPerTick,
		pathsStated: make(map[string]int),
	}
}

// NoteEvent marks path as recently active (tree event or successful partial ingest).
func (t *PollTracker) NoteEvent(path string, now time.Time) {
	if path == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.IsZero() {
		now = time.Now()
	}
	t.recent[path] = now
}

// NoteIncomplete records that path was observed with size > offset.
func (t *PollTracker) NoteIncomplete(path string) {
	if path == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.incomplete[path] = struct{}{}
}

// ClearIncomplete drops path from the incomplete set after catch-up.
func (t *PollTracker) ClearIncomplete(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.incomplete, path)
}

// CandidatesArgs is the input to PollTracker.Candidates.
type CandidatesArgs struct {
	// Offsets maps path → last ingested byte offset.
	Offsets map[string]int64
	// Live paths that should always be considered (session still open).
	Live []string
	// Now is the clock (tests inject).
	Now time.Time
	// NeedsIngest checks a path from the hot set or a bounded rotation
	// of Offsets keys. An unknown path has offset zero.
	NeedsIngest func(path string, offset int64) (bool, error)
}

// Candidates returns paths whose probes report more work.
func (t *PollTracker) Candidates(args CandidatesArgs) []string {
	if args.NeedsIngest == nil {
		return nil
	}
	now := args.Now
	if now.IsZero() {
		now = time.Now()
	}

	t.mu.Lock()
	for p, ts := range t.recent {
		if now.Sub(ts) > t.recentFor {
			delete(t.recent, p)
		}
	}
	// Priority hot set: live ∪ recent ∪ incomplete.
	priority := make([]string, 0, len(args.Live)+len(t.recent)+len(t.incomplete))
	seen := make(map[string]struct{})
	addPri := func(p string) {
		if p == "" {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		priority = append(priority, p)
	}
	for _, p := range args.Live {
		addPri(p)
	}
	for p := range t.recent {
		addPri(p)
	}
	for p := range t.incomplete {
		addPri(p)
	}
	max := t.maxPerTick
	samplePos := t.samplePos
	ring := t.ring
	needRebuild := len(ring) == 0 ||
		len(args.Offsets) != t.ringMapLen ||
		samplePos >= len(ring) ||
		now.Sub(t.ringBuilt) >= 5*time.Minute
	t.mu.Unlock()

	if needRebuild && len(args.Offsets) > 0 {
		// Rebuild the sorted rotation ring only when the offset map size
		// changes, a full cycle finishes, or every 5 minutes — never
		// O(N log N) sorting ~100k+ keys on every 5-second tick.
		ring = make([]string, 0, len(args.Offsets))
		for p := range args.Offsets {
			ring = append(ring, p)
		}
		// Single sort: prefer .jsonl first so non-jsonl entries do not
		// starve transcript recovery, then lexicographical order.
		slices.SortFunc(ring, func(a, b string) int {
			aJ := strings.HasSuffix(a, ".jsonl")
			bJ := strings.HasSuffix(b, ".jsonl")
			if aJ != bJ {
				if aJ {
					return -1
				}
				return 1
			}
			return strings.Compare(a, b)
		})
		if samplePos >= len(ring) {
			samplePos = 0
		}
		t.mu.Lock()
		t.ring = ring
		t.ringMapLen = len(args.Offsets)
		t.ringBuilt = now
		t.mu.Unlock()
	}

	toStat := make([]string, 0, max)
	for _, p := range priority {
		if len(toStat) >= max {
			break
		}
		toStat = append(toStat, p)
	}
	if len(ring) > 0 && len(toStat) < max {
		if samplePos >= len(ring) {
			samplePos = 0
		}
		checked := 0
		for len(toStat) < max && checked < len(ring) {
			p := ring[samplePos]
			samplePos++
			checked++
			if samplePos >= len(ring) {
				samplePos = 0
			}
			if _, ok := seen[p]; ok {
				continue
			}
			if _, ok := args.Offsets[p]; !ok {
				continue
			}
			toStat = append(toStat, p)
		}
	}
	t.mu.Lock()
	t.samplePos = samplePos
	t.mu.Unlock()

	out := make([]string, 0, len(toStat))
	for _, p := range toStat {
		t.mu.Lock()
		t.statCalls++
		t.pathsStated[p]++
		t.mu.Unlock()

		needed, err := args.NeedsIngest(p, args.Offsets[p])
		if err != nil {
			t.mu.Lock()
			delete(t.incomplete, p)
			t.mu.Unlock()
			continue
		}
		if needed {
			out = append(out, p)
			t.NoteIncomplete(p)
		} else {
			t.ClearIncomplete(p)
		}
	}
	return out
}

// StatCallCount returns the number of paths probed (tests).
func (t *PollTracker) StatCallCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.statCalls
}

// Stated reports whether path was ever stated (tests).
func (t *PollTracker) Stated(path string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pathsStated[path] > 0
}

// IsJSONL is a small helper for call sites filtering poll candidates.
func IsJSONL(path string) bool {
	return strings.HasSuffix(path, ".jsonl") || strings.HasSuffix(filepath.Base(path), ".jsonl")
}
