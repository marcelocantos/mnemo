// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"time"

	"github.com/marcelocantos/mnemo/internal/replay"
)

// source is the op-timeline engine as replay-files drives it.
type source struct {
	db     *sql.DB
	byPath map[string][]replay.Op
}

func load(db *sql.DB, since, until time.Time) (*source, error) {
	ops, _, err := replay.NewDB(db).CollectOps(replay.Scope{Since: &since, Until: &until})
	if err != nil {
		return nil, err
	}
	s := &source{db: db, byPath: map[string][]replay.Op{}}
	for _, op := range ops {
		p := opAbs(op)
		s.byPath[p] = append(s.byPath[p], op)
	}
	return s, nil
}

func opAbs(op replay.Op) string {
	if op.Path == "" {
		return ""
	}
	if filepath.IsAbs(op.Path) || op.CWD == "" {
		return filepath.Clean(op.Path)
	}
	return filepath.Clean(filepath.Join(op.CWD, op.Path))
}

func (s *source) rebuild(c evalCase, mode, dir string) evalResult {
	var r evalResult
	start, end := parseTime(c.Start), parseTime(c.End)
	var ops []replay.Op
	for _, op := range s.byPath[c.Abs] {
		if op.Timestamp.After(end) {
			continue
		}
		if mode == "seeded" && !start.IsZero() && !op.Timestamp.After(start) {
			continue
		}
		ops = append(ops, op)
	}
	r.Ops = len(ops)

	var seeds []replay.Seed
	off := false
	switch {
	case mode == "seeded" && c.BaseFile != "":
		body, err := os.ReadFile(c.BaseFile)
		if err != nil {
			r.Err = err.Error()
			return r
		}
		seeds = []replay.Seed{{AbsPath: c.Abs, Body: body, Source: replay.SeedCLI, Captured: start}}
	case mode == "unseeded":
		// Only what the transcripts hold: no live tree, no git.
		seeds, _ = replay.ResolveSeeds(s.db, ops, replay.SeedConfig{
			UseWorkTree: &off, UseGitCommit: &off, UseGitStash: &off,
			UseRewind: &off, UseFileHist: &off,
		})
	}
	if len(ops) == 0 {
		// replay-files plans nothing for a path with no ops, so a seed
		// alone is never written.
		r.Verdict = "none"
		return r
	}
	report, err := replay.NewEngine(replay.DefaultConfig()).Run(dir, ops, seeds...)
	if err != nil {
		r.Err = err.Error()
		return r
	}
	r.Applied = report.OpsApplied
	r.Skipped = map[string]int{}
	last := ""
	for _, res := range report.Results {
		if res.Outcome == replay.OutcomeApplied && res.FullPath != "" {
			last = res.FullPath
		} else if res.Outcome != replay.OutcomeApplied {
			r.Skipped[res.Reason]++
		}
	}
	r.Keys = len(report.FilesWritten)
	if last == "" {
		for key := range report.FilesWritten {
			if full, err := replay.QuarantinePath(dir, key); err == nil {
				last = full
			}
		}
	}
	if last != "" {
		if _, err := os.Stat(last); err == nil {
			r.Produced, r.OutFile = true, last
		}
	}
	// The engine gives no per-file judgement: a file it wrote is
	// presented as recovered.
	if r.Produced {
		r.Verdict = "unqualified"
	} else {
		r.Verdict = "none"
	}
	return r
}
