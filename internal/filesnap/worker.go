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
	"strings"
	"sync"
	"sync/atomic"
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
	retryGap    = 10 * time.Minute // for a tree that fails, after watchFor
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
	begun    time.Time // when the running scan began
	err      error
	failed   time.Time // first failure since the last success
}

// next is when the tree is to be scanned again.
func (w *watch) next() time.Time {
	switch {
	case w.due:
		return w.ended.Add(max(touchGap, touchCost*w.took))
	case w.err != nil && w.ended.Sub(w.touched) > watchFor:
		return w.ended.Add(max(retryGap, watchCost*w.took))
	}
	return w.ended.Add(max(watchGap, watchCost*w.took))
}

// session is one open store with the work going on in it. A volume that
// stops answering strands that work: the worker leaves it behind and goes
// on with another store, and the last one out closes this.
type session struct {
	db      *DB
	dir     string
	work    sync.WaitGroup
	slots   chan struct{}
	placed  map[string]map[string]placed // by tree; see guard.memo
	pruning atomic.Bool
}

// Worker follows tool calls and scans what they touch.
//
// mu is never held while a disk is waited for, so that Status always
// answers.
type Worker struct {
	cfg Config

	mu      sync.Mutex
	policy  Policy // cfg.Policy, resolved
	refused error  // what is wrong with its roots
	open    *session
	away    error // why Dir is not in use
	last    error // why nothing is being stored
	low     error // why nothing is being added: the volume is nearly full
	trees   map[string]*watch
	usage   Usage
	scans   int
	stored  int
	busy    time.Duration
	started time.Time
	beat    time.Time // when the loop last came round
}

// NewWorker returns a worker for cfg. It does not touch the disk, which
// may not answer.
func NewWorker(cfg Config) *Worker {
	return &Worker{cfg: cfg, trees: map[string]*watch{}, started: time.Now()}
}

// resolve brings the policy up to date with the links on the disk.
func (w *Worker) resolve() {
	p := w.cfg.Policy
	p.Exclude = append([]string(nil), p.Exclude...)
	var stores []string
	// The store must not take snapshots of itself.
	for _, d := range []string{w.cfg.Dir, w.cfg.Fallback} {
		if d == "" {
			continue
		}
		if d = filepath.Clean(d); w.reach(d) == nil {
			p.Exclude = append(p.Exclude, d)
		} else {
			stores = append(stores, d) // not there to resolve, or to read
		}
	}
	p, err := p.resolved()
	p.Exclude = append(p.Exclude, stores...)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil && w.refused == nil {
		slog.Warn("file snapshots: check the roots", "err", err)
	}
	w.policy, w.refused = p, err
}

