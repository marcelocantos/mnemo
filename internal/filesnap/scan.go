// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// tree is what a scan covers: a git work tree, or the loose files under
// one configured root.
type tree struct {
	path string
	git  bool
}

// Limits bound one scan.
type Limits struct {
	MaxFile int64 // bytes of one file
	MaxNew  int64 // bytes read by one scan; the rest wait for the next
}

// Scanner takes snapshots into a DB.
type Scanner struct {
	db     *DB
	policy Policy // resolved
	limits Limits
	placed map[string]placed // see guard.memo
	// Now and ChangeTime let a measurement replay past events. Now is
	// time.Now, and ChangeTime the inode's change time, when nil.
	Now        func() time.Time
	ChangeTime func(path string, fi os.FileInfo) time.Time
}

func (s *Scanner) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Result says what one scan did.
type Result struct {
	Stored  int // new versions recorded
	Waiting int // changed files left for the next scan by Limits.MaxNew
	Took    time.Duration
}

// Even a commit already pushed may have drawn attention to this tree.
// Local-only history gets a separate, age-independent pass.
const firstLook = time.Hour

const gitTimeout = 2 * time.Minute

// last is the newest recorded version of a file.
type last struct {
	version int64
	state   State
	size    int64
	mtime   int64
	ctime   int64
	ino     int64
	blob    int64
	readAt  int64
	end     int64 // when the version was last known to hold
}

// Scan brings the store up to date with one tree. Afterwards every file
// the store knows in it has, as its newest version, what was on disk when
// the scan began or later, or a version whose end is already fixed.
//
// For a git work tree the files are those git reports changed or
// untracked (so .gitignore holds), those in commits made since the last
// scan, and every file recorded before: a file that git calls clean again
// has changed too.
func (s *Scanner) Scan(ctx context.Context, t tree, named []string) (Result, error) {
	began := s.now()
	wall := time.Now()
	var treeID, verified int64
	var oldHead string
	err := s.db.db.QueryRowContext(ctx, "SELECT id, head, verified_at FROM trees WHERE path = ?", t.path).Scan(&treeID, &oldHead, &verified)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Result{}, err
	}
	known, err := s.known(ctx, treeID)
	if err != nil {
		return Result{}, err
	}

	g := s.guard()
	defer g.close()
	head := oldHead
	wanted := append([]string(nil), named...)
	treeGone := false
	if s.policy.Root(t.path) != "" {
		_, err = g.enter(t.path)
	} else if s.policy.covers(t.path) {
		// The tree starts above a root, and the roots are looked at below.
		_, err = os.Lstat(t.path)
	} else {
		err = errOutside
	}
	if gone(err) {
		// The work tree itself is gone. Its files are too, and that is
		// worth recording: it dates the loss.
		treeGone = true
	} else if err != nil {
		return Result{}, err
	} else if t.git {
		since := began.Add(-firstLook)
		if verified != 0 {
			since = time.Unix(0, verified).Add(-time.Minute)
		}
		var changed []string
		if head, changed, err = gitChanges(ctx, t.path, oldHead, since); err != nil {
			return Result{}, err
		}
		wanted = append(wanted, changed...)
	}
	for p := range known {
		wanted = append(wanted, p)
	}
	sort.Strings(wanted) // directory by directory, for the guard

	var recs []record
	var res Result
	// The versions this scan found to hold still. The tree's verified_at
	// vouches for these and for the ones it adds, and for no other.
	holds := map[int64]bool{}
	budget := s.limits.MaxNew
	type candidate struct {
		path string
		info os.FileInfo
	}
	var changed []candidate
	var away error
	for i, p := range wanted {
		if i > 0 && p == wanted[i-1] {
			continue
		}
		old, have := known[p]
		// was records a state without bytes, if it is news.
		was := func(state State, reason string) {
			switch {
			case !have:
			case old.state == state:
				holds[old.version] = true
			default:
				recs = append(recs, record{path: p, state: state, reason: reason, readAt: s.now()})
			}
		}
		fi, since, err := g.look(p)
		switch {
		case errors.Is(err, errOutside):
		case isAway(err):
			away = err
		case gone(err):
			reason := ""
			if !errors.Is(err, fs.ErrNotExist) {
				reason = err.Error()
			}
			was(Absent, reason)
		case err != nil:
			was(Unread, err.Error())
		case !fi.Mode().IsRegular():
			// A directory or link where a file was: the file is gone.
			was(Absent, "replaced by "+kind(fi))
		case have && s.same(p, fi, since, old):
			holds[old.version] = true
		default:
			changed = append(changed, candidate{p, fi})
		}
	}
	// Newest first, so that the size limit defers the stale ones.
	sort.SliceStable(changed, func(i, j int) bool { return changed[i].info.ModTime().After(changed[j].info.ModTime()) })
	for _, c := range changed {
		if err := ctx.Err(); err != nil {
			return Result{}, err
		}
		if budget <= 0 {
			// Its recorded version is out of date, so say when that one
			// was last known to hold.
			if old, have := known[c.path]; have && old.state == Unread {
				holds[old.version] = true
			} else {
				// Remember new paths too. Once we save HEAD, git may
				// never name these clean files again.
				recs = append(recs, record{path: c.path, state: Unread, reason: "changed, and waiting for the next scan", readAt: s.now()})
			}
			res.Waiting++
			continue
		}
		r, err := s.read(c.path)
		if err != nil {
			return Result{}, err
		}
		budget -= int64(len(r.body))
		recs = append(recs, r)
	}

	tx, err := s.db.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback()
	if treeID == 0 {
		if treeGone || len(recs) == 0 && !t.git {
			return res, away
		}
		if err := tx.QueryRow(`INSERT INTO trees (path, git) VALUES (?, ?)
			ON CONFLICT(path) DO UPDATE SET git = excluded.git RETURNING id`, t.path, t.git).Scan(&treeID); err != nil {
			return Result{}, err
		}
	}
	for _, r := range recs {
		id, err := s.store(tx, treeID, r)
		if err != nil {
			return Result{}, fmt.Errorf("%s: %w", r.path, err)
		}
		holds[id] = true
	}
	if err := vouch(tx, treeID, holds); err != nil {
		return Result{}, err
	}
	if _, err := tx.Exec("UPDATE trees SET head = ?, verified_at = ?, waiting = ? WHERE id = ?", head, began.UnixNano(), res.Waiting, treeID); err != nil {
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	res.Stored, res.Took = len(recs), time.Since(wall)
	return res, away
}

