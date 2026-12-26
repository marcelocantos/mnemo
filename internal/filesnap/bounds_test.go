// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// What a scan may read: never a file that is not, by its real path, under
// a root and outside every excluded directory. The secrets below are
// canaries in the test's own folder.

const canary = "CANARY-SECRET"

func link(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("no links here: %v", err)
	}
}

func move(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

// noCanary fails if any kept content, of any path, holds the canary.
func noCanary(t *testing.T, db *DB) {
	t.Helper()
	all, err := db.History(nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for p, vs := range all {
		for _, v := range vs {
			if v.State != Content {
				continue
			}
			if b, err := v.Bytes(); err != nil || strings.Contains(string(b), canary) {
				t.Errorf("%s: a file outside the rules was kept (%v)", p, err)
			}
		}
	}
}

func TestADirectoryReplacedByALinkIsNotFollowed(t *testing.T) {
	for _, tc := range []struct {
		name, replaced string // the directory that becomes a link
		target         func(f *fixture) string
	}{
		{"directory to outside the roots", "conf", func(f *fixture) string { return filepath.Join(filepath.Dir(f.root), "outside") }},
		{"directory to a credential folder", "conf", func(f *fixture) string { return filepath.Join(f.root, ".ssh") }},
		{"directory to an excluded one", "conf", func(f *fixture) string { return filepath.Join(f.root, "private") }},
		{"directory above", "conf/deep", func(f *fixture) string { return filepath.Join(filepath.Dir(f.root), "outside") }},
		{"the work tree", ".", func(f *fixture) string { return filepath.Join(filepath.Dir(f.root), "outside") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.s.policy.Exclude = []string{filepath.Join(f.root, "private")}
			target := tc.target(f)
			rel := "conf/deep/x"
			write(t, f.path(rel), "mine\n")
			f.scan()
			f.want(rel, "mine")

			below, err := filepath.Rel(filepath.FromSlash(tc.replaced), filepath.FromSlash(rel))
			if err != nil {
				t.Fatal(err)
			}
			write(t, filepath.Join(target, below), canary)
			if tc.replaced == "." {
				git(t, target, "init", "-q")
			}
			move(t, f.path(tc.replaced), filepath.Join(filepath.Dir(f.root), "moved"))
			link(t, target, f.path(tc.replaced))
			if _, err := f.s.Scan(context.Background(), tree{path: f.repo, git: true}, []string{f.path(rel)}); err != nil {
				t.Fatal(err)
			}
			f.want(rel, "mine absent")
			noCanary(t, f.db)
		})
	}
}

// follow runs a worker's own steps over the paths, once.
func follow(t *testing.T, w *Worker, paths ...string) {
	t.Helper()
	w.resolve()
	w.openStore()
	w.Touch(paths, time.Now())
	for {
		e := w.take(time.Now())
		if e == nil {
			break
		}
		w.scan(context.Background(), w.session(), e)
	}
}

// An excluded directory is excluded under every name it has, and so is
// the store itself.
func TestExcludedUnderAnyName(t *testing.T) {
	f := newFixture(t)
	base := filepath.Dir(f.root)
	alias := filepath.Join(base, "alias") // as /tmp is of /private/tmp
	link(t, f.root, alias)
	store := filepath.Join(f.repo, "store") // does not exist yet
	write(t, f.path("private/x"), canary)
	write(t, f.path("ok"), "ok\n")
	w := NewWorker(Config{Dir: filepath.Join(alias, "repo", "store"), Limits: f.s.limits,
		Policy: Policy{Roots: []string{alias}, Exclude: []string{filepath.Join(alias, "repo", "private"), filepath.Join(alias, "repo", "later")}}})
	defer w.closeStore(true)
	follow(t, w, f.path("ok"))
	named := []string{f.path("private/x"), filepath.Join(store, DBName)}
	if _, err := os.Stat(f.path("PRIVATE/x")); err == nil {
		named = append(named, f.path("PRIVATE/x")) // one directory, two spellings
	}
	write(t, f.path("later/x"), canary) // made after the exclusion was resolved
	s := &Scanner{db: w.session().db, policy: w.policy, limits: f.s.limits}
	if _, err := s.Scan(context.Background(), tree{path: f.repo, git: true}, named); err != nil {
		t.Fatal(err)
	}
	noCanary(t, s.db)
	all, err := s.db.History(nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(all[f.path("ok")]) == 0 {
		t.Error("nothing was kept at all")
	}
	for p := range all {
		if Within(p, store) {
			t.Errorf("the store keeps itself: %s", p)
		}
	}
}

// A root that turns out to hold the home folder is refused, and said to
// be, however it is spelled.
func TestARootAroundTheHomeFolderIsRefused(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(base, "users", "me")
	write(t, filepath.Join(home, "mail.txt"), canary)
	write(t, filepath.Join(home, "work", "a"), "a\n")
	aliasHome, aliasUp := filepath.Join(base, "to-home"), filepath.Join(base, "to-users")
	link(t, home, aliasHome)
	link(t, filepath.Dir(home), aliasUp)
	roots := []string{home, filepath.Dir(home), aliasHome, aliasUp}
	if shouting := filepath.Join(base, "USERS"); mayStat(shouting) {
		roots = append(roots, shouting)
	}
	for i, root := range roots {
		w := NewWorker(Config{Dir: filepath.Join(base, "store"+string(rune('0'+i))), Limits: Limits{MaxFile: 1 << 20, MaxNew: 1 << 20},
			Policy: Policy{Home: home, Roots: []string{root, filepath.Join(home, "work")}}})
		follow(t, w, filepath.Join(home, "mail.txt"), filepath.Join(root, "mail.txt"), filepath.Join(home, "work", "a"))
		noCanary(t, w.session().db)
		if st := w.Status(); !strings.Contains(st.Err, "too broad") {
			t.Errorf("%s: nothing said: %+v", root, st)
		}
		if h, err := w.session().db.History([]string{filepath.Join(home, "work", "a")}, time.Time{}); err != nil || len(h) != 1 {
			t.Errorf("%s: the good root beside it is not followed (%v)", root, err)
		}
		w.closeStore(true)
	}
}

// A root that is not there may be a slip in the config. It is mentioned
// before anything is lost by it.
func TestAMissingRootIsMentioned(t *testing.T) {
	f := newFixture(t)
	w := NewWorker(Config{Dir: filepath.Join(filepath.Dir(f.root), "s2"), Policy: Policy{Roots: []string{f.root, f.root + "x"}}})
	w.resolve()
	if st := w.Status(); !strings.Contains(st.Err, f.root+"x") {
		t.Errorf("%+v", st)
	}
}

func mayStat(p string) bool { _, err := os.Stat(p); return err == nil }

// A root that becomes a link after it was resolved is away. It is not
// followed, and its files are not called deleted.
func TestARootReplacedByALinkIsAway(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("a"), "x\n")
	f.scan()
	other := filepath.Join(filepath.Dir(f.root), "other")
	write(t, filepath.Join(other, "repo", "a"), canary)
	git(t, filepath.Join(other, "repo"), "init", "-q")
	move(t, f.root, f.root+".away")
	link(t, other, f.root)
	if _, err := f.s.Scan(context.Background(), tree{path: f.repo, git: true}, nil); err == nil {
		t.Error("scanning under a root that is now a link reported success")
	}
	f.want("a", "x")
}

func TestStoreIsTheOwnersAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no modes here")
	}
	mode := func(p string) os.FileMode {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	// Everything was there before, open to all.
	dir := filepath.Join(t.TempDir(), "store")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{DBName, DBName + "-wal", DBName + "-shm"} {
		write(t, filepath.Join(dir, n), "")
	}
	db, err := Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if m := mode(dir); m != 0o700 {
		t.Errorf("folder is %o", m)
	}
	for _, n := range []string{DBName, DBName + "-wal", DBName + "-shm"} {
		if m := mode(filepath.Join(dir, n)); m != 0o600 {
			t.Errorf("%s is %o", n, m)
		}
	}

	// A folder with someone else's files in it keeps its mode. The
	// store's own files are closed all the same.
	shared := filepath.Join(t.TempDir(), "shared")
	write(t, filepath.Join(shared, "other"), "")
	db2, err := Create(shared)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	if mode(shared) != 0o755 || mode(db2.Path()) != 0o600 || mode(db2.Path()+"-wal") != 0o600 {
		t.Errorf("shared folder %o, store %o, log %o", mode(shared), mode(db2.Path()), mode(db2.Path()+"-wal"))
	}
}

// A file refused for its name is not even opened.
func TestCredentialFilesAreNotOpened(t *testing.T) {
	f := newFixture(t)
	write(t, f.path(".env"), canary)
	if err := os.Chmod(f.path(".env"), 0); err != nil {
		t.Fatal(err)
	}
	f.scan()
	f.want(".env", "withheld")
}

func TestNothingIsWithinNowhere(t *testing.T) {
	if Within("/a", "") || Within("", "") {
		t.Error("an unset directory holds paths")
	}
}

// A work tree can start above the roots. An absent root is away then too,
// and the rest of the tree goes on.
func TestMissingRootInsideATree(t *testing.T) {
	f := newFixture(t)
	one, two := f.path("one"), f.path("two")
	f.s.policy.Roots = []string{one, two}
	write(t, f.path("one/a"), "1\n")
	write(t, f.path("two/b"), "2\n")
	write(t, f.path("neither"), canary)
	f.scan()
	seen := time.Now()
	move(t, one, one+".away")
	write(t, f.path("two/b"), "2b\n")
	if _, err := f.s.Scan(context.Background(), tree{path: f.repo, git: true}, nil); err == nil {
		t.Error("a missing root went unmentioned")
	}
	f.want("one/a", "1")
	f.want("two/b", "2 2b")
	if h := f.history("one/a"); h[0].SeenAt.After(seen) {
		t.Error("a file under the missing root is claimed to be there still")
	}
	noCanary(t, f.db)
}

// Such a tree is picked up again after a restart like any other.
func TestResumeATreeThatStartsAboveTheRoot(t *testing.T) {
	f := newFixture(t)
	f.s.policy.Roots = []string{f.path("in")}
	write(t, f.path("in/a"), "a\n")
	f.scan()
	w := NewWorker(Config{Dir: filepath.Dir(f.db.Path()), Policy: f.s.policy})
	w.resolve()
	w.openStore()
	defer w.closeStore(true)
	w.resume(w.session(), time.Now())
	if w.trees[f.repo] == nil {
		t.Error("forgotten")
	}
}

func TestPipesAndRacesDoNotHang(t *testing.T) {
	f := newFixture(t)
	g := f.s.guard()
	defer g.close()
	write(t, f.path("a"), "a\n")
	fi, _, err := g.look(f.path("a"))
	if err != nil {
		t.Fatal(err)
	}
	// Another file under the name since it was looked at.
	write(t, f.path("b"), canary)
	move(t, f.path("b"), f.path("a"))
	if b, err := g.read(f.path("a"), fi, 100); err == nil {
		t.Errorf("read %q from a file that was not the one looked at", b)
	}
	if _, _, err := g.look(filepath.Join(f.path("a"), "below")); !gone(err) {
		t.Errorf("below a file: %v", err)
	}
	if _, _, err := g.look(filepath.Join(filepath.Dir(f.root), "x")); !errors.Is(err, errOutside) {
		t.Errorf("outside: %v", err)
	}
}
