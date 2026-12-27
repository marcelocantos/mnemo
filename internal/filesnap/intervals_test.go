// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// What a version may claim: that its bytes were at its path, from
// ChangedAt to SeenAt, all of the time. truth is what really was there.

type stay struct {
	from time.Time // when the change was complete
	body string    // "" for no file
}

type truth struct {
	f     *fixture
	rel   string
	stays []stay
}

// now notes what is at the path from here on. Call it before and after a
// change: before with "?", as in between nothing is certain.
func (tr *truth) now(body string) {
	tr.stays = append(tr.stays, stay{time.Now(), body})
	time.Sleep(2 * time.Millisecond)
}

func (tr *truth) change(body string, how func()) {
	tr.now("?")
	how()
	tr.now(body)
}

func (tr *truth) write(body string) {
	tr.change(body, func() { write(tr.f.t, tr.f.path(tr.rel), body) })
}

// check fails for every version of content that covers a moment at which
// something else was there.
func (tr *truth) check() {
	tr.f.t.Helper()
	for _, v := range tr.f.history(tr.rel) {
		if v.State != Content {
			continue
		}
		b, err := v.Bytes()
		if err != nil {
			tr.f.t.Fatal(err)
		}
		for i, s := range tr.stays {
			end := time.Now()
			if i+1 < len(tr.stays) {
				end = tr.stays[i+1].from
			}
			if s.body != "?" && s.body != string(b) && v.ChangedAt.Before(end) && v.SeenAt.After(s.from) {
				tr.f.t.Errorf("%s: %q is claimed from %s to %s, but %q was there from %s to %s", tr.rel, b,
					v.ChangedAt.Format(time.StampNano), v.SeenAt.Format(time.StampNano), s.body, s.from.Format(time.StampNano), end.Format(time.StampNano))
			}
		}
	}
}

// An editor writes a new file and renames it over the old one, while the
// old one is being read.
func TestReplacedWhileItIsRead(t *testing.T) {
	f := newFixture(t)
	tr := &truth{f: f, rel: "a"}
	tr.write("v0\n")
	calls := 0
	f.s.Now = func() time.Time {
		// The first call is the scan's beginning. After each of the next
		// few something new is there.
		if calls++; calls >= 2 && calls <= 3 {
			body := fmt.Sprintf("v%d\n", calls)
			tr.change(body, func() {
				write(t, f.path("a.tmp"), body)
				move(t, f.path("a.tmp"), f.path("a"))
			})
		}
		return time.Now()
	}
	f.scan()
	tr.check()
	if len(f.history("a")) == 0 {
		t.Error("nothing recorded")
	}
}

// Without a change time from the disk nothing says that the bytes stayed
// between two sightings.
func TestTwoSightingsAreNotAnInterval(t *testing.T) {
	f := newFixture(t)
	f.s.ChangeTime = func(string, os.FileInfo) time.Time { return time.Time{} }
	tr := &truth{f: f, rel: "a"}
	tr.write("A\n")
	f.scan()
	tr.now("A\n")
	tr.write("B\n")
	tr.write("A\n")
	f.scan()
	tr.now("A\n")
	tr.check()

	// A file that stays the same does not fill the store: the first
	// sighting is kept, and the last.
	for range 4 {
		f.scan()
	}
	h := f.history("a")
	if len(h) != 2 || !h[0].ChangedAt.Before(h[1].ChangedAt) || time.Since(h[1].SeenAt) > time.Minute {
		t.Errorf("%d versions: %+v", len(h), h)
	}
	for _, v := range h {
		if v.Proven {
			t.Error("called proven")
		}
	}
}

// Renaming a directory leaves the change times of the files in it alone,
// so those do not say since when the files are at their new path.
func TestADirectoryMovedIntoPlace(t *testing.T) {
	f := newFixture(t)
	tr := &truth{f: f, rel: "gen/x"}
	write(t, f.path("gen.new/x"), "new\n") // older than the old one
	time.Sleep(2 * time.Millisecond)
	tr.write("old\n")
	f.scan()
	tr.now("old\n")
	tr.change("new\n", func() {
		move(t, f.path("gen"), f.path("gen.old"))
		move(t, f.path("gen.new"), f.path("gen"))
	})
	f.scan()
	tr.now("new\n")
	f.want("gen/x", "old new")
	tr.check()

	// And back, between two scans of a worker that has restarted.
	tr.change("old\n", func() {
		move(t, f.path("gen"), f.path("gen.new"))
		move(t, f.path("gen.old"), f.path("gen"))
	})
	f.s = &Scanner{db: f.db, policy: f.s.policy, limits: f.s.limits}
	f.scan()
	tr.now("old\n")
	f.want("gen/x", "old new old")
	tr.check()
}

// Files coming and going in a directory are not the directory moving: the
// ones that stay keep their one version.
func TestABusyDirectoryDoesNotBreakIntervals(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("a"), "a\n")
	f.scan()
	for i := range 3 {
		write(t, f.path(fmt.Sprintf("other%d", i)), "o\n")
		f.scan()
	}
	f.want("a", "a")
}

