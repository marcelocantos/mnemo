// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"context"
	"errors"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
	// Not os.DevNull: Git for Windows knows /dev/null, and cannot open NUL.
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixture is a root holding one git work tree with one old commit, and a
// store outside it.
type fixture struct {
	t          *testing.T
	root, repo string
	db         *DB
	s          *Scanner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{t: t, root: filepath.Join(base, "root")}
	f.repo = filepath.Join(f.root, "repo")
	write(t, filepath.Join(f.repo, "old.txt"), "old\n")
	git(t, f.repo, "init", "-q")
	git(t, f.repo, "add", ".")
	t.Setenv("GIT_COMMITTER_DATE", "2020-01-01T00:00:00Z") // before the first scan's look back
	git(t, f.repo, "commit", "-qm", "one")
	git(t, f.repo, "update-ref", "refs/remotes/origin/master", "HEAD")
	os.Unsetenv("GIT_COMMITTER_DATE")
	if f.db, err = Create(filepath.Join(base, "store")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.db.Close() })
	f.s = &Scanner{db: f.db, policy: Policy{Roots: []string{f.root}}, limits: Limits{MaxFile: 1 << 20, MaxNew: 1 << 26}}
	return f
}

func (f *fixture) path(rel string) string { return filepath.Join(f.repo, filepath.FromSlash(rel)) }

