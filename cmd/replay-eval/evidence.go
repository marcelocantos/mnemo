// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"time"

	"github.com/marcelocantos/mnemo/internal/filesnap"
	"github.com/marcelocantos/mnemo/internal/replay"
)

// evidenceSource is the judged rebuild.
type evidenceSource struct {
	timeline *replay.Timeline
}

func loadEvidence(db *sql.DB, since, until time.Time, cases []evalCase, snapDir string) (*evidenceSource, error) {
	seen := map[string]bool{}
	var paths []string
	for _, c := range cases {
		if !seen[c.Abs] {
			seen[c.Abs] = true
			paths = append(paths, c.Abs)
		}
	}
	scope := replay.EvidenceScope{Since: &since, Until: &until, Paths: paths}
	if snapDir != "" {
		// Left open: the timeline reads content from it as it is asked.
		snaps, err := filesnap.OpenRead(snapDir)
		if err != nil {
			return nil, err
		}
		scope.Snapshots = []*filesnap.DB{snaps}
	}
	timeline, err := replay.NewDB(db).CollectTimeline(scope)
	if err != nil {
		return nil, err
	}
	return &evidenceSource{timeline: timeline}, nil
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
	var since *time.Time
	if mode == "seeded" && !start.IsZero() {
		since = &start
	}
	for _, e := range s.timeline.Window(c.Abs, since, &end) {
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
		if err := os.WriteFile(out, res.Content, 0o600); err != nil {
			r.Err = err.Error()
			return r
		}
		r.Produced, r.OutFile = true, out
	}
	return r
}
