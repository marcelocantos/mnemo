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
	"io"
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
	policy Policy
	limits Limits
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

// firstLook is how far back the first scan of a work tree looks for
// commits. The commit that drew mnemo's attention to it is among them.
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
	fileID  int64 // files.id
}

// Scan brings the store up to date with one tree. Afterwards every file
// the store knows in it has, as its newest version, what was on disk when
// the scan began or later.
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

	head := oldHead
	wanted := append([]string(nil), named...)
	gone := false
	if root := s.policy.Root(t.path); root != "" {
		// An unmounted volume is not a deletion.
		if _, err := os.Lstat(root); err != nil {
			return Result{}, fmt.Errorf("root is away: %w", err)
		}
	}
	if _, err := os.Lstat(t.path); errors.Is(err, os.ErrNotExist) {
		// The work tree itself is gone. Its files are too, and that is
		// worth recording: it dates the loss.
		gone = true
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

	var recs []record
	var res Result
	budget := s.limits.MaxNew
	seen := make(map[string]bool, len(wanted))
	type candidate struct {
		path string
		info os.FileInfo
	}
	var changed []candidate
	for _, p := range wanted {
		if seen[p] {
			continue
		}
		seen[p] = true
		if s.policy.Root(p) == "" {
			continue
		}
		old, have := known[p]
		fi, err := os.Lstat(p)
		switch {
		case err == nil && !fi.Mode().IsRegular():
			// A directory or link where a file was: the file is gone.
			if have && old.state != Absent {
				recs = append(recs, record{path: p, state: Absent, reason: "replaced by " + kind(fi), readAt: s.now()})
			}
		case err == nil:
			if !have || !s.same(p, fi, old) {
				changed = append(changed, candidate{p, fi})
			}
		case errors.Is(err, os.ErrNotExist) || notDirectory(err):
			if have && old.state != Absent {
				recs = append(recs, record{path: p, state: Absent, readAt: s.now()})
			}
		case have && old.state != Unread:
			recs = append(recs, record{path: p, state: Unread, reason: err.Error(), readAt: s.now()})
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
			// was last known to hold. Without this the tree's new
			// verified_at would vouch for it.
			if old, have := known[c.path]; have && old.state != Unread {
				recs = append(recs, record{path: c.path, state: Unread, reason: "changed, and waiting for the next scan", readAt: s.now()})
			}
			res.Waiting++
			continue
		}
		r := s.read(c.path)
		budget -= int64(len(r.body))
		recs = append(recs, r)
	}

	tx, err := s.db.db.BeginTx(ctx, nil)
	if err != nil {
		return Result{}, err
	}
	defer tx.Rollback()
	if treeID == 0 {
		if gone || len(recs) == 0 && !t.git {
			return res, nil
		}
		r, err := tx.Exec("INSERT INTO trees (path, git) VALUES (?, ?)", t.path, t.git)
		if err != nil {
			return Result{}, err
		}
		if treeID, err = r.LastInsertId(); err != nil {
			return Result{}, err
		}
	}
	for _, r := range recs {
		if err := s.store(tx, treeID, r, known[r.path], verified); err != nil {
			return Result{}, fmt.Errorf("%s: %w", r.path, err)
		}
	}
	if _, err := tx.Exec("UPDATE trees SET head = ?, verified_at = ?, waiting = ? WHERE id = ?", head, began.UnixNano(), res.Waiting, treeID); err != nil {
		return Result{}, err
	}
	if err := tx.Commit(); err != nil {
		return Result{}, err
	}
	res.Stored, res.Took = len(recs), time.Since(wall)
	return res, nil
}

func (s *Scanner) known(ctx context.Context, treeID int64) (map[string]last, error) {
	out := map[string]last{}
	if treeID == 0 {
		return out, nil
	}
	rows, err := s.db.db.QueryContext(ctx, `SELECT f.path, f.id, v.id, v.state, COALESCE(v.blob, 0), v.size, v.mtime, v.ctime, v.ino
		FROM files f JOIN versions v ON v.id = (SELECT MAX(id) FROM versions WHERE file = f.id) WHERE f.tree = ?`, treeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p string
		var l last
		if err := rows.Scan(&p, &l.fileID, &l.version, &l.state, &l.blob, &l.size, &l.mtime, &l.ctime, &l.ino); err != nil {
			return nil, err
		}
		out[p] = l
	}
	return out, rows.Err()
}

type record struct {
	path      string
	state     State
	reason    string
	body      []byte
	info      os.FileInfo
	changedAt time.Time
	readAt    time.Time
}

// same reports whether the file is the one recorded, by the disk's word.
// The change time is the kernel's: no program can set it back.
func (s *Scanner) same(path string, fi os.FileInfo, old last) bool {
	if old.state == Absent || old.state == Unread || old.ctime == 0 {
		return false
	}
	ino, _ := identity(fi)
	return fi.Size() == old.size && fi.ModTime().UnixNano() == old.mtime && s.changeTime(path, fi).UnixNano() == old.ctime && ino == old.ino
}

func (s *Scanner) changeTime(path string, fi os.FileInfo) time.Time {
	if s.ChangeTime != nil {
		return s.ChangeTime(path, fi)
	}
	_, c := identity(fi)
	return c
}