func (s *Scanner) guard() *guard {
	if s.placed == nil {
		s.placed = map[string]placed{}
	}
	return &guard{policy: s.policy, memo: s.placed, changeTime: s.ChangeTime, now: s.now}
}

// newest selects each file's newest version. Its end is fixed, or is the
// last scan that vouched for it.
const newest = `SELECT f.path, v.id, v.state, COALESCE(v.blob, 0), v.size, v.mtime, v.ctime, v.ino, v.read_at,
	CASE WHEN v.seen_at != 0 THEN v.seen_at ELSE MAX(v.read_at, t.verified_at) END
	FROM files f JOIN trees t ON t.id = f.tree
	JOIN versions v ON v.id = (SELECT MAX(id) FROM versions WHERE file = f.id) `

func (l *last) scan(row interface{ Scan(...any) error }) (path string, err error) {
	err = row.Scan(&path, &l.version, &l.state, &l.blob, &l.size, &l.mtime, &l.ctime, &l.ino, &l.readAt, &l.end)
	return path, err
}

func (s *Scanner) known(ctx context.Context, treeID int64) (map[string]last, error) {
	out := map[string]last{}
	if treeID == 0 {
		return out, nil
	}
	rows, err := s.db.db.QueryContext(ctx, newest+"WHERE f.tree = ?", treeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var l last
		p, err := l.scan(rows)
		if err != nil {
			return nil, err
		}
		out[p] = l
	}
	return out, rows.Err()
}

