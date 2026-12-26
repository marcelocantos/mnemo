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
// Supplied truth files are scored byte for byte and after normalising
// line endings. A false complete verdict makes the run fail.
package main

import (
	"bytes"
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
	Exact     *bool          `json:"exact,omitempty"`
	TextExact *bool          `json:"text_exact,omitempty"`
	ID        string         `json:"id"`
	Mode      string         `json:"mode"`
	Produced  bool           `json:"produced"`
	OutFile   string         `json:"out_file,omitempty"`
	Verdict   string         `json:"verdict"`
	Reasons   []string       `json:"reasons,omitempty"`
	Ops       int            `json:"ops"`
	Applied   int            `json:"applied"`
	Skipped   map[string]int `json:"skipped,omitempty"`
	Keys      int            `json:"keys"`
	Kinds     map[string]int `json:"kinds,omitempty"`
	Base      string         `json:"base,omitempty"`
	Err       string         `json:"err,omitempty"`
}

func main() {
	casesPath := flag.String("cases", "", "case list JSON")
	dbPath := flag.String("db", "", "mnemo.db (default ~/.mnemo/mnemo.db)")
	work := flag.String("work", "", "scratch directory for rebuilt files (must exist, outside any git work tree)")
	out := flag.String("out", "", "results JSON")
	floor := flag.String("floor", "2026-12-01T00:00:00Z", "earliest transcript time to consider")
	engine := flag.String("engine", "evidence", "evidence (judged rebuild) or ops (the op-timeline engine, no judgement)")
	snapDir := flag.String("snapshots", "", "file snapshot store to use as evidence")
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
		if !filepath.IsLocal(c.ID) || c.ID == "." || filepath.Base(c.ID) != c.ID || !filepath.IsAbs(c.Abs) || filepath.Clean(c.Abs) != c.Abs || c.End == "" {
			must(fmt.Errorf("invalid case %q", c.ID))
		}
		if c.BaseFile != "" && (c.Start == "" || parseTime(c.Start).After(parseTime(c.End))) {
			must(fmt.Errorf("invalid base time for %q", c.ID))
		}
		if c.BaseFile != "" && parseTime(c.Start).Before(floorT) {
			floorT = parseTime(c.Start)
		}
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
		src, err = loadEvidence(db, floorT, maxEnd, cases, *snapDir)
	default:
		err = fmt.Errorf("unknown engine %q", *engine)
	}
	must(err)
	fmt.Fprintf(os.Stderr, "loaded evidence for %s..%s in %s\n",
		floorT.Format(time.RFC3339), maxEnd.Format(time.RFC3339), time.Since(t0).Round(time.Second))

	var results []evalResult
	failed := false
	for _, c := range cases {
		for _, mode := range []string{"seeded", "unseeded"} {
			dir := filepath.Join(*work, c.ID+"-"+mode)
			if mode == "seeded" && c.BaseFile == "" {
				continue
			}
			must(os.Mkdir(dir, 0o700))
			r := src.rebuild(c, mode, dir)
			r.ID, r.Mode = c.ID, mode
			if r.Err != "" {
				failed = true
			}
			if r.Produced && c.TruthFile != "" {
				got, err := os.ReadFile(r.OutFile)
				must(err)
				want, err := os.ReadFile(c.TruthFile)
				must(err)
				if !r.score(got, want) {
					failed = true
				}
			}
			results = append(results, r)
		}
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].ID < results[j].ID })
	enc, err := json.MarshalIndent(results, "", " ")
	must(err)
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	must(err)
	_, err = f.Write(enc)
	must(err)
	must(f.Close())
	fmt.Fprintf(os.Stderr, "%d results -> %s\n", len(results), *out)
	if failed {
		must(fmt.Errorf("rebuild errors or incorrect complete verdicts, see results"))
	}
}

func (r *evalResult) score(got, want []byte) bool {
	normalize := func(b []byte) []byte {
		return bytes.ReplaceAll(bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")), []byte("\r"), []byte("\n"))
	}
	exact, textExact := bytes.Equal(got, want), bytes.Equal(normalize(got), normalize(want))
	r.Exact, r.TextExact = &exact, &textExact
	switch replay.Verdict(r.Verdict) {
	case replay.VerdictComplete:
		return exact
	case replay.VerdictCompleteText:
		return textExact
	}
	return true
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
