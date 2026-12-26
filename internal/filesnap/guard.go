// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Everything this package learns about a file it learns through a guard,
// which walks down from a configured root one directory at a time and
// refuses a link at every step. So the path a rule was asked about is the
// path that is read, whatever has been swapped for a link since, and no
// caller has to check for that itself.

// errOutside: the policy does not cover the path.
var errOutside = errors.New("outside the configured roots, or excluded")

// awayError: the root the path is under is not there, or not itself. Its
// files are not deleted; nothing is known about them.
type awayError struct{ why error }

func (e awayError) Error() string { return "root is away: " + e.why.Error() }
func (e awayError) Unwrap() error { return e.why }

func isAway(err error) bool {
	var a awayError
	return errors.As(err, &a)
}

// linkError: a link stands where a directory of the path was.
type linkError struct{ path string }

func (e linkError) Error() string { return e.path + " is a link" }

// notDirError: a file stands where a directory of the path was.
type notDirError struct{ path string }

func (e notDirError) Error() string { return e.path + " is not a directory" }

// gone reports whether err means that no file is at the path. A root that
// is away says nothing about its files.
func gone(err error) bool {
	if isAway(err) {
		return false
	}
	var link linkError
	var file notDirError
	return errors.Is(err, fs.ErrNotExist) || errors.As(err, &link) || errors.As(err, &file)
}

// placed is a directory as last seen at a path. A file's change time says
// how long its bytes have held, and nothing of how long the file has been
// at this path: renaming a directory above it leaves the file untouched.
// The directory's own change time says that, as a rename sets it.
type placed struct {
	info  os.FileInfo
	since time.Time // at this path since then or earlier
}

type level struct {
	path  string
	dir   *os.Root
	since time.Time // the newest placed.since from the root down
}

// guard holds the directories down to the last one asked for open, so
// that going through a sorted list of paths opens each of them once.
type guard struct {
	policy Policy
	// memo is by directory path. It outlives the guard: a directory seen
	// here by the last scan and still the same one has not been replaced,
	// however many entries it has gained.
	memo       map[string]placed
	changeTime func(path string, fi os.FileInfo) time.Time // nil: identity
	now        func() time.Time
	stack      []level
}

func (g *guard) close() {
	for len(g.stack) > 0 {
		g.pop()
	}
}

func (g *guard) pop() {
	n := len(g.stack) - 1
	g.stack[n].dir.Close()
	g.stack = g.stack[:n]
}

// look returns what is at path, itself not followed if it is a link, and
// the time since when that has been the file at that path. The bytes may
// have changed later: that is the change time's to say.
func (g *guard) look(path string) (os.FileInfo, time.Time, error) {
	l, err := g.enter(filepath.Dir(path))
	if err != nil {
		return nil, time.Time{}, err
	}
	fi, err := l.dir.Lstat(filepath.Base(path))
	if err == nil && (g.policy.Root(path) == "" || g.policy.excluded(fi)) {
		err = errOutside
	}
	return fi, l.since, err
}

// read returns up to limit bytes of the file look found at path.
func (g *guard) read(path string, found os.FileInfo, limit int64) ([]byte, error) {
	l, err := g.enter(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	f, err := l.dir.OpenFile(filepath.Base(path), os.O_RDONLY|openFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() || !os.SameFile(fi, found) {
		return nil, errors.New("replaced while it was opened")
	}
	return io.ReadAll(io.LimitReader(f, limit))
}

// enter opens dir, or returns the reason it is not to be read.
func (g *guard) enter(dir string) (level, error) {
	root := g.policy.Root(dir)
	if root == "" {
		return level{}, errOutside
	}
	if len(g.stack) > 0 && g.stack[0].path != root {
		g.close()
	}
	for len(g.stack) > 0 && !Within(dir, g.stack[len(g.stack)-1].path) {
		g.pop()
	}
	if len(g.stack) == 0 {
		if err := g.openRoot(root); err != nil {
			return level{}, err
		}
	}
	at := g.stack[len(g.stack)-1]
	rest := strings.Trim(strings.TrimPrefix(dir, at.path), string(filepath.Separator))
	if rest == "" {
		return at, nil
	}
	for _, name := range strings.Split(rest, string(filepath.Separator)) {
		path := filepath.Join(at.path, name)
		fi, err := at.dir.Lstat(name)
		switch {
		case err != nil:
			return level{}, err
		case fi.Mode()&os.ModeSymlink != 0:
			return level{}, linkError{path}
		case !fi.IsDir():
			return level{}, notDirError{path}
		}
		d, err := at.dir.OpenRoot(name)
		if err != nil {
			return level{}, err
		}
		if err := g.push(path, d, fi); err != nil {
			return level{}, err
		}
		at = g.stack[len(g.stack)-1]
	}
	return at, nil
}

func (g *guard) openRoot(root string) error {
	// The root was resolved when the policy was. It must still be a real
	// path, and must not have become the home folder.
	if now, err := filepath.EvalSymlinks(root); err != nil {
		return awayError{err}
	} else if now != root {
		return awayError{linkError{root}}
	}
	if err := g.policy.tooBroad(root); err != nil {
		return awayError{err}
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return awayError{err}
	}
	d, err := os.OpenRoot(root)
	if err != nil {
		return awayError{err}
	}
	if err := g.push(root, d, fi); err != nil {
		return awayError{err}
	}
	return nil
}

// push takes d as the directory at path if it is the one found there.
func (g *guard) push(path string, d *os.Root, found os.FileInfo) error {
	fi, err := d.Stat(".")
	if err == nil && !os.SameFile(fi, found) {
		err = fmt.Errorf("%s was replaced while it was opened", path)
	}
	if err == nil && g.policy.excluded(fi) {
		err = errOutside
	}
	if err != nil {
		d.Close()
		return err
	}
	l := level{path: path, dir: d, since: g.placedSince(path, fi)}
	if n := len(g.stack); n > 0 && g.stack[n-1].since.After(l.since) {
		l.since = g.stack[n-1].since
	}
	g.stack = append(g.stack, l)
	return nil
}

func (g *guard) placedSince(path string, fi os.FileInfo) time.Time {
	if g.changeTime != nil {
		return time.Time{} // a replay of the past, on directories made now
	}
	if p, ok := g.memo[path]; ok && os.SameFile(p.info, fi) {
		return p.since
	}
	since, now := changeTime(fi), g.now()
	if since = since.Add(clockTick); since.After(now) || changeTime(fi).IsZero() {
		since = now
	}
	if g.memo != nil {
		g.memo[path] = placed{fi, since}
	}
	return since
}

// changeTime is the kernel's record of the file's last change, or zero
// where there is none to rely on. A disk that keeps whole seconds cannot
// show a second change within the same one, and FAT gives the modification
// time for it, which any program can set.
func changeTime(fi os.FileInfo) time.Time {
	if _, c := identity(fi); c.Nanosecond() != 0 {
		return c
	}
	return time.Time{}
}
