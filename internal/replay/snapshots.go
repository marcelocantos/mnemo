// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"path/filepath"
	"sort"
	"time"

	"github.com/marcelocantos/mnemo/internal/filesnap"
)

// Snapshots are the one kind of evidence that does not come from a
// transcript: mnemo read the bytes from the disk (internal/filesnap). A
// snapshot holds over an interval, from the disk's own change time to the
// last scan that found the file unchanged, so it can answer for any moment
// in between, including one before the bytes were read.

// SnapshotTimeline is a timeline of snapshots alone, for when the index
// was lost with everything else. Nothing then says what ran after a
// snapshot, so none is called complete.
func SnapshotTimeline(scope EvidenceScope) (map[string][]Evidence, error) {
	t := &Timeline{Paths: map[string][]Evidence{}, until: scope.Until}
	if err := t.addSnapshots(scope); err != nil {
		return nil, err
	}
	for p := range t.snaps {
		evs := t.Window(p, scope.Since, scope.Until)
		if len(evs) == 0 {
			continue
		}
		end := evs[len(evs)-1]
		t.Paths[p] = append(evs, Evidence{Time: end.Time, Requested: end.Time, Path: p, Kind: EvOpaque,
			Origin: "no transcript index was read, so later changes are unknown"})
	}
	return t.Paths, nil
}

func (t *Timeline) addSnapshots(scope EvidenceScope) error {
	t.snaps = map[string][]filesnap.Version{}
	var since time.Time
	if scope.Since != nil {
		since = *scope.Since
	}
	for _, db := range scope.Snapshots {
		var paths []string
		for _, p := range scope.Paths {
			paths = append(paths, filepath.Clean(p))
		}
		history, err := db.History(paths, since)
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			// Files a transcript names that did not change in the window.
			var named []string
			for p := range t.Paths {
				if _, ok := history[p]; !ok {
					named = append(named, p)
				}
			}
			if len(named) > 0 {
				more, err := db.History(named, since)
				if err != nil {
					return err
				}
				for p, vs := range more {
					history[p] = vs
				}
			}
		}
		for p, vs := range history {
			t.snaps[p] = append(t.snaps[p], vs...)
		}
	}
	for _, vs := range t.snaps {
		// Both stores can hold the same version, seen until different times.
		sort.SliceStable(vs, func(i, j int) bool {
			if c := vs[i].ChangedAt.Compare(vs[j].ChangedAt); c != 0 {
				return c < 0
			}
			return vs[i].SeenAt.Before(vs[j].SeenAt)
		})
	}
	return nil
}

// snapshotEvidence is what the stores say about one path up to until: the
// content they saw there last, and anything they saw after that without
// keeping the bytes. Older content cannot matter: a full image replaces
// everything before it.
func snapshotEvidence(path string, vs []filesnap.Version, since, until *time.Time) []Evidence {
	// seen is when the state is last known to have held by until.
	seen := func(v filesnap.Version) time.Time {
		if until != nil && v.SeenAt.After(*until) {
			return *until
		}
		return v.SeenAt
	}
	usable := func(v filesnap.Version) bool {
		return (until == nil || !v.ChangedAt.After(*until)) && (since == nil || !seen(v).Before(*since))
	}
	last := -1
	var body []byte
	damaged := map[int]error{}
	for {
		last = -1
		for i, v := range vs {
			if v.State == filesnap.Content && damaged[i] == nil && usable(v) && (last < 0 || !seen(v).Before(seen(vs[last]))) {
				last = i
			}
		}
		if last < 0 {
			break
		}
		var err error
		if body, err = vs[last].Bytes(); err == nil {
			break
		}
		damaged[last] = err // an older one may do
	}
	var out []Evidence
	for i, v := range vs {
		if !usable(v) || v.State == filesnap.Content && i != last && damaged[i] == nil {
			continue
		}
		// Seq -2 puts a snapshot before a call that finished at the same
		// instant, whose effect it may not show, and before a doubt of
		// that instant, which it must not settle.
		e := Evidence{Time: seen(v), Requested: seen(v), Seq: -1, Path: path, Kind: EvOpaque}
		switch v.State {
		case filesnap.Content:
			if err := damaged[i]; err != nil {
				e.Origin = "unusable file snapshot: " + err.Error()
				break
			}
			e.Seq = -2
			e.Kind, e.Content, e.link, e.Snapshot = EvFull, body, true, true
			e.Origin = "file snapshot (on disk from " + v.ChangedAt.UTC().Format(time.RFC3339) + ")"
		case filesnap.Absent:
			e.Kind, e.Origin = EvMissing, "mnemo found no file on the disk"
		default:
			// With the disk's word that nothing changed since ChangedAt,
			// that is when the doubt arose. Without it the file was still
			// unknown at the last look, whatever a call wrote in between.
			if v.Proven {
				e.Time, e.Requested = v.ChangedAt, v.ChangedAt
			}
			e.Origin = "the file changed and mnemo kept no copy"
			if v.Reason != "" {
				e.Origin += " (" + v.Reason + ")"
			}
		}
		if last < 0 || !e.Time.Before(seen(vs[last])) || i == last {
			out = append(out, e)
		}
	}
	return out
}
