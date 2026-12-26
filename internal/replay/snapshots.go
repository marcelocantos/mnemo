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
		sort.SliceStable(vs, func(i, j int) bool { return vs[i].ChangedAt.Before(vs[j].ChangedAt) })
	}
	return nil
}

// snapshotEvidence is what the stores say about one path up to until: the
// newest content they hold for it, and anything they saw after that
// without keeping the bytes. Older content cannot matter: a full image
// replaces everything before it.
func snapshotEvidence(path string, vs []filesnap.Version, since, until *time.Time) []Evidence {
	var out []Evidence
	for i := len(vs) - 1; i >= 0; i-- {
		v := vs[i]
		if until != nil && v.ChangedAt.After(*until) {
			continue
		}
		at := v.SeenAt
		if until != nil && at.After(*until) {
			at = *until
		}
		if since != nil && at.Before(*since) {
			break
		}
		// Seq -2 puts a snapshot before a call that finished at the same
		// instant, whose effect it may not show.
		e := Evidence{Time: at, Requested: at, Seq: -2, Path: path, Kind: EvOpaque}
		switch v.State {
		case filesnap.Content:
			body, err := v.Bytes()
			if err != nil {
				e.Origin = "unusable file snapshot: " + err.Error()
				break
			}
			e.Kind, e.Content, e.link, e.Snapshot = EvFull, body, true, true
			e.Origin = "file snapshot (on disk from " + v.ChangedAt.UTC().Format(time.RFC3339) + ")"
		case filesnap.Absent:
			e.Time, e.Requested = v.ChangedAt, v.ChangedAt
			e.Kind, e.Origin = EvMissing, "mnemo found no file on the disk"
		default:
			e.Time, e.Requested = v.ChangedAt, v.ChangedAt
			e.Origin = "the file changed and mnemo kept no copy"
			if v.Reason != "" {
				e.Origin += " (" + v.Reason + ")"
			}
		}
		out = append(out, e)
		if e.link {
			break
		}
	}
	return out
}
