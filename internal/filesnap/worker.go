// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package filesnap keeps the content of files that agents change.
//
// A transcript records that a script ran, not what it wrote, so files
// lost with a disk or a stray rm cannot be rebuilt from transcripts alone:
// 1.3% came back exactly in the 24 December 2026 audit's test set. This
// package looks at the disk instead. When a tool call names a path, the
// git work tree around it is scanned, and each changed file's bytes go to
// a deduplicated store that should sit on another volume.
//
// Design: docs/design/file-snapshots.md.
package filesnap

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Config is one worker's settings, resolved: absolute paths, no zeros.
type Config struct {
	Dir      string // where the store goes
	Fallback string // used while Dir is away
	Policy   Policy
	Limits   Limits
	MaxBytes int64         // size the store is pruned to
	Keep     time.Duration // how long a replaced version is kept
	MinFree  int64         // stop storing when the volume has less than this
	// Free reports the bytes available to dir's volume.
	Free func(dir string) (int64, error)
	// Reach says why dir cannot be used now, or nil. It must not hang.
	Reach func(dir string) error
}

// Pace of the scans. A tree is scanned soon after a call names it, and
// kept under watch for a while, since a command left running goes on
// changing files. Both gaps stretch with the cost of the tree's last
// scan, so a huge tree cannot take over the machine.
const (
	touchGap    = 3 * time.Second
	watchGap    = time.Minute
	watchFor    = 30 * time.Minute
	touchCost   = 10
	watchCost   = 30
	scanWorkers = 2
	pruneEvery  = time.Hour
	retryDest   = time.Minute
)

type watch struct {
	tree
	touched  time.Time // last call that named it
	due      bool      // touched since the last scan began
	named    map[string]bool
	ended    time.Time
	took     time.Duration
	scanning bool
	err      error
	failed   time.Time // first failure since the last success
}

func (w *watch) next() time.Time {
	if w.due {
		return w.ended.Add(max(touchGap, touchCost*w.took))
	}
	return w.ended.Add(max(watchGap, watchCost*w.took))
}

// Worker follows tool calls and scans what they touch.
type Worker struct {
	cfg Config

	mu      sync.Mutex
	db      *DB
	dir     string // the directory db is in
	away    error  // why Dir is not in use
	last    error  // why nothing is being stored
	trees   map[string]*watch
	scans   int
	stored  int
	busy    time.Duration
	started time.Time
}

// NewWorker returns a worker for cfg. Roots are resolved through links
// once, because scans compare real paths.
func NewWorker(cfg Config) *Worker {
	for _, list := range []*[]string{&cfg.Policy.Roots, &cfg.Policy.Exclude} {
		var real []string
		for _, p := range *list {
			if r, err := filepath.EvalSymlinks(p); err == nil {
				p = r
			}
			real = append(real, filepath.Clean(p))
		}
		*list = real
	}
	// The store must not take snapshots of itself.
	for _, d := range []string{cfg.Dir, cfg.Fallback} {
		if d != "" {
			cfg.Policy.Exclude = append(cfg.Policy.Exclude, d)
		}
	}
	return &Worker{cfg: cfg, trees: map[string]*watch{}, started: time.Now()}
}

