// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/store/fswatch"
)

// TestSafetyPollReusedMapDoesNotLeakRemovedPaths churns transcript
// paths in and out of the offset map across many ticks and requires the
// reused poll map to hold exactly the live transcript subset after each
// one. A reuse that only ever added keys would grow for the life of the
// daemon (🎯T296 review).
func TestSafetyPollReusedMapDoesNotLeakRemovedPaths(t *testing.T) {
	s := &Store{offsets: map[string]int64{"/no/such/t296/keep.jsonl": 1, "/no/such/t296/doc.md": 1}}
	poller := fswatch.NewPollTracker(time.Minute, 4)
	for i := range 200 {
		gone := fmt.Sprintf("/no/such/t296/churn-%03d.jsonl", i)
		s.mu.Lock()
		s.offsets[gone] = int64(i)
		s.mu.Unlock()
		s.safetyPoll(poller, func(string) {})
		s.mu.Lock()
		delete(s.offsets, gone)
		// Same-size swap: one transcript out, another in.
		swapped := fmt.Sprintf("/no/such/t296/swap-%03d.jsonl", i)
		s.offsets[swapped] = 7
		s.mu.Unlock()
		s.safetyPoll(poller, func(string) {})
		s.mu.Lock()
		delete(s.offsets, swapped)
		s.mu.Unlock()
	}
	s.safetyPoll(poller, func(string) {})

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pollOffsets) != 1 {
		t.Fatalf("reused map holds %d keys after churn, want 1", len(s.pollOffsets))
	}
	for p := range s.pollOffsets {
		if !strings.HasSuffix(p, "keep.jsonl") {
			t.Fatalf("unexpected key retained: %s", p)
		}
	}
}

// TestSafetyPollRacesWithOffsetWriters runs ticks while other
// goroutines mutate the offset map under s.mu, as ingest does. Run with
// -race: the reused map must only be touched under s.mu or by the
// polling goroutine.
func TestSafetyPollRacesWithOffsetWriters(t *testing.T) {
	s := &Store{offsets: map[string]int64{}}
	poller := fswatch.NewPollTracker(time.Minute, 16)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				p := fmt.Sprintf("/no/such/t296/race-%d-%d.jsonl", w, i%50)
				s.mu.Lock()
				if i%3 == 0 {
					delete(s.offsets, p)
				} else {
					s.offsets[p] = int64(i)
				}
				s.mu.Unlock()
			}
		}()
	}
	for range 300 {
		s.safetyPoll(poller, func(string) {})
	}
	close(stop)
	wg.Wait()
}