// read takes one file's bytes, making sure it held still meanwhile.
func (s *Scanner) read(path string) record {
	r := record{path: path, state: Content}
	if why := CredentialName(path); why != "" {
		r.state, r.reason = Withheld, why
	}
	for range 3 {
		f, err := openRegular(path)
		if err != nil {
			r.readAt, r.info, r.body = s.now(), nil, nil
			if errors.Is(err, os.ErrNotExist) {
				r.state, r.reason = Absent, ""
			} else {
				r.state, r.reason = Unread, err.Error()
			}
			return r
		}
		before, err := f.Stat()
		if err == nil && r.state == Content && before.Size() <= s.limits.MaxFile {
			r.body, err = io.ReadAll(io.LimitReader(f, s.limits.MaxFile+1))
		}
		var after os.FileInfo
		if err == nil {
			after, err = f.Stat()
		}
		f.Close()
		r.readAt = s.now()
		if err != nil {
			r.state, r.reason, r.body = Unread, err.Error(), nil
			return r
		}
		if after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) || !s.changeTime(path, after).Equal(s.changeTime(path, before)) ||
			r.state == Content && before.Size() <= s.limits.MaxFile && int64(len(r.body)) != after.Size() {
			r.body = nil
			continue
		}
		r.info, r.changedAt = after, s.changeTime(path, after)
		if r.state != Content {
			return r
		}
		if after.Size() > s.limits.MaxFile {
			r.state, r.body, r.reason = TooLarge, nil, fmt.Sprintf("%d bytes, over the limit of %d", after.Size(), s.limits.MaxFile)
			return r
		}
		if why := CredentialContent(r.body); why != "" {
			r.state, r.body, r.reason = Withheld, nil, why
		}
		return r
	}
	return record{path: path, state: Unread, reason: "kept changing while it was read", readAt: r.readAt}
}

func (s *Scanner) store(tx *sql.Tx, treeID int64, r record, old last, verified int64) error {
	fileID := old.fileID
	if r.state == Unread && old.state == Unread {
		return nil // still unread: nothing new to say
	}
	if fileID == 0 {
		// A file can move between trees: a directory becomes a work tree.
		if err := tx.QueryRow(`INSERT INTO files (path, tree) VALUES (?, ?)
			ON CONFLICT(path) DO UPDATE SET tree = excluded.tree RETURNING id`, r.path, treeID).Scan(&fileID); err != nil {
			return err
		}
	}
	// The version this replaces was last known good at the previous scan.
	if _, err := tx.Exec(`UPDATE versions SET seen_at = MAX(read_at, ?) WHERE file = ? AND seen_at = 0`, verified, fileID); err != nil {
		return err
	}
	var blob any
	if r.state == Content {
		sum := sha256.Sum256(r.body)
		var id int64
		err := tx.QueryRow("SELECT id FROM blobs WHERE sha = ?", sum[:]).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRow("INSERT INTO blobs (sha, size, z) VALUES (?, ?, ?) RETURNING id", sum[:], len(r.body), s.db.enc.EncodeAll(r.body, nil)).Scan(&id)
		}
		if err != nil {
			return err
		}
		blob = id
		if old.state == Content && old.blob == id && old.ctime == 0 {
			// No change time to compare, so it was read again to find out.
			// The same bytes are the same version, seen once more.
			_, err := tx.Exec("UPDATE versions SET read_at = ?, seen_at = 0 WHERE id = ?", r.readAt.UnixNano(), old.version)
			return err
		}
	}
	var size, mtime, ctime, ino, mode int64
	changed := r.changedAt
	if r.info != nil {
		size, mtime, mode = r.info.Size(), r.info.ModTime().UnixNano(), int64(r.info.Mode())
		ino, _ = identity(r.info)
		if !r.changedAt.IsZero() {
			ctime = r.changedAt.UnixNano()
			// A disk that keeps whole seconds cannot show a second change
			// within the same one. Look again next time.
			if r.changedAt.Nanosecond() == 0 && r.readAt.Sub(r.changedAt) < 2*time.Second {
				ctime = 0
			}
		}
	}
	// No change time, or one after the read (a clock moved): all that is
	// known is the moment of the read.
	if changed.IsZero() || changed.After(r.readAt) {
		changed = r.readAt
	}
	_, err := tx.Exec(`INSERT INTO versions (file, state, blob, reason, changed_at, read_at, size, mtime, ctime, ino, mode)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, fileID, r.state, blob, r.reason, changed.UnixNano(), r.readAt.UnixNano(), size, mtime, ctime, ino, mode)
	return err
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
// those in commits made after since.
func gitChanges(ctx context.Context, dir, oldHead string, since time.Time) (head string, paths []string, err error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	git := func(args ...string) ([]byte, error) {
		// No optional locks: a status that refreshes the index would take
		// index.lock and make an agent's own git command fail.
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir, "-c", "core.fsmonitor=false", "-c", "core.quotepath=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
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
	names := func(revs ...string) ([]byte, error) {
		return git(append([]string{"log", "-z", "--format=", "--name-only", "--no-renames", "--max-count=500",
			fmt.Sprintf("--since=%d", since.Unix())}, append(revs, "--")...)...)
	}
	revs := []string{head}
	if oldHead != "" {
		revs = append(revs, "^"+oldHead)
	}
	if out, err = names(revs...); err != nil && oldHead != "" {
		out, err = names(head) // the old commit is gone from the repository
	}
	if err != nil {
		return "", nil, err
	}
	for _, rel := range strings.Split(string(out), "\x00") {
		add(strings.TrimPrefix(rel, "\n"))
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