// A directory becomes a work tree of its own, and a file in it goes over
// to that tree. The new tree's scans say nothing of the file before then.
func TestAFileThatChangesTrees(t *testing.T) {
	f := newFixture(t)
	tr := &truth{f: f, rel: "old.txt"}
	loose := func() {
		t.Helper()
		if _, err := f.s.Scan(context.Background(), tree{path: f.root}, []string{f.path("old.txt")}); err != nil {
			t.Fatal(err)
		}
	}
	tr.write("v1\n")
	loose()
	tr.now("v1\n")
	// Changed, committed long ago and published: the first scan must
	// miss v2 so this still exercises a gap during the change of tree.
	tr.write("v2\n")
	t.Setenv("GIT_COMMITTER_DATE", "2020-01-02T00:00:00Z")
	git(t, f.repo, "commit", "-qam", "two")
	git(t, f.repo, "update-ref", "refs/remotes/origin/master", "HEAD")
	os.Unsetenv("GIT_COMMITTER_DATE")
	f.scan()
	tr.now("v2\n")
	tr.write("v3\n")
	f.scan()
	tr.now("v3\n")
	f.want("old.txt", "v1 v3")
	tr.check()
	// The tree it left goes on, and no longer speaks for it.
	tr.write("v4\n")
	loose()
	tr.now("v4\n")
	tr.check()
	f.scan()
	tr.check()
	f.want("old.txt", "v1 v3 v4")
}

// A file the rules no longer cover is not looked at, so no later scan can
// vouch for it.
func TestAFileExcludedLater(t *testing.T) {
	f := newFixture(t)
	tr := &truth{f: f, rel: "p/a"}
	tr.write("v1\n")
	f.scan()
	tr.now("v1\n")
	f.s.policy.Exclude = []string{f.path("p")}
	tr.write("v2\n")
	f.scan()
	tr.check()
	f.want("p/a", "v1")

	// Covered again and the same as before: the disk says it held.
	f.s.policy.Exclude = nil
	f.scan()
	f.want("p/a", "v1 v2")
	tr.check()
}

// A prune while a scan runs can drop the very rows the scan started from.
func TestPruneDuringAScan(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("a"), "a1\n")
	f.scan()
	write(t, f.path("a"), "a2\n")
	calls := 0
	f.s.Now = func() time.Time {
		if calls++; calls == 2 { // the scan has read what the store holds
			if _, err := f.db.Prune(time.Now().Add(time.Hour), 1); err != nil {
				t.Error(err)
			}
		}
		return time.Now()
	}
	f.scan()
	f.want("a", "a2")
	var orphans int
	if err := f.db.db.QueryRow("SELECT COUNT(*) FROM versions WHERE file NOT IN (SELECT id FROM files)").Scan(&orphans); err != nil || orphans != 0 {
		t.Errorf("%d versions of no file (%v)", orphans, err)
	}
}

func TestTheLogIsCutBack(t *testing.T) {
	f := newFixture(t)
	noise := make([]byte, 1<<20)
	for i := range 24 {
		for j := range noise {
			noise[j] = byte((i + 1) * (j*j>>7 + j*31>>3 + i))
		}
		write(t, f.path(fmt.Sprintf("n%d", i)), string(noise))
	}
	f.scan()
	wal := func() int64 { return mustStat(t, f.db.Path()+"-wal").Size() }
	u, err := f.db.Usage()
	if err != nil {
		t.Fatal(err)
	}
	if pages := mustStat(t, f.db.Path()).Size(); u.Bytes < pages+wal() {
		t.Errorf("usage of %d leaves out the log: %d + %d on disk", u.Bytes, pages, wal())
	}
	if _, err := f.db.Prune(time.Now(), 1); err != nil {
		t.Fatal(err)
	}
	if n := wal(); n != 0 {
		t.Errorf("the log still takes %d bytes after a prune", n)
	}
	var limit int64
	if err := f.db.db.QueryRow("PRAGMA journal_size_limit").Scan(&limit); err != nil || limit != walLimit {
		t.Errorf("log limit %d (%v)", limit, err)
	}
}

// A tree whose scan failed is tried again after its watch has ended.
func TestAFailureIsRetried(t *testing.T) {
	f := newFixture(t)
	w := NewWorker(Config{Dir: filepath.Join(filepath.Dir(f.root), "s2"), Policy: f.s.policy, Limits: f.s.limits})
	now := time.Now()
	w.trees[f.repo] = &watch{tree: tree{f.repo, true}, named: map[string]bool{}, touched: now.Add(-time.Hour),
		ended: now.Add(-15 * time.Minute), err: os.ErrPermission, failed: now.Add(-50 * time.Minute)}
	if len(w.Status().Failing) != 1 {
		t.Error("the failure is not on show")
	}
	e := w.take(now)
	if e == nil {
		t.Fatal("not tried again")
	}
	w.openStore()
	defer w.closeStore(true)
	e = w.trees[f.repo]
	w.resolve()
	w.scan(context.Background(), w.session(), w.take(now))
	if st := w.Status(); len(st.Failing) != 0 || e.err != nil {
		t.Errorf("still failing: %+v", st)
	}
}
