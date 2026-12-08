// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build writepathlens && darwin

package store

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
)

// TestWritePathLensReport is the three-run measurement the lens doc
// records. It stays behind the writepathlens tag so make test runs the
// one-run gate (TestWritePathLens) and not this probe.
func TestWritePathLensReport(t *testing.T) {
	outPath := os.Getenv("WRITEPATH_OUT")
	if outPath == "" {
		t.Fatal("WRITEPATH_OUT is required")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cal, err := calibrateLogicalWrites(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	report := lensReport{
		Unit:          "jsonl_line",
		TextSessions:  lensTextSessions,
		TextLines:     lensTextSessions * lensTextLines,
		ToolSessions:  lensToolSessions,
		ToolLines:     lensToolSessions * lensToolPairs * 2,
		ToolBodyBytes: lensToolBody,
		Synchronous:   "NORMAL",
		LeftOut:       lensLeftOut,
		Calibration:   cal,
	}
	for i := 0; i < lensRuns; i++ {
		run, err := measureWritePath(t, home, false, false)
		if err != nil {
			t.Fatal(err)
		}
		report.Runs = append(report.Runs, run)
		t.Logf("run %d logical_writes=%d commits=%d wal_frames=%d",
			i, run.Total.LogicalWrites, run.Total.Commits, run.Total.WALFrames)
	}
	attr, err := measureWritePath(t, home, true, false)
	if err != nil {
		t.Fatal(err)
	}
	report.Attribute = attr.Attribute
	mem, err := measureWritePath(t, home, false, true)
	if err != nil {
		t.Fatal(err)
	}
	report.TempMemory = &mem
	buf, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outPath, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	fmt.Printf("WRITEPATH_LENS_JSON\n%s\n", buf)
}
