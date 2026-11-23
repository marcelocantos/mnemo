// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package fswatch

import (
	"testing"
	"time"

	"github.com/fsnotify/fsevents"
)

// TestMustScanSubDirsIsDeliveredAsRescan: FSEvents reports dropped events
// with MustScanSubDirs on the directory to rescan. The loop turned that
// into OpWrite on the directory and then filtered it through Interest,
// which accepts only transcript file names, so the request never reached
// the consumer (ingest-invariants-2026-11-22 D12). It must arrive as
// OpRescan, and not be dropped when the channel is full.
func TestMustScanSubDirsIsDeliveredAsRescan(t *testing.T) {
	raw := make(chan []fsevents.Event, 1)
	w := &darwinWatcher{
		cfg:    Config{Mode: ModeTranscript},
		events: make(chan Event, 1),
		errors: make(chan error, 1),
		stop:   make(chan struct{}),
	}
	go w.loop(raw)
	defer close(w.stop)

	dir := "/Users/someone/.claude/projects/-Users-someone-work-repo"
	// A file event fills the one-slot channel first; the rescan behind it
	// must wait for room rather than be dropped.
	raw <- []fsevents.Event{
		{Path: dir + "/session.jsonl", Flags: fsevents.ItemModified},
		{Path: dir, Flags: fsevents.MustScanSubDirs | fsevents.UserDropped},
	}

	var got []Event
	timeout := time.After(2 * time.Second)
collect:
	for len(got) < 2 {
		select {
		case ev := <-w.events:
			got = append(got, ev)
		case <-timeout:
			break collect
		}
	}
	for _, ev := range got {
		if ev.Path == dir && ev.Op.Has(OpRescan) {
			return
		}
	}
	t.Errorf("MustScanSubDirs for %s was not delivered as OpRescan; delivered %+v", dir, got)
}