// Run follows feed until ctx ends.
func (w *Worker) Run(ctx context.Context, next func(context.Context) ([]string, error)) {
	defer w.closeStore()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var opened, pruned time.Time
	var scans sync.WaitGroup
	defer scans.Wait()
	slots := make(chan struct{}, scanWorkers)
	resumed := false
	for {
		if now := time.Now(); now.Sub(opened) >= retryDest {
			opened = now
			// The store must not change under a running scan.
			if w.wantsReopen() {
				scans.Wait()
				w.openStore()
			}
			if !resumed && w.store() != nil {
				resumed = true
				w.resume(now)
			}
		}
		paths, err := next(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("file snapshots: cannot read new tool calls", "err", err)
		}
		w.Touch(paths, time.Now())
		if db := w.store(); db != nil {
			if time.Since(pruned) >= pruneEvery {
				pruned = time.Now()
				if n, err := db.Prune(pruned.Add(-w.cfg.Keep), w.cfg.MaxBytes); err != nil {
					slog.Warn("file snapshots: prune failed", "err", err)
				} else if n > 0 {
					slog.Info("file snapshots: pruned", "versions", n)
				}
			}
			for {
				t := w.take(time.Now())
				if t == nil {
					break
				}
				select {
				case slots <- struct{}{}:
				case <-ctx.Done():
					return
				}
				scans.Add(1)
				go func() {
					defer func() { <-slots; scans.Done() }()
					w.scan(ctx, db, t)
				}()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// Touch notes that calls named these paths.
func (w *Worker) Touch(paths []string, now time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, p := range paths {
		p = real(p)
		t, ok := w.cfg.Policy.findTree(p)
		if !ok {
			continue
		}
		e := w.trees[t.path]
		if !t.git {
			// No repository says which files here matter, so only the
			// ones a call names are kept.
			if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() {
				if e == nil {
					continue
				}
			}
		}
		if e == nil {
			e = &watch{tree: t, named: map[string]bool{}}
			w.trees[t.path] = e
		}
		e.touched, e.due = now, true
		if !t.git {
			e.named[p] = true
		}
	}
}

// real resolves the links in a path, as far as the path exists.
func real(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	parent := filepath.Dir(p)
	if parent == p {
		return p
	}
	return filepath.Join(real(parent), filepath.Base(p))
}

// take claims the tree that has waited longest, if any is due.
func (w *Worker) take(now time.Time) *watch {
	w.mu.Lock()
	defer w.mu.Unlock()
	var best *watch
	for path, e := range w.trees {
		if e.scanning {
			continue
		}
		if !e.due && now.Sub(e.touched) > watchFor {
			// A failure stays on show for a day.
			if e.err == nil || now.Sub(e.touched) > 24*time.Hour {
				delete(w.trees, path)
			}
			continue
		}
		if now.Before(e.next()) {
			continue
		}
		if best == nil || e.due && !best.due || e.due == best.due && e.ended.Before(best.ended) {
			best = e
		}
	}
	if best != nil {
		best.scanning, best.due = true, false
	}
	return best
}

func (w *Worker) scan(ctx context.Context, db *DB, e *watch) {
	w.mu.Lock()
	named := make([]string, 0, len(e.named))
	for p := range e.named {
		named = append(named, p)
	}
	w.mu.Unlock()

	var res Result
	err := w.space()
	begun := time.Now()
	if err == nil {
		s := &Scanner{db: db, policy: w.cfg.Policy, limits: w.cfg.Limits}
		res, err = s.Scan(ctx, e.tree, named)
	}
	if ctx.Err() != nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	e.scanning, e.ended, e.took = false, time.Now(), time.Since(begun)
	w.scans++
	w.busy += e.took
	w.stored += res.Stored
	if err != nil {
		if e.err == nil {
			e.failed = e.ended
			slog.Warn("file snapshots: scan failed", "tree", e.path, "err", err)
		}
		e.err = err
		return
	}
	e.err, e.failed = nil, time.Time{}
	if res.Waiting > 0 {
		e.due = true
	}
	for _, p := range named {
		delete(e.named, p) // the store knows it now
	}
}

func (w *Worker) space() error {
	if w.cfg.Free == nil || w.cfg.MinFree <= 0 {
		return nil
	}
	w.mu.Lock()
	dir := w.dir
	w.mu.Unlock()
	free, err := w.cfg.Free(dir)
	if err == nil && free < w.cfg.MinFree {
		return fmt.Errorf("%s has %d MiB free, under the %d MiB kept clear", dir, free>>20, w.cfg.MinFree>>20)
	}
	return nil
}

func (w *Worker) store() *DB {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.db
}

func (w *Worker) reach(dir string) error {
	parent := filepath.Dir(dir)
	if w.cfg.Reach != nil {
		return w.cfg.Reach(parent)
	}
	_, err := os.Stat(parent)
	return err
}

// wantsReopen reports whether the store in use is the wrong one: none, the
// fallback while Dir is back, or one whose file has gone.
func (w *Worker) wantsReopen() bool {
	w.mu.Lock()
	db, dir := w.db, w.dir
	w.mu.Unlock()
	want := w.cfg.Dir
	if w.reach(want) != nil {
		want = w.cfg.Fallback
	}
	if db == nil || dir != want {
		return true
	}
	_, err := os.Stat(db.Path())
	return errors.Is(err, fs.ErrNotExist)
}

func (w *Worker) openStore() {
	w.closeStore()
	try := func(dir string) (*DB, error) {
		if dir == "" {
			return nil, errors.New("no directory")
		}
		if err := w.reach(dir); err != nil {
			return nil, err
		}
		return Create(dir)
	}
	dir := w.cfg.Dir
	db, away := try(dir)
	err := away
	if away != nil && w.cfg.Fallback != "" {
		dir = w.cfg.Fallback
		db, err = try(dir)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if away != nil && w.away == nil {
		slog.Warn("file snapshots: the configured directory is away", "dir", w.cfg.Dir, "err", away, "using", dir)
	}
	w.away, w.last = away, err
	if err != nil {
		return
	}
	w.db, w.dir = db, dir
	// Every tree under watch is new to this store, or out of date in it.
	for _, e := range w.trees {
		e.due = true
	}
	slog.Info("file snapshots: storing", "dir", dir, "roots", w.cfg.Policy.Roots)
}

func (w *Worker) closeStore() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.db != nil {
		w.db.Close()
	}
	w.db, w.dir = nil, ""
}

// resume rescans what was active when the daemon last stopped.
func (w *Worker) resume(now time.Time) {
	db := w.store()
	rows, err := db.db.Query("SELECT path, git FROM trees WHERE verified_at > ?", now.Add(-24*time.Hour).UnixNano())
	if err != nil {
		slog.Warn("file snapshots: cannot resume", "err", err)
		return
	}
	defer rows.Close()
	w.mu.Lock()
	defer w.mu.Unlock()
	for rows.Next() {
		var t tree
		if err := rows.Scan(&t.path, &t.git); err != nil {
			return
		}
		// A tree deleted while the daemon was down is scanned too: that
		// scan records the loss.
		if w.trees[t.path] == nil && w.cfg.Policy.Root(t.path) != "" {
			w.trees[t.path] = &watch{tree: t, named: map[string]bool{}, touched: now, due: true}
		}
	}
}

// Status is what the worker is doing.
type Status struct {
	Dir      string        `json:"dir"`            // in use; empty when nothing is stored
	Away     string        `json:"away,omitempty"` // why the configured directory is not in use
	Err      string        `json:"error,omitempty"`
	Usage    Usage         `json:"usage"`
	Watching int           `json:"watching"`
	Scans    int           `json:"scans"`
	Stored   int           `json:"stored"`
	Busy     time.Duration `json:"busy_ns"`
	Failing  []string      `json:"failing,omitempty"` // "tree: why", failing for longer than FailingFor
}

// FailingFor is how long a tree's scans may fail before Status says so.
const FailingFor = 5 * time.Minute

// Status reports the worker's state.
func (w *Worker) Status() Status {
	w.mu.Lock()
	st := Status{Dir: w.dir, Watching: len(w.trees), Scans: w.scans, Stored: w.stored, Busy: w.busy}
	if w.away != nil {
		st.Away = w.away.Error()
	}
	if w.last != nil {
		st.Err = w.last.Error()
	}
	for _, e := range w.trees {
		if e.err != nil && time.Since(e.failed) >= FailingFor {
			st.Failing = append(st.Failing, e.path+": "+e.err.Error())
		}
	}
	dir := w.dir
	w.mu.Unlock()
	sort.Strings(st.Failing)
	if dir != "" {
		// A connection of its own: the worker's one may be mid-scan.
		if db, err := OpenRead(dir); err == nil {
			st.Usage, err = db.Usage()
			db.Close()
			if err != nil {
				st.Err = err.Error()
			}
		} else {
			st.Err = err.Error()
		}
	}
	return st
}
