// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package store

import (
	"os"
	"testing"
)

// TestWritePathLens holds ingestCommitInterval at one hour so its WAL
// counts are exact. These two tests cover the shipped commit path that
// hold-off bypasses (🎯T289).
//
// Every checkpoint commit: with the interval at zero the commit check
// passes at every ingestLineCheckInterval lines, whatever the load, so
// the count is deterministic. It is the most a file can commit under the
// shipped code, and it exercises the mid-stream commit machinery
// (cursor write, commitIngest, newWriterState). Recorded in cv job 628:
// 45 commit frames, 965 WAL frames (the loaded shipped run landed on the
// same numbers).
const (
	writePathEveryCheckpointCommits = 45
	writePathEveryCheckpointFrames  = 965
)

func TestWritePathEveryCheckpointCommit(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	run, err := measureWritePathAt(t, home, 0, false, false)
	if err != nil {
		t.Fatal(err)
	}
	commits, frames := run.Total.WALCommits, run.Total.WALFrames
	t.Logf("every-checkpoint commit: wal_commit_frames=%d wal_frames=%d", commits, frames)
	if commits != writePathEveryCheckpointCommits {
		t.Fatalf("WAL commit frames %d, want %d. The count is exact in both directions. Do not widen it.", commits, writePathEveryCheckpointCommits)
	}
	if frames != writePathEveryCheckpointFrames {
		t.Fatalf("WAL frames %d, want %d. The count is exact in both directions. Do not widen it.", frames, writePathEveryCheckpointFrames)
	}
}

// TestWritePathShippedInterval runs the workload with ingestCommitInterval
// untouched (200ms). How many mid-file commits fire depends on load, so
// the counts are a band, not a point: at least the held-off write set
// (one transaction per file) and at most the every-checkpoint ceiling.
// A shipped-path regression larger than the commit overhead leaves the band.
func TestWritePathShippedInterval(t *testing.T) {
	if ingestCommitInterval <= 0 || ingestCommitInterval >= 1000000000 {
		t.Fatalf("ingestCommitInterval = %v, want the shipped sub-second interval", ingestCommitInterval)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	run, err := measureWritePathAt(t, home, shippedCommitInterval, false, false)
	if err != nil {
		t.Fatal(err)
	}
	commits, frames := run.Total.WALCommits, run.Total.WALFrames
	t.Logf("shipped interval %v: wal_commit_frames=%d wal_frames=%d", ingestCommitInterval, commits, frames)
	if commits < writePathCommitExact || commits > writePathEveryCheckpointCommits {
		t.Fatalf("shipped-interval WAL commit frames %d outside [%d, %d]", commits, writePathCommitExact, writePathEveryCheckpointCommits)
	}
	if frames < writePathFrameExact || frames > writePathEveryCheckpointFrames {
		t.Fatalf("shipped-interval WAL frames %d outside [%d, %d]", frames, writePathFrameExact, writePathEveryCheckpointFrames)
	}
}
