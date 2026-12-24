// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Command replay-eval measures how well transcript file replay rebuilds
// files whose true content is known.
//
// It reads a case list (one file at one moment, with the true bytes and
// optionally the bytes at an earlier moment), asks the replay package to
// rebuild each file from mnemo.db, and records what came out. It opens
// the database read-only and writes only under --work.
//
// Two questions per case:
//
//	seeded    the base is supplied (as a backup would); replay only has
//	          to carry it forward through the recorded edits.
//	unseeded  nothing is supplied; replay must find the whole file in
//	          the transcripts.
//
// Scoring against the truth is left to the caller (scripts/replay-eval-score.py)
// so the same outputs can be scored more than one way.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/marcelocantos/mnemo/internal/replay"
)

type evalCase struct {
	ID        string `json:"id"`
	Abs       string `json:"abs"`
	BaseFile  string `json:"base_file"`
	TruthFile string `json:"truth_file"`
	Start     string `json:"start"`
	End       string `json:"end"`
}

type evalResult struct {
	ID       string         `json:"id"`
	Mode     string         `json:"mode"`
	Produced bool           `json:"produced"`
	OutFile  string         `json:"out_file,omitempty"`
	Verdict  string         `json:"verdict"`
	Reasons  []string       `json:"reasons,omitempty"`
	Ops      int            `json:"ops"`
	Applied  int            `json:"applied"`
	Skipped  map[string]int `json:"skipped,omitempty"`
	Keys     int            `json:"keys"`
	Kinds    map[string]int `json:"kinds,omitempty"`
	Base     string         `json:"base,omitempty"`
	Err      string         `json:"err,omitempty"`
}

func main() {
	casesPath := flag.String("cases", "", "case list JSON")
	dbPath := flag.String("db", "", "mnemo.db (default ~/.mnemo/mnemo.db)")
	work := flag.String("work", "", "scratch directory for rebuilt files (must exist, outside any git work tree)")
	out := flag.String("out", "", "results JSON")
	floor := flag.String("floor", "2026-12-01T00:00:00Z", "earliest transcript time to consider")
	engine := flag.String("engine", "evidence", "evidence (judged rebuild) or ops (the op-timeline engine, no judgement)")
	flag.Parse()
	if *casesPath == "" || *work == "" || *out == "" {
		flag.Usage()
		os.Exit(2)
	}
	if *dbPath == "" {
		home, err := os.UserHomeDir()
		must(err)
		*dbPath = filepath.Join(home, ".mnemo", "mnemo.db")
	}
	var cases []evalCase
	raw, err := os.ReadFile(*casesPath)
	must(err)
	must(json.Unmarshal(raw, &cases))

	floorT, err := time.Parse(time.RFC3339, *floor)
	must(err)
	var maxEnd time.Time
	for _, c := range cases {
		if t := parseTime(c.End); t.After(maxEnd) {
			maxEnd = t
		}
	}

	db, err := replay.OpenReadOnly(*dbPath)
	must(err)
	defer db.Close()

	t0 := time.Now()
	var src rebuilder
	switch *engine {
	case "ops":
		src, err = load(db, floorT, maxEnd)
	case "evidence":
		src, err = loadEvidence(db, floorT, maxEnd, cases)
	default:
		err = fmt.Errorf("unknown engine %q", *engine)
	}
	must(err)
	fmt.Fprintf(os.Stderr, "loaded evidence for %s..%s in %s\n",
		floorT.Format(time.RFC3339), maxEnd.Format(time.RFC3339), time.Since(t0).Round(time.Second))

	var results []evalResult
	for _, c := range cases {
		for _, mode := range []string{"seeded", "unseeded"} {
			dir := filepath.Join(*work, c.ID+"-"+mode)
			must(os.MkdirAll(dir, 0o755))
			r := src.rebuild(c, mode, dir)
			r.ID, r.Mode = c.ID, mode
			results = append(results, r)
		}
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].ID < results[j].ID })
	enc, err := json.MarshalIndent(results, "", " ")
	must(err)
	must(os.WriteFile(*out, enc, 0o644))
	fmt.Fprintf(os.Stderr, "%d results -> %s\n", len(results), *out)
}

type rebuilder interface {
	rebuild(c evalCase, mode, dir string) evalResult
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	must(err)
	return t
}

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "replay-eval:", err)
		os.Exit(1)
	}
}