func (f *fixture) scan() Result {
	f.t.Helper()
	res, err := f.s.Scan(context.Background(), tree{path: f.repo, git: true}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

func (f *fixture) history(rel string) []Version {
	f.t.Helper()
	h, err := f.db.History([]string{f.path(rel)}, time.Time{})
	if err != nil {
		f.t.Fatal(err)
	}
	return h[f.path(rel)]
}

// dated reports whether files here have a change time to rely on. Where
// they have none (Windows) every sighting is a record of its own.
func (f *fixture) dated() bool {
	_, changed := identity(mustStat(f.t, f.root))
	return !changed.IsZero()
}

// states is a file's history in short: the bodies, and the states of the
// versions without one. Repeated sightings of one state count once where
// files are not dated.
func (f *fixture) states(rel string) string {
	f.t.Helper()
	var out []string
	for _, v := range f.history(rel) {
		s := string(v.State)
		if v.State == Content {
			b, err := v.Bytes()
			if err != nil {
				f.t.Fatal(err)
			}
			s = strings.TrimSpace(string(b))
		}
		if n := len(out); n > 0 && out[n-1] == s && !f.dated() {
			continue
		}
		out = append(out, s)
	}
	return strings.Join(out, " ")
}

func (f *fixture) want(rel, states string) {
	f.t.Helper()
	if got := f.states(rel); got != states {
		f.t.Errorf("%s: history %q, want %q", rel, got, states)
	}
}

// Every way a file can change, however it was changed, must leave the
// newest version equal to the disk.
func TestScanFollowsEveryKindOfChange(t *testing.T) {
	f := newFixture(t)
	f.scan()
	f.want("old.txt", "") // unchanged since an old commit: a clone has it

	write(t, f.path("old.txt"), "edited\n")
	write(t, f.path("sub/new file.txt"), "untracked\n")
	f.scan()
	f.want("old.txt", "edited")
	f.want("sub/new file.txt", "untracked")

	// Changed and committed between two scans: git calls it clean.
	write(t, f.path("committed.txt"), "c1\n")
	git(t, f.repo, "add", ".")
	git(t, f.repo, "commit", "-qm", "two")
	f.scan()
	f.want("committed.txt", "c1")

	// Put back to the committed state: clean again, but changed.
	write(t, f.path("old.txt"), "worse\n")
	f.scan()
	git(t, f.repo, "checkout", "-q", "--", "old.txt")
	f.scan()
	f.want("old.txt", "edited worse edited")

	// Same size, and its modification time set back.
	info, err := os.Stat(f.path("committed.txt"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, f.path("committed.txt"), "c2\n")
	if err := os.Chtimes(f.path("committed.txt"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	f.scan()
	f.want("committed.txt", "c1 c2")

	if err := os.Remove(f.path("sub/new file.txt")); err != nil {
		t.Fatal(err)
	}
	f.scan()
	f.scan()
	f.want("sub/new file.txt", "untracked absent")
}

// The commit that draws attention to a work tree is made before its first
// scan.
func TestFirstScanSeesTheCommitJustMade(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("new.txt"), "n\n")
	git(t, f.repo, "add", ".")
	git(t, f.repo, "commit", "-qm", "two")
	git(t, f.repo, "update-ref", "refs/remotes/origin/master", "HEAD")
	f.scan()
	f.want("new.txt", "n")
}

func TestFirstScanKeepsOldLocalCommits(t *testing.T) {
	f := newFixture(t)
	t.Setenv("GIT_COMMITTER_DATE", "2021-01-01T00:00:00Z")
	write(t, f.path("local.txt"), "first")
	write(t, f.path("retired.txt"), "tracked")
	git(t, f.repo, "add", ".")
	git(t, f.repo, "commit", "-qm", "local")
	write(t, f.path(".gitignore"), "retired.txt\n")
	write(t, f.path("second.txt"), "second")
	git(t, f.repo, "rm", "--cached", "retired.txt")
	git(t, f.repo, "add", ".")
	git(t, f.repo, "commit", "-qm", "also local")
	write(t, f.path("retired.txt"), "private")

	f.scan()
	f.want("old.txt", "")
	f.want("local.txt", "first")
	f.want("second.txt", "second")
	f.want("retired.txt", "")
}

func TestFirstScanWithoutRemoteRetriesDeferredFiles(t *testing.T) {
	f := newFixture(t)
	git(t, f.repo, "update-ref", "-d", "refs/remotes/origin/master")
	write(t, f.path("fresh"), "new")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(f.path("fresh"), later, later); err != nil {
		t.Fatal(err)
	}
	f.s.limits.MaxNew = 1
	if res := f.scan(); res.Waiting != 1 {
		t.Errorf("waiting %d, want 1", res.Waiting)
	}
	f.want("old.txt", "unread")
	f.s.limits.MaxNew = 1 << 20
	f.scan()
	f.want("old.txt", "unread old")
}

func TestQuietScanWritesNoVersions(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("a"), "x\n")
	f.scan()
	f.scan()
	f.want("a", "x")
}

// What was never meant to be kept is not in the store, under any path.
func TestSecretsAndStrangersAreNotKept(t *testing.T) {
	f := newFixture(t)
	const secret = "S3CRET-MARKER"
	begin := "-----" + "BEGIN "
	write(t, f.path(".gitignore"), "ignored/\n")
	write(t, f.path("ignored/x"), secret)
	write(t, f.path(".env"), secret)
	write(t, f.path("sub/.ENV.local"), secret)
	write(t, f.path("deploy/server.pem"), secret)
	write(t, f.path(".ssh/config"), secret)
	write(t, f.path(".config/gcloud/x"), secret)
	write(t, f.path("notes.txt"), begin+"OPENSSH PRIVATE KEY-----\n"+secret+"\n")
	write(t, f.path("account.json"), `{"private_key": "`+begin+`PRIVATE KEY-----`+secret+`"}`)
	write(t, f.path("key_test.go"), "package x\n\nconst k = \""+begin+"PRIVATE KEY-----\"\n")
	outside := filepath.Join(filepath.Dir(f.root), "outside.txt")
	write(t, outside, secret)
	if err := os.Symlink(outside, f.path("link")); err != nil {
		t.Logf("no links here: %v", err)
	}
	excluded := filepath.Join(f.root, "private", "p.txt")
	write(t, excluded, secret)
	f.s.policy.Exclude = []string{filepath.Join(f.root, "private")}
	if _, err := f.s.Scan(context.Background(), tree{path: f.root}, []string{outside, excluded}); err != nil {
		t.Fatal(err)
	}
	f.scan()

	for _, p := range []string{"notes.txt", "account.json", ".env", "sub/.ENV.local", "deploy/server.pem", ".ssh/config", ".config/gcloud/x"} {
		f.want(p, "withheld")
	}
	f.want("ignored/x", "")
	f.want("link", "")
	if got := f.states("key_test.go"); !strings.HasPrefix(got, "package x") {
		t.Errorf("source that quotes a key header was not kept: %q", got)
	}
	if why := f.history(".env")[0].Reason; !strings.Contains(why, ".env*") {
		t.Errorf("withheld without saying why: %q", why)
	}
	all, err := f.db.History(nil, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	for p, vs := range all {
		if strings.HasPrefix(p, filepath.Dir(excluded)) || p == outside {
			t.Errorf("%s is recorded", p)
		}
		for _, v := range vs {
			if v.State != Content {
				continue
			}
			if b, err := v.Bytes(); err != nil || strings.Contains(string(b), secret) {
				t.Errorf("%s: secret kept (%v)", p, err)
			}
		}
	}
}

func TestTooLargeIsRecordedNotKept(t *testing.T) {
	f := newFixture(t)
	f.s.limits.MaxFile = 10
	write(t, f.path("big"), "0123456789A")
	write(t, f.path("fits"), "0123456789")
	f.scan()
	f.want("big", "toolarge")
	f.want("fits", "0123456789")
}

// The size limit of one scan defers files. A deferred file's old version
// must not be vouched for meanwhile.
func TestDeferredFilesCatchUp(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("a"), "a1\n")
	write(t, f.path("b"), "b1\n")
	f.scan()
	f.s.limits.MaxNew = 1
	changed := time.Now()
	write(t, f.path("a"), "a2\n")
	write(t, f.path("b"), "b2\n")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(f.path("a"), later, later); err != nil {
		t.Fatal(err)
	}
	if res := f.scan(); res.Waiting != 1 {
		t.Fatalf("waiting %d, want 1", res.Waiting)
	}
	f.want("a", "a1 a2")
	f.want("b", "b1 unread")
	if h := f.history("b"); h[0].SeenAt.After(changed) {
		t.Error("the replaced version is claimed to hold after the change")
	}
	if !f.dated() {
		// Every known file is read again on each scan here, so "a" uses up
		// the limit each time. "b" gets its turn when the limit allows it.
		f.s.limits.MaxNew = 1 << 20
	}
	f.scan()
	f.scan()
	f.want("b", "b1 unread b2")
}

func TestIntervalsRunFromChangeToLastSight(t *testing.T) {
	f := newFixture(t)
	before := time.Now()
	write(t, f.path("a"), "x\n")
	written := time.Now()
	time.Sleep(20 * time.Millisecond)
	f.scan()
	time.Sleep(20 * time.Millisecond)
	last := time.Now()
	f.scan()
	ended := time.Now()
	h := f.history("a")
	if !f.dated() {
		// Two sightings, and no claim about the time between them.
		if len(h) != 2 || !h[0].ChangedAt.Equal(h[0].SeenAt) || !h[1].ChangedAt.Equal(h[1].SeenAt) || !h[0].SeenAt.Before(h[1].ChangedAt) {
			t.Errorf("not two separate sightings: %+v", h)
		}
		return
	}
	if len(h) != 1 {
		t.Fatalf("%d versions", len(h))
	}
	if _, changed := identity(mustStat(t, f.path("a"))); !changed.IsZero() {
		if h[0].ChangedAt.Before(before.Add(-time.Millisecond)) || h[0].ChangedAt.After(written.Add(time.Millisecond)) {
			t.Errorf("changed at %v, written %v..%v", h[0].ChangedAt, before, written)
		}
	}
	if h[0].SeenAt.Before(last) || h[0].SeenAt.After(ended) {
		t.Errorf("seen until %v, the last scan ran %v..%v", h[0].SeenAt, last, ended)
	}
	write(t, f.path("a"), "y\n")
	f.scan()
	h = f.history("a")
	if len(h) != 2 || h[0].SeenAt.After(h[1].ChangedAt) {
		t.Errorf("the old version is claimed past the change: %v > %v", h[0].SeenAt, h[1].ChangedAt)
	}
}

func mustStat(t *testing.T, p string) os.FileInfo {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	return fi
}

// An unmounted volume looks like a mass deletion. It is not one.
func TestMissingRootIsNotDeletion(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("a"), "x\n")
	f.scan()
	if err := os.Rename(f.root, f.root+".away"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Scan(context.Background(), tree{path: f.repo, git: true}, nil); err == nil {
		t.Error("scanning under a missing root reported success")
	}
	f.want("a", "x")
}

func TestDeletedTreeDatesTheLoss(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("a"), "x\n")
	f.scan()
	if err := os.Rename(f.repo, f.root+".gone"); err != nil {
		t.Fatal(err)
	}
	f.scan()
	f.want("a", "x absent")
}

// Scans must stay out of the way of the agent's own git commands.
func TestScanLeavesTheIndexAlone(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("old.txt"), "old\n") // its times differ, its content does not
	before, err := os.ReadFile(f.path(".git/index"))
	if err != nil {
		t.Fatal(err)
	}
	f.scan()
	after, err := os.ReadFile(f.path(".git/index"))
	if err != nil || string(before) != string(after) {
		t.Errorf("the scan rewrote the index (%v)", err)
	}
}

func TestCreateNeverMakesTheParent(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "volume", "store")
	if db, err := Create(missing); err == nil {
		db.Close()
		t.Fatal("made a store where the volume was not mounted")
	}
	if _, err := os.Stat(filepath.Dir(missing)); !errors.Is(err, os.ErrNotExist) {
		t.Error("made the mount point")
	}
}

