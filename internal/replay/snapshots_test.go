// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay_test

import (
	"crypto/sha256"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/marcelocantos/mnemo/internal/filesnap"
	"github.com/marcelocantos/mnemo/internal/replay"
	"github.com/marcelocantos/mnemo/internal/storetest"
)

// seen is one state mnemo found a file in, from and to the given seconds
// past 08:00.
type seen struct {
	path, state, body string
	from, to          int
}

func at(sec int) time.Time { return time.Date(2026, 12, 24, 8, 0, sec, 0, time.UTC) }

// snapshotStore makes a store holding the given states, oldest first.
func snapshotStore(t *testing.T, states ...seen) *filesnap.DB {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "snaps")
	w, err := filesnap.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, filesnap.DBName))
	if err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO trees (id, path, git) VALUES (1, '/', 1)")
	for _, s := range states {
		exec("INSERT OR IGNORE INTO files (path, tree) VALUES (?, 1)", s.path)
		var blob any
		if s.state == string(filesnap.Content) {
			sum := sha256.Sum256([]byte(s.body))
			exec("INSERT OR IGNORE INTO blobs (sha, size, z) VALUES (?, ?, ?)", sum[:], len(s.body), enc.EncodeAll([]byte(s.body), nil))
			if err := db.QueryRow("SELECT id FROM blobs WHERE sha = ?", sum[:]).Scan(&blob); err != nil {
				t.Fatal(err)
			}
		}
		exec(`INSERT INTO versions (file, state, blob, changed_at, read_at, seen_at)
			SELECT id, ?, ?, ?, ?, ? FROM files WHERE path = ?`, s.state, blob, at(s.from).UnixNano(), at(s.to).UnixNano(), at(s.to).UnixNano(), s.path)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	r, err := filesnap.OpenRead(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

// The transcript below runs, by second: Write f 1-2, make 3-4, Write g
// 5-6, make 7-8. The commands say nothing of what they changed.
func TestSnapshotsAnswerWhatTranscriptsCannot(t *testing.T) {
	dir := t.TempDir()
	f, g := filepath.Join(dir, "f"), filepath.Join(dir, "g")
	tr := newTranscript(dir)
	tr.write(f, "written\n")
	tr.call("Bash", map[string]any{"command": "make"}, nil)
	tr.write(g, "other\n")
	tr.call("Bash", map[string]any{"command": "make"}, nil)
	storetest.WriteJSONL(t, dir, "repo", "s", tr.entries)
	s := storetest.NewStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	db, err := replay.OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	const content, absent, withheld = string(filesnap.Content), string(filesnap.Absent), string(filesnap.Withheld)
	made := seen{f, content, "made\n", 4, 6}
	for _, tc := range []struct {
		name   string
		states []seen
		until  int
		want   replay.Verdict
		body   string
	}{
		{"no snapshot", nil, 60, replay.VerdictPartial, "written\n"},
		// The last call ended at 8 and the file was still the same at 20.
		{"seen after everything", []seen{{f, content, "made\n", 4, 20}}, 60, replay.VerdictComplete, "made\n"},
		// The second make may have changed it again.
		{"a command after the last look", []seen{made}, 60, replay.VerdictSnapshot, "made\n"},
		// Read late, but the disk says the bytes were there at 5.
		{"as of a moment inside the interval", []seen{{f, content, "made\n", 4, 20}}, 5, replay.VerdictComplete, "made\n"},
		// At 3 the file was not yet what the snapshot shows.
		{"as of a moment before the change", []seen{{f, content, "made\n", 4, 20}}, 3, replay.VerdictPartial, "written\n"},
		{"newest of several", []seen{made, {f, content, "made again\n", 8, 20}}, 60, replay.VerdictComplete, "made again\n"},
		{"earlier of several", []seen{made, {f, content, "made again\n", 8, 20}}, 6, replay.VerdictComplete, "made\n"},
		// Deleted or replaced later: the last bytes kept are what a restore
		// is after, and they go out with the time they are good for.
		{"gone since", []seen{made, {f, absent, "", 8, 20}}, 60, replay.VerdictSnapshot, "made\n"},
		{"changed and not kept", []seen{made, {f, withheld, "", 8, 20}}, 60, replay.VerdictSnapshot, "made\n"},
		// U+FFFD in decoded text means lost bytes. Read from the disk it
		// is just a character.
		{"replacement character", []seen{{f, content, "\uFFFD\n", 4, 20}}, 60, replay.VerdictComplete, "\uFFFD\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			since, until := at(0), at(tc.until)
			scope := replay.EvidenceScope{Since: &since, Until: &until, Snapshots: []*filesnap.DB{snapshotStore(t, tc.states...)}}
			got, err := replay.NewDB(db).CollectEvidence(scope)
			if err != nil {
				t.Fatal(err)
			}
			r := replay.Rebuild(f, got[f])
			if r.Verdict != tc.want || string(r.Content) != tc.body {
				t.Errorf("%s %q %v, want %s %q", r.Verdict, r.Content, r.Reasons, tc.want, tc.body)
			}
			if r.Verdict == replay.VerdictSnapshot && !r.AsOf.Equal(at(6)) {
				t.Errorf("as of %s, want the last look at %s", r.AsOf, at(6))
			}
		})
	}

	// A file no call ever named is rebuilt too.
	h := filepath.Join(dir, "by", "make")
	since := at(0)
	got, err := replay.NewDB(db).CollectEvidence(replay.EvidenceScope{Since: &since, Snapshots: []*filesnap.DB{snapshotStore(t, seen{h, content, "h\n", 4, 20})}})
	if err != nil {
		t.Fatal(err)
	}
	if r := replay.Rebuild(h, got[h]); r.Verdict != replay.VerdictComplete || string(r.Content) != "h\n" {
		t.Errorf("unnamed file: %s %q %v", r.Verdict, r.Content, r.Reasons)
	}
}

// An edit made after the last look is applied to the snapshot, and the
// result is not passed off as bytes from the disk.
func TestEditAfterSnapshot(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	tr := newTranscript(dir)
	tr.call("Bash", map[string]any{"command": "make"}, nil)                                 // 1-2
	tr.read(filepath.Join(dir, "g"), "g", 1, 1, 1)                                          // 3-4
	tr.call("Edit", map[string]any{"file_path": f, "old_string": "two", "new_string": "2"}, // 5-6
		map[string]any{"filePath": f, "oldString": "two", "newString": "2", "originalFile": nil, "userModified": false, "replaceAll": false,
			"structuredPatch": []any{map[string]any{"oldStart": 1, "oldLines": 2, "newStart": 1, "newLines": 2, "lines": []any{" one", "-two", "+2"}}}})
	storetest.WriteJSONL(t, dir, "repo", "s", tr.entries)
	s := storetest.NewStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	db, err := replay.OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	since := at(0)
	got, err := replay.NewDB(db).CollectEvidence(replay.EvidenceScope{Since: &since,
		Snapshots: []*filesnap.DB{snapshotStore(t, seen{f, string(filesnap.Content), "one\ntwo\n", 2, 3})}})
	if err != nil {
		t.Fatal(err)
	}
	r := replay.Rebuild(f, got[f])
	if string(r.Content) != "one\n2\n" || r.Verdict != replay.VerdictComplete {
		t.Errorf("%s %q %v", r.Verdict, r.Content, r.Reasons)
	}
}

// With the index lost as well, snapshots still give the bytes back, and
// nothing is claimed about what came after them.
func TestSnapshotsWithoutAnIndex(t *testing.T) {
	const content = string(filesnap.Content)
	store := snapshotStore(t, seen{"/w/a", content, "a1\n", 1, 2}, seen{"/w/a", content, "a2\n", 3, 9}, seen{"/w/old", content, "o\n", 1, 2})
	since, until := at(3), at(30)
	got, err := replay.SnapshotTimeline(replay.EvidenceScope{Since: &since, Until: &until, Snapshots: []*filesnap.DB{store}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Errorf("%d paths, want the one that changed in the window", len(got))
	}
	if r := replay.Rebuild("/w/a", got["/w/a"]); r.Verdict != replay.VerdictSnapshot || string(r.Content) != "a2\n" || !r.AsOf.Equal(at(9)) {
		t.Errorf("%s %q as of %s %v", r.Verdict, r.Content, r.AsOf, r.Reasons)
	}
}

// A file that was gone, or could not be read, at the last look is not
// "complete" because a call wrote it since the first look that found it so.
func TestLaterLooksOutrankTheWriteBetweenThem(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "f")
	tr := newTranscript(dir)
	tr.read(filepath.Join(dir, "g"), "g", 1, 1, 1) // 1-2
	tr.write(f, "written\n")                       // 3-4
	storetest.WriteJSONL(t, dir, "repo", "s", tr.entries)
	s := storetest.NewStore(t, dir)
	if err := s.IngestAll(); err != nil {
		t.Fatal(err)
	}
	db, err := replay.OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	since, until := at(0), at(60)
	for _, tc := range []struct {
		name   string
		states []seen
		want   replay.Verdict
	}{
		{"nothing seen", nil, replay.VerdictComplete},
		{"gone again", []seen{{f, string(filesnap.Absent), "", 2, 20}}, replay.VerdictPartial},
		{"still unreadable", []seen{{f, string(filesnap.Unread), "", 2, 20}}, replay.VerdictPartial},
		{"gone before the write only", []seen{{f, string(filesnap.Absent), "", 1, 2}}, replay.VerdictComplete},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := replay.NewDB(db).CollectEvidence(replay.EvidenceScope{Since: &since, Until: &until,
				Snapshots: []*filesnap.DB{snapshotStore(t, tc.states...)}})
			if err != nil {
				t.Fatal(err)
			}
			if r := replay.Rebuild(f, got[f]); r.Verdict != tc.want || string(r.Content) != "written\n" {
				t.Errorf("%s %q %v, want %s", r.Verdict, r.Content, r.Reasons, tc.want)
			}
		})
	}
}

// Both stores can hold a version from the same change, one of them seen
// for longer. The longer sight counts, whichever store is read first.
func TestTheLongestSightOfAVersionCounts(t *testing.T) {
	const content = string(filesnap.Content)
	short, long := snapshotStore(t, seen{"/w/a", content, "a\n", 3, 5}), snapshotStore(t, seen{"/w/a", content, "a\n", 3, 20})
	for _, stores := range [][]*filesnap.DB{{short, long}, {long, short}} {
		since, until := at(0), at(30)
		got, err := replay.SnapshotTimeline(replay.EvidenceScope{Since: &since, Until: &until, Snapshots: stores})
		if err != nil {
			t.Fatal(err)
		}
		if r := replay.Rebuild("/w/a", got["/w/a"]); !r.AsOf.Equal(at(20)) {
			t.Errorf("as of %s, want %s", r.AsOf, at(20))
		}
	}
}