// Run follows feed until ctx ends.
func (w *Worker) Run(ctx context.Context, next func(context.Context) ([]string, error)) {
	defer w.closeStore(true)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var checked, pruned time.Time
	resumed := false
	for {
		now := time.Now()
		w.mu.Lock()
		w.beat = now
		w.mu.Unlock()
		if now.Sub(checked) >= retryDest {
			checked = now
			w.resolve()
			if w.wantsReopen() {
				w.openStore()
			}
			w.space(w.session())
			if s := w.session(); s != nil && !resumed {
				resumed = true
				w.resume(s, now)
			}
		}
		paths, err := next(ctx)
		if err != nil && ctx.Err() == nil {
			slog.Warn("file snapshots: cannot read new tool calls", "err", err)
		}
		w.Touch(paths, time.Now())
		if s := w.session(); s != nil {
			if time.Since(pruned) >= pruneEvery && s.pruning.CompareAndSwap(false, true) {
				pruned = time.Now()
				s.work.Add(1)
				go func() {
					defer s.work.Done()
					defer s.pruning.Store(false)
					w.prune(s)
				}()
			}
			w.dispatch(ctx, s)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// dispatch starts the scans that are due, as far as there are slots.
func (w *Worker) dispatch(ctx context.Context, s *session) {
	for ctx.Err() == nil {
		select {
		case s.slots <- struct{}{}:
		default:
			return
		}
		t := w.take(time.Now())
		if t == nil {
			<-s.slots
			return
		}
		s.work.Add(1)
		go func() {
			defer s.work.Done()
			defer func() { <-s.slots }()
			w.scan(ctx, s, t)
		}()
	}
}

func (w *Worker) prune(s *session) {
	n, err := s.db.Prune(time.Now().Add(-w.cfg.Keep), w.cfg.MaxBytes)
	if err != nil {
		slog.Warn("file snapshots: prune failed", "err", err)
	} else if n > 0 {
		slog.Info("file snapshots: pruned", "versions", n)
	}
	w.measure(s)
}

// measure notes what the store holds, for Status.
func (w *Worker) measure(s *session) {
	u, err := s.db.Usage()
	if err != nil {
		slog.Warn("file snapshots: cannot measure the store", "err", err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open == s {
		w.usage = u
	}
}

// Touch notes that calls named these paths.
func (w *Worker) Touch(paths []string, now time.Time) {
	w.mu.Lock()
	policy := w.policy
	w.mu.Unlock()
	type touch struct {
		tree
		path    string
		regular bool
	}
	var touches []touch
	for _, p := range paths {
		p = real(p)
		if t, ok := policy.findTree(p); ok {
			fi, err := os.Lstat(p)
			touches = append(touches, touch{t, p, err == nil && fi.Mode().IsRegular()})
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, t := range touches {
		e := w.trees[t.tree.path]
		if e == nil {
			// Outside a repository nothing says which files matter, so
			// only the ones a call names are kept.
			if !t.git && !t.regular {
				continue
			}
			e = &watch{tree: t.tree, named: map[string]bool{}}
			w.trees[t.tree.path] = e
		}
		e.touched, e.due = now, true
		if !t.git {
			e.named[t.path] = true
		}
	}
}

// take claims the tree that has waited longest, if any is due.
func (w *Worker) take(now time.Time) *watch {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.low != nil {
		return nil // they stay due
	}
	var best *watch
	for path, e := range w.trees {
		if e.scanning {
			continue
		}
		// After its last call a tree is watched for a while. One whose
		// scans fail is tried for a day, and stays on show meanwhile.
		if quiet := now.Sub(e.touched); !e.due && quiet > watchFor && (e.err == nil || quiet > 24*time.Hour) {
			delete(w.trees, path)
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
		best.scanning, best.due, best.begun = true, false, now
	}
	return best
}

func (w *Worker) scan(ctx context.Context, s *session, e *watch) {
	low := w.space(s)
	w.mu.Lock()
	if low {
		e.scanning, e.due = false, true
		w.mu.Unlock()
		return
	}
	named := make([]string, 0, len(e.named))
	for p := range e.named {
		named = append(named, p)
	}
	if s.placed[e.path] == nil {
		s.placed[e.path] = map[string]placed{}
	}
	sc := &Scanner{db: s.db, policy: w.policy, limits: w.cfg.Limits, placed: s.placed[e.path]}
	w.mu.Unlock()

	begun := time.Now()
	res, err := sc.Scan(ctx, e.tree, named)
	if ctx.Err() != nil {
		return
	}
	if res.Stored > 0 {
		w.measure(s)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	e.scanning, e.ended, e.took = false, time.Now(), time.Since(begun)
	w.scans++
	w.busy += e.took
	w.stored += res.Stored
	if errors.Is(err, errOutside) {
		if w.trees[e.path] == e {
			delete(w.trees, e.path)
		}
		return
	}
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

// space notes whether the store's volume has room, and reports whether it
// is too low.
func (w *Worker) space(s *session) bool {
	var low error
	if s != nil && w.cfg.Free != nil && w.cfg.MinFree > 0 {
		if free, err := w.cfg.Free(s.dir); err == nil && free < w.cfg.MinFree {
			low = fmt.Errorf("%s has %d MiB free, under the %d MiB kept clear", s.dir, free>>20, w.cfg.MinFree>>20)
		}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open == s {
		if low != nil && w.low == nil {
			slog.Warn("file snapshots: stopped", "err", low)
		}
		w.low = low
	}
	return low != nil
}

func (w *Worker) session() *session {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.open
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
	s := w.session()
	want := w.cfg.Dir
	if w.reach(want) != nil && w.cfg.Fallback != "" {
		want = w.cfg.Fallback
	}
	if s == nil || s.dir != want {
		return true
	}
	if w.reach(want) != nil {
		return true
	}
	_, err := os.Stat(s.db.Path())
	return errors.Is(err, fs.ErrNotExist)
}

func (w *Worker) openStore() {
	w.closeStore(false)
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
	var s *session
	if err == nil {
		s = &session{db: db, dir: dir, slots: make(chan struct{}, scanWorkers), placed: map[string]map[string]placed{}}
	}
	w.mu.Lock()
	if away != nil && w.away == nil {
		slog.Warn("file snapshots: the configured directory is away", "dir", w.cfg.Dir, "err", away, "using", dir)
	}
	w.away, w.last = away, err
	w.open, w.usage = s, Usage{}
	if s != nil {
		// Every tree under watch is new to this store, or out of date in
		// it. A scan left behind in the old one keeps the old entry.
		for path, e := range w.trees {
			named := make(map[string]bool, len(e.named))
			for p := range e.named {
				named[p] = true
			}
			w.trees[path] = &watch{tree: e.tree, touched: e.touched, due: true, named: named}
		}
		slog.Info("file snapshots: storing", "dir", dir, "roots", w.policy.Roots)
	}
	w.mu.Unlock()
	if s != nil {
		w.measure(s)
	}
}

// closeStore lets go of the store, which closes when the work in it has
// ended. Only wait waits for that.
func (w *Worker) closeStore(wait bool) {
	w.mu.Lock()
	s := w.open
	w.open = nil
	w.mu.Unlock()
	if s == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.work.Wait()
		s.db.Close()
	}()
	if wait {
		<-done
	}
}

// resume rescans what was active when the daemon last stopped.
func (w *Worker) resume(s *session, now time.Time) {
	trees, err := s.db.activeSince(now.Add(-24 * time.Hour))
	if err != nil {
		slog.Warn("file snapshots: cannot resume", "err", err)
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, t := range trees {
		// A tree deleted while the daemon was down is scanned too: that
		// scan records the loss.
		if w.trees[t.path] == nil && w.policy.covers(t.path) {
			w.trees[t.path] = &watch{tree: t, named: map[string]bool{}, touched: now, due: true}
		}
	}
}

// activeSince lists the trees scanned after from.
func (d *DB) activeSince(from time.Time) ([]tree, error) {
	rows, err := d.db.Query("SELECT path, git FROM trees WHERE verified_at > ?", from.UnixNano())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tree
	for rows.Next() {
		var t tree
		if err := rows.Scan(&t.path, &t.git); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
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

// stuckFor is how long a scan, or one round of the loop, may take before
// Status calls it stuck. git gets gitTimeout for each of its few calls.
const stuckFor = 5 * gitTimeout

// Status reports the worker's state from memory. It never touches a disk:
// it has to answer when one does not.
func (w *Worker) Status() Status {
	w.mu.Lock()
	defer w.mu.Unlock()
	st := Status{Watching: len(w.trees), Scans: w.scans, Stored: w.stored, Busy: w.busy, Usage: w.usage}
	if w.open != nil {
		st.Dir = w.open.dir
	}
	if w.away != nil {
		st.Away = w.away.Error()
	}
	now := time.Now()
	var stuck error
	if w.beat.IsZero() {
		if long := now.Sub(w.started); long > stuckFor {
			stuck = fmt.Errorf("not started after %s", long.Round(time.Minute))
		}
	} else if long := now.Sub(w.beat); long > stuckFor {
		stuck = fmt.Errorf("stuck for %s; a disk may not be answering", long.Round(time.Minute))
	}
	var why []string
	for _, err := range []error{stuck, w.last, w.low, w.refused} {
		if err != nil {
			why = append(why, err.Error())
		}
	}
	st.Err = strings.Join(why, "; ")
	for _, e := range w.trees {
		switch {
		case e.scanning && now.Sub(e.begun) > stuckFor:
			st.Failing = append(st.Failing, fmt.Sprintf("%s: a scan has been running for %s; a disk may not be answering", e.path, now.Sub(e.begun).Round(time.Minute)))
		case e.err != nil && now.Sub(e.failed) >= FailingFor:
			st.Failing = append(st.Failing, e.path+": "+e.err.Error())
		}
	}
	sort.Strings(st.Failing)
	return st
}