func TestPrune(t *testing.T) {
	f := newFixture(t)
	for _, s := range []string{"a1", "a2", "a3"} {
		write(t, f.path("a"), s)
		f.scan()
	}
	write(t, f.path("gone"), "g1")
	f.scan()
	if err := os.Remove(f.path("gone")); err != nil {
		t.Fatal(err)
	}
	f.scan()

	// By age: only what a later version replaced. A deletion replaces
	// nothing, or the copy would expire just when it is wanted.
	if _, err := f.db.Prune(time.Now().Add(time.Hour), 0); err != nil {
		t.Fatal(err)
	}
	f.want("a", "a3")
	f.want("gone", "g1 absent")

	// By size: down to the limit, and the file itself shrinks.
	rnd := rand.New(rand.NewSource(1))
	noise := make([]byte, 300<<10)
	for range 8 {
		rnd.Read(noise)
		write(t, f.path("noise"), string(noise))
		f.scan()
	}
	u, err := f.db.Usage()
	if err != nil {
		t.Fatal(err)
	}
	limit := u.Bytes / 2
	if _, err := f.db.Prune(time.Now().Add(-time.Hour), limit); err != nil {
		t.Fatal(err)
	}
	if u, err = f.db.Usage(); err != nil || u.Bytes > limit {
		t.Errorf("%d bytes after pruning to %d (%v)", u.Bytes, limit, err)
	}
	f.want("a", "a3")
	if h := f.history("noise"); len(h) == 0 {
		t.Error("the newest version went while older ones could have")
	}
}