// vouch fixes the end of every version in the tree that is not in holds,
// before the tree's verified_at moves on, and frees the ends of those that
// are.
func vouch(tx *sql.Tx, treeID int64, holds map[int64]bool) error {
	rows, err := tx.Query(`SELECT v.id, v.seen_at = 0 FROM files f
		JOIN versions v ON v.id = (SELECT MAX(id) FROM versions WHERE file = f.id) WHERE f.tree = ?`, treeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var shut, open []int64
	for rows.Next() {
		var id int64
		var isOpen bool
		if err := rows.Scan(&id, &isOpen); err != nil {
			return err
		}
		if isOpen && !holds[id] {
			shut = append(shut, id)
		} else if !isOpen && holds[id] {
			open = append(open, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, id := range shut {
		if err := shutVersion(tx, id); err != nil {
			return err
		}
	}
	for _, id := range open {
		if _, err := tx.Exec("UPDATE versions SET seen_at = 0 WHERE id = ?", id); err != nil {
			return err
		}
	}
	return nil
}

// shutVersion fixes a version's end at the last scan that vouched for it.
func shutVersion(tx *sql.Tx, id int64) error {
	_, err := tx.Exec(`UPDATE versions SET seen_at = MAX(read_at, (SELECT t.verified_at FROM files f JOIN trees t ON t.id = f.tree
		WHERE f.id = versions.file)) WHERE id = ? AND seen_at = 0`, id)
	return err
}

// record is one state of a file that this scan proved: it held from start
// to readAt.
type record struct {
	path   string
	state  State
	reason string
	body   []byte
	info   os.FileInfo // nil when there is no file to describe
	start  time.Time   // zero: only known at readAt
	readAt time.Time
}

// same reports whether the file is the one recorded and has been all
// along, by the disk's word.
func (s *Scanner) same(path string, fi os.FileInfo, since time.Time, old last) bool {
	if old.state == Absent || old.state == Unread || old.ctime == 0 || unixNano(since) > old.end {
		return false
	}
	ino, _ := identity(fi)
	return fi.Size() == old.size && fi.ModTime().UnixNano() == old.mtime && unixNano(s.changeTime(path, fi)) == old.ctime && ino == old.ino
}

func unixNano(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func (s *Scanner) changeTime(path string, fi os.FileInfo) time.Time {
	if s.ChangeTime != nil {
		return s.ChangeTime(path, fi)
	}
	return changeTime(fi)
}

// read takes one file's bytes. What it returns was at path from
// record.start to record.readAt: the path led to the same unchanged file
// before the bytes were read, and again after readAt. The error is for
// the scan, not the file.
func (s *Scanner) read(path string) (record, error) {
	look := func() (os.FileInfo, time.Time, error) {
		g := s.guard() // from the root again: a directory may have moved
		defer g.close()
		return g.look(path)
	}
	failed := func(err error) (record, error) {
		r := record{path: path, state: Unread, reason: err.Error(), readAt: s.now()}
		if isAway(err) || errors.Is(err, errOutside) {
			return r, err
		}
		if gone(err) {
			r.state, r.reason = Absent, ""
		}
		return r, nil
	}
	for range 3 {
		before, since, err := look()
		if err != nil {
			return failed(err)
		}
		if !before.Mode().IsRegular() {
			return record{path: path, state: Absent, reason: "replaced by " + kind(before), readAt: s.now()}, nil
		}
		changed := s.changeTime(path, before)
		if wait := changed.Add(clockTick).Sub(s.now()); clockTick > 0 && wait > 0 && wait <= clockTick {
			// Another change in this tick would leave no trace.
			time.Sleep(wait)
			continue
		}
		r := record{path: path, state: Content, info: before}
		if why := CredentialName(path); why != "" {
			r.state, r.reason = Withheld, why // and never opened
		} else if before.Size() > s.limits.MaxFile {
			r.state, r.reason = TooLarge, fmt.Sprintf("%d bytes, over the limit of %d", before.Size(), s.limits.MaxFile)
		} else {
			g := s.guard()
			r.body, err = g.read(path, before, s.limits.MaxFile+1)
			g.close()
		}
		// Taken before the last look, so that the look covers it.
		r.readAt = s.now()
		after, sinceAfter, lookErr := look()
		if lookErr != nil {
			return failed(lookErr)
		}
		if !os.SameFile(before, after) || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) ||
			!s.changeTime(path, after).Equal(changed) || !sinceAfter.Equal(since) {
			continue
		}
		if err != nil {
			return failed(err)
		}
		if r.state == Content && int64(len(r.body)) != after.Size() {
			continue
		}
		if why := CredentialContent(r.body); why != "" {
			r.state, r.body, r.reason = Withheld, nil, why
		}
		if !changed.IsZero() {
			if r.start = changed.Add(clockTick); since.After(r.start) {
				r.start = since
			}
		}
		return r, nil
	}
	return record{path: path, state: Unread, reason: "kept changing while it was read", readAt: s.now()}, nil
}

// store adds what a scan found to the file's history, and returns the
// version that says it. It trusts nothing the scan read from the store
// earlier: another scan, or a prune, may have come between.
func (s *Scanner) store(tx *sql.Tx, treeID int64, r record) (int64, error) {
	var cur last
	_, err := cur.scan(tx.QueryRow(newest+"WHERE f.path = ?", r.path))
	have := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	readAt := r.readAt.UnixNano()
	if have && cur.readAt > readAt {
		return 0, nil // seen since by a scan of another tree
	}
	if !have && r.state == Absent {
		return 0, nil
	}
	if have {
		// Before the file changes trees: its end is for the old one to say.
		if err := shutVersion(tx, cur.version); err != nil {
			return 0, err
		}
	}
	var fileID int64
	// A file can move between trees: a directory becomes a work tree.
	if err := tx.QueryRow(`INSERT INTO files (path, tree) VALUES (?, ?)
		ON CONFLICT(path) DO UPDATE SET tree = excluded.tree RETURNING id`, r.path, treeID).Scan(&fileID); err != nil {
		return 0, err
	}

	var blob int64
	if r.state == Content {
		sum := sha256.Sum256(r.body)
		err := tx.QueryRow("SELECT id FROM blobs WHERE sha = ?", sum[:]).Scan(&blob)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRow("INSERT INTO blobs (sha, size, z) VALUES (?, ?, ?) RETURNING id", sum[:], len(r.body), s.db.enc.EncodeAll(r.body, nil)).Scan(&blob)
		}
		if err != nil {
			return 0, err
		}
	}
	var size, mtime, ctime, ino, mode int64
	if r.info != nil {
		size, mtime, mode = r.info.Size(), r.info.ModTime().UnixNano(), int64(r.info.Mode())
		ino, _ = identity(r.info)
		ctime = unixNano(s.changeTime(r.path, r.info))
	}
	// No change time, or one after the read (a clock moved): all that is
	// known is the moment of the read.
	start := readAt
	if !r.start.IsZero() && r.start.Before(r.readAt) {
		start = r.start.UnixNano()
	}

	if have && cur.state == r.state && cur.blob == blob {
		// The same again. It is one version if nothing can have come
		// between: the new proof reaches back to the old one's end.
		extend := start <= cur.end || r.state != Content && ctime == 0 && cur.ctime == 0
		slide := false
		if !extend && r.state == Content && cur.ctime == 0 {
			// Two sightings, and no telling what was there between them.
			// Keep the first of a run and the last.
			var state State
			var b int64
			err := tx.QueryRow("SELECT state, COALESCE(blob, 0) FROM versions WHERE file = ? AND id < ? ORDER BY id DESC LIMIT 1", fileID, cur.version).Scan(&state, &b)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return 0, err
			}
			slide = err == nil && state == Content && b == blob
		}
		if extend || slide {
			_, err := tx.Exec(`UPDATE versions SET changed_at = CASE WHEN ? THEN ? ELSE changed_at END,
				reason = ?, read_at = ?, seen_at = 0, size = ?, mtime = ?, ctime = ?, ino = ?, mode = ? WHERE id = ?`,
				slide, start, r.reason, readAt, size, mtime, ctime, ino, mode, cur.version)
			return cur.version, err
		}
	}
	if have && cur.state != Unread {
		start = max(start, cur.end) // something else was there then
	}
	var blobArg any
	if r.state == Content {
		blobArg = blob
	}
	var id int64
	err = tx.QueryRow(`INSERT INTO versions (file, state, blob, reason, changed_at, read_at, size, mtime, ctime, ino, mode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`, fileID, r.state, blobArg, r.reason, start, readAt, size, mtime, ctime, ino, mode).Scan(&id)
	return id, err
}

func kind(fi os.FileInfo) string {
	switch {
	case fi.IsDir():
		return "a directory"
	case fi.Mode()&os.ModeSymlink != 0:
		return "a link"
	}
	return "a special file"
}

// gitChanges lists, as absolute paths, the files of the work tree that
// may differ from what a clone would hold: changed and untracked ones, and
// those in recent commits or, on first sight, unpublished commits.
func gitChanges(ctx context.Context, dir, oldHead string, since time.Time) (head string, paths []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		// No optional locks: a status that refreshes the index would take
		// index.lock and make an agent's own git command fail.
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "core.fsmonitor=false", "-c", "core.quotepath=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "LC_ALL=C")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		cmd.WaitDelay = 5 * time.Second
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("git %s in %s: %w: %s", args[0], dir, err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
	add := func(rel string) {
		// git shows a nested repository as "dir/". It is its own tree.
		if rel != "" && !strings.HasSuffix(rel, "/") {
			paths = append(paths, filepath.Join(dir, filepath.FromSlash(rel)))
		}
	}
	out, err := git("status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames", "--ignore-submodules=all")
	if err != nil {
		return "", nil, err
	}
	for _, e := range strings.Split(string(out), "\x00") {
		if len(e) > 3 {
			add(e[3:])
		}
	}
	out, err = git("rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		if ctx.Err() != nil {
			return "", nil, err
		}
		return "", paths, nil // no commit yet
	}
	head = strings.TrimSpace(string(out))
	if head == oldHead {
		return head, paths, nil
	}
	// Keep both walks bounded independently: recent published commits
	// must not use up the allowance for unpublished work. Compare merges
	// to their first parent to include edits made resolving a conflict.
	names := func(revs ...string) ([]byte, error) {
		return git(append([]string{"log", "-z", "--format=", "--name-only", "--no-renames",
			"--diff-merges=first-parent", "--max-count=500"}, append(revs, "--")...)...)
	}
	recent := fmt.Sprintf("--since=%d", since.Unix())
	revs := []string{recent, head}
	if oldHead != "" {
		revs = append(revs, "^"+oldHead)
	}
	if out, err = names(revs...); err != nil && oldHead != "" {
		out, err = names(recent, head) // the old commit is gone from the repository
	}
	if err != nil {
		return "", nil, err
	}
	if oldHead == "" {
		// Remote-tracking refs are local. With none, every commit
		// reachable from this work tree's HEAD is at risk.
		local, err := names(head, "--not", "--remotes")
		if err != nil {
			return "", nil, err
		}
		out = append(out, local...)
	}
	if len(out) == 0 {
		return head, paths, nil
	}
	// History can name a deleted file now occupied by an ignored
	// replacement. Only status above may nominate untracked files.
	touched := make(map[string]bool)
	for rel := range strings.SplitSeq(string(out), "\x00") {
		touched[rel] = true
	}
	tracked, err := git("ls-files", "--cached", "-z")
	if err != nil {
		return "", nil, err
	}
	for rel := range strings.SplitSeq(string(tracked), "\x00") {
		if touched[rel] {
			add(rel)
		}
	}
	return head, paths, nil
}

// findTree resolves a path to the tree that covers it: the nearest git
// work tree above it, else the configured root it is under. The path need
// not exist. ok is false outside every root.
func (p Policy) findTree(path string) (t tree, ok bool) {
	root := p.Root(path)
	if root == "" {
		return tree{}, false
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		// A work tree may start above the root; then the root is one part
		// of it, and only files under the root are kept.
		if fi, err := os.Lstat(filepath.Join(dir, ".git")); err == nil && (fi.IsDir() || fi.Mode().IsRegular()) {
			return tree{path: dir, git: true}, true
		}
		if parent := filepath.Dir(dir); parent == dir {
			return tree{path: root}, true
		}
	}
}
