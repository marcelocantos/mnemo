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

// evidenceSource is the judged rebuild.
type evidenceSource struct {
	byPath map[string][]replay.Evidence
}

func loadEvidence(db *sql.DB, since, until time.Time, cases []evalCase) (*evidenceSource, error) {
	seen := map[string]bool{}
	var paths []string
	for _, c := range cases {
		if !seen[c.Abs] {
			seen[c.Abs] = true
			paths = append(paths, c.Abs)
		}
	}
	byPath, err := replay.NewDB(db).CollectEvidence(replay.EvidenceScope{Since: &since, Until: &until, Paths: paths})
	if err != nil {
		return nil, err
	}
	return &evidenceSource{byPath: byPath}, nil
}

func (s *evidenceSource) rebuild(c evalCase, mode, dir string) evalResult {
	var r evalResult
	start, end := parseTime(c.Start), parseTime(c.End)
	var evs []replay.Evidence
	if mode == "seeded" && c.BaseFile != "" {
		body, err := os.ReadFile(c.BaseFile)
		if err != nil {
			r.Err = err.Error()
			return r
		}
		evs = append(evs, replay.SeedEvidence(c.Abs, body, start, "eval base"))
	}
	r.Kinds = map[string]int{}
	for _, e := range s.byPath[c.Abs] {
		if e.Requested.After(end) {
			continue
		}
		if mode == "seeded" && !start.IsZero() && !e.Time.After(start) {
			continue
		}
		evs = append(evs, e)
		r.Kinds[string(e.Kind)]++
	}
	r.Ops = len(evs)
	res := replay.Rebuild(c.Abs, evs)
	r.Verdict = string(res.Verdict)
	r.Reasons = res.Reasons
	r.Applied = res.DeltasApplied
	r.Base = res.Base
	if len(r.Reasons) > 6 {
		r.Reasons = r.Reasons[:6]
	}
	if res.Content != nil {
		out := filepath.Join(dir, "out")
		if err := os.WriteFile(out, res.Content, 0o644); err != nil {
			r.Err = err.Error()
			return r
		}
		r.Produced, r.OutFile = true, out
	}
	return r
}