func TestNamedPaths(t *testing.T) {
	if filepath.Separator != '/' {
		t.Skip("shell commands name Unix paths")
	}
	got := strings.Join(NamedPaths("/h", "/w", "sub/f.go", "cd /repo/a && python3 - <<'X'\n"+
		"open(\"/repo/b/x.py\",\"w\"); p='~/c/d.txt'\nX\ncp $HOME/e/f \"${HOME}/g\" --out=/x/y"), " ")
	const want = "/w /w/sub/f.go /repo/a /repo/b/x.py /h/c/d.txt /h/e/f /h/g /x/y"
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// startWorker runs a real worker over the fixture's root, fed by hand.
func startWorker(t *testing.T, cfg Config) (w *Worker, touch func(...string)) {
	t.Helper()
	cfg.Limits = Limits{MaxFile: 1 << 20, MaxNew: 1 << 26}
	cfg.MaxBytes, cfg.Keep = 1<<30, time.Hour
	w = NewWorker(cfg)
	calls := make(chan []string, 16)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx, func(context.Context) ([]string, error) {
			select {
			case p := <-calls:
				return p, nil
			default:
				return nil, nil
			}
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return w, func(p ...string) { calls <- p }
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(time.Minute); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("never happened: %s", what)
}

func contentIn(t *testing.T, dir, path string) string {
	t.Helper()
	db, err := OpenRead(dir)
	if err != nil {
		return ""
	}
	defer db.Close()
	h, err := db.History([]string{path}, time.Time{})
	if err != nil || len(h[path]) == 0 {
		return ""
	}
	v := h[path][len(h[path])-1]
	if v.State != Content {
		return string(v.State)
	}
	b, err := v.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A call that names one file gets the whole work tree looked at: a script
// writes files its command never mentions.
func TestWorkerKeepsFilesNoCallNamed(t *testing.T) {
	f := newFixture(t)
	dir := filepath.Join(filepath.Dir(f.root), "worker-store")
	_, touch := startWorker(t, Config{Dir: dir, Policy: Policy{Roots: []string{f.root}}})
	write(t, f.path("by/script.txt"), "made\n")
	loose := filepath.Join(f.root, "loose.md")
	write(t, loose, "loose\n")
	write(t, filepath.Join(f.root, "unnamed.md"), "nobody\n")
	touch(f.path("old.txt"), loose)
	eventually(t, "the unnamed file kept", func() bool { return contentIn(t, dir, f.path("by/script.txt")) == "made\n" })
	eventually(t, "the loose named file kept", func() bool { return contentIn(t, dir, loose) == "loose\n" })
	if contentIn(t, dir, filepath.Join(f.root, "unnamed.md")) != "" {
		t.Error("a file outside any repository was kept though no call named it")
	}
}

// While the volume is away copies go to the fallback, and the worker says
// so. It moves over by itself when the volume is back.
func TestWorkerFallsBackAndReturns(t *testing.T) {
	f := newFixture(t)
	base := filepath.Dir(f.root)
	volume := filepath.Join(base, "volume")
	dir, fallback := filepath.Join(volume, "store"), filepath.Join(base, "fallback")
	w := NewWorker(Config{Dir: dir, Fallback: fallback, Policy: Policy{Roots: []string{f.root}}})
	if !w.wantsReopen() {
		t.Fatal("no store yet, and none wanted")
	}
	w.openStore()
	defer w.closeStore(true)
	if st := w.Status(); st.Dir != fallback || st.Away == "" || st.Err != "" {
		t.Fatalf("with the volume away: %+v", st)
	}
	if w.wantsReopen() {
		t.Error("would reopen the fallback for nothing")
	}
	if err := os.Mkdir(volume, 0o755); err != nil {
		t.Fatal(err)
	}
	if !w.wantsReopen() {
		t.Fatal("the volume is back and the worker does not notice")
	}
	w.openStore()
	if st := w.Status(); st.Dir != dir || st.Away != "" {
		t.Fatalf("with the volume back: %+v", st)
	}
}

func TestWorkerStopsShortOfAFullDisk(t *testing.T) {
	f := newFixture(t)
	w := NewWorker(Config{Dir: filepath.Join(filepath.Dir(f.root), "s2"), Policy: Policy{Roots: []string{f.root}},
		MinFree: 100, Free: func(string) (int64, error) { return 99, nil }})
	w.resolve()
	w.openStore()
	defer w.closeStore(true)
	write(t, f.path("a"), "x")
	w.Touch([]string{f.path("a")}, time.Now())
	e := w.take(time.Now())
	if e == nil {
		t.Fatal("nothing due")
	}
	w.scan(context.Background(), w.session(), e)
	if st := w.Status(); st.Scans != 0 || !strings.Contains(st.Err, "free") {
		t.Errorf("scanned with the disk full, or did not say so: %+v", st)
	}
	if w.take(time.Now().Add(time.Hour)) != nil {
		t.Error("the next scan goes ahead with the disk still full")
	}
	w.cfg.Free = func(string) (int64, error) { return 101, nil }
	w.space(w.session())
	if w.take(time.Now().Add(time.Hour)) != e || w.Status().Err != "" {
		t.Error("the scan was not made up for once there was room")
	}
}
