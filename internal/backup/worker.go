// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ActivityProvider reports the wall-clock time of the most recent write
// activity. The worker reads this to detect a quiescent window before
// snapshotting. The zero Time is interpreted as "no activity yet" —
// fully quiescent.
type ActivityProvider interface {
	LastWriteAt() time.Time
}

// QuietDeadline is how long a nightly attempt waits for Quiescence of
// inactivity before it takes the snapshot regardless (🎯T223).
//
// The wait is a courtesy to ingest, not a correctness condition:
// VACUUM INTO reads inside one transaction, so the snapshot is
// consistent however busy the store is. Skipping the night instead
// lost 24 Nov 2026 to a session whose 15-minute check wrote for 7 s at
// :06, :21, :36 and :51. Its gaps were 14m53s, so a 15-minute quiet
// moment never came, and the newest backup aged past MaxAge. A store
// that is never quiet is still owed its nightly snapshot.
const QuietDeadline = time.Hour

// Worker is the periodic backup goroutine. Constructed by NewWorker and
// driven by Run; cancel its context to stop. Concurrency model: a single
// Run call is in flight at a time; the registry starts one worker per
// daemon process.
type Worker struct {
	src         string
	dir         string
	statusDir   string // where StatusFile lives; dir unless Config.StatusDir says otherwise
	stagingDir  string // where a snapshot goes while dir does not answer (🎯T201); "" disables
	retention   Retention
	windowStart time.Duration // offset from midnight, e.g. 3h for 03:00
	windowEnd   time.Duration // offset from midnight, e.g. 4h for 04:00
	quiescence  time.Duration
	activity    ActivityProvider
	rng         *rand.Rand
	// pollInterval gates how often the worker re-checks for quiescence
	// inside the daily window. Test hook so we can run a fast version
	// in unit tests; production uses time.Minute.
	pollInterval time.Duration
	// quietDeadline is how long an attempt waits for a quiet moment
	// before snapshotting regardless: QuietDeadline, shortened in tests.
	quietDeadline time.Duration
	// lastSuccess is when the most recent successful daily snapshot
	// started, loaded from StatusFile at startup and updated after each
	// success. scheduleNext reads it so a window that has already
	// produced its snapshot is not used again — by this process, or by
	// one that restarted inside the window.
	lastSuccess time.Time
	// owedSince is when a daily attempt was skipped because the
	// destination was away, or zero when nothing is owed. While it is
	// set the worker polls for the destination and takes the snapshot
	// once it is back, without waiting for the next window. Loaded from
	// StatusFile at startup, so the debt survives a restart.
	owedSince time.Time
}

// Config bundles the parameters a Worker needs. Resolved from
// store.BackupConfig at construction time so the worker doesn't depend
// on the store package.
type Config struct {
	SrcPath      string           // path to mnemo.db
	Dir          string           // backup directory
	StatusDir    string           // where StatusFile lives (empty → Dir); see BackupArgs.StatusDir
	StagingDir   string           // staging for an absent Dir (🎯T201); empty disables staging
	Keep         int              // daily + pre-migration backups to retain
	KeepManual   int              // manual backups to retain, in their own pool (0 → DefaultKeepManual)
	WindowStart  time.Duration    // offset from midnight (e.g. 3h)
	WindowEnd    time.Duration    // offset from midnight (e.g. 4h)
	Quiescence   time.Duration    // min idle period before snapshotting
	Activity     ActivityProvider // reads LastWriteAt for quiescence
	PollInterval time.Duration    // re-check cadence inside the window (default 1m)
	Seed         uint64           // RNG seed; 0 → time-based
}

// NewWorker constructs a Worker from cfg. Returns an error if cfg fields
// are missing or unusable. Doesn't start the worker — call Run.
func NewWorker(cfg Config) (*Worker, error) {
	if cfg.SrcPath == "" {
		return nil, fmt.Errorf("backup.NewWorker: SrcPath is required")
	}
	if cfg.Dir == "" {
		return nil, fmt.Errorf("backup.NewWorker: Dir is required")
	}
	if cfg.Keep <= 0 {
		return nil, fmt.Errorf("backup.NewWorker: Keep must be >0, got %d", cfg.Keep)
	}
	if cfg.WindowEnd <= cfg.WindowStart {
		return nil, fmt.Errorf("backup.NewWorker: WindowEnd must be > WindowStart")
	}
	if cfg.Activity == nil {
		return nil, fmt.Errorf("backup.NewWorker: Activity is required")
	}
	poll := cfg.PollInterval
	if poll <= 0 {
		poll = time.Minute
	}
	seed := cfg.Seed
	if seed == 0 {
		seed = uint64(time.Now().UnixNano())
	}
	statusDir := cfg.StatusDir
	if statusDir == "" {
		statusDir = cfg.Dir
	}
	return &Worker{
		src:           cfg.SrcPath,
		dir:           cfg.Dir,
		statusDir:     statusDir,
		stagingDir:    cfg.StagingDir,
		retention:     Retention{Keep: cfg.Keep, KeepManual: cfg.KeepManual}.normalized(),
		windowStart:   cfg.WindowStart,
		windowEnd:     cfg.WindowEnd,
		quiescence:    cfg.Quiescence,
		activity:      cfg.Activity,
		rng:           rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15)),
		pollInterval:  poll,
		quietDeadline: QuietDeadline,
	}, nil
}

// Run starts the worker loop. Blocks until ctx is done.
//
// Per cycle:
//  1. Compute the next attempt time: a random instant in the next
//     [WindowStart, WindowEnd) local-time window.
//  2. Sleep until that time.
//  3. Wait for ≥Quiescence of inactivity. Poll every PollInterval. If
//     no quiescent moment arrives within QuietDeadline of the attempt
//     time, log a warning and take the snapshot anyway (🎯T223).
//  4. Snapshot into dir/Filename(TagDaily, now) and apply retention,
//     via CreateAndRetain.
//  5. Loop back to step 1. After a success that is tomorrow's window:
//     one snapshot per window. After a failure inside the window, the
//     rest of today's window is still eligible, so a transient failure
//     gets another try before the night is lost.
//
// "One per window" survives a restart: the start time of the last
// successful daily snapshot is persisted in StatusFile and read back
// here. On 20 Oct 2026 the window ran twice (03:29 and 04:01) — the
// loop rescheduled into the remainder of the same window after a
// success — and at keep=1 the second run deleted the first, along with
// the manual snapshot sharing its pool.
//
// Housekeeping — the sweep for stranded scratch files, and retention
// itself — runs at startup and again every cycle, whether or not a
// backup was taken. That independence is the point: retention used to
// run only after a SUCCESSFUL DAILY backup, so a run of failed backups,
// a disabled schedule, or a day of migrations pruned nothing while
// snapshots kept arriving (🎯T158).
//
// A destination that is away — `backup.dir` on an external volume, and
// the laptop is not at its desk — neither stops the worker nor loses the
// night (🎯T199). The attempt is recorded as a skip, nothing is written
// anywhere else, and the worker then polls for the destination and takes
// the snapshot at the first quiescent moment after it returns. Run used
// to exit for the life of the process when it could not create the
// directory at startup, so a daemon started away from the desk never
// backed up again until it was restarted.
func (w *Worker) Run(ctx context.Context) {
	if err := EnsureDir(w.dir); err != nil {
		slog.Warn("backup worker: destination not available at startup; the worker keeps "+
			"running and uses it once it is back", "dir", w.dir, "err", err)
	}
	w.adoptLegacyStatus()
	// At startup, before waiting a day for the first window: an orphan
	// from the crash that just happened should not survive until
	// tomorrow morning, and a directory over retention should come down
	// now.
	w.housekeep()
	w.loadLastSuccess()
	for {
		next := w.scheduleNext(time.Now())
		if w.owedSince.IsZero() {
			slog.Info("backup worker: next attempt scheduled", "at", next)
		} else {
			slog.Info("backup worker: next attempt scheduled; a snapshot is owed and is taken "+
				"sooner if the destination returns", "at", next, "owed_since", w.owedSince)
		}
		catchUp, ok := w.waitForAttempt(ctx, next)
		if !ok {
			return
		}
		if catchUp {
			slog.Info("backup worker: destination is back; taking the snapshot it missed",
				"dir", w.dir, "owed_since", w.owedSince)
		}
		// Housekeeping first, so it happens even on a day the backup
		// itself is skipped for lack of a quiescent window.
		w.housekeep()
		w.attemptBackup(ctx)
	}
}

// waitForAttempt blocks until next. While a snapshot is owed to a
// destination that was away it also polls, every pollInterval, for that
// destination's return, and reports catchUp when the owed snapshot
// should be taken now. ok is false when ctx ended first.
func (w *Worker) waitForAttempt(ctx context.Context, next time.Time) (catchUp, ok bool) {
	if !w.owedSince.IsZero() {
		tick := time.NewTicker(w.pollInterval)
		defer tick.Stop()
		for !w.owedSince.IsZero() {
			if !time.Now().Before(next) {
				return false, true
			}
			if EnsureDir(w.dir) == nil && w.stillOwed() {
				return true, true
			}
			select {
			case <-ctx.Done():
				return false, false
			case <-tick.C:
			}
		}
	}
	select {
	case <-ctx.Done():
		return false, false
	case <-time.After(time.Until(next)):
		return false, true
	}
}

// stillOwed re-reads StatusFile before a catch-up run. A snapshot of any
// tag that succeeded after the skip — a manual backup_now taken when the
// volume was plugged back in — has already protected the store, so the
// debt is cleared and no second snapshot follows.
func (w *Worker) stillOwed() bool {
	a, ok, err := LastAttempt(w.statusDir)
	if err == nil && ok && a.lastSuccess().After(w.owedSince) {
		slog.Info("backup worker: a snapshot was taken since the destination returned; "+
			"nothing is owed", "last_success", a.lastSuccess())
		w.owedSince = time.Time{}
		if t := a.lastDailySuccess(); t.After(w.lastSuccess) {
			w.lastSuccess = t
		}
		return false
	}
	return true
}

// adoptLegacyStatus moves a StatusFile left in a custom destination into
// statusDir. Releases up to v0.116.0 kept the record beside the
// snapshots, so on the first start after an upgrade the newest attempt
// is there; without this the worker would forget last night's success
// and /health would report the older record beside the database.
func (w *Worker) adoptLegacyStatus() {
	if w.statusDir == w.dir || Away(w.dir, w.statusDir) != nil {
		return
	}
	legacy, ok, err := LastAttempt(w.dir)
	if err != nil || !ok {
		return
	}
	rec := legacy
	if cur, have, err := LastAttempt(w.statusDir); err == nil && have && cur.At.After(legacy.At) {
		rec = cur
		if t := legacy.lastDailySuccess(); t.After(rec.LastDailySuccess) {
			rec.LastDailySuccess = t
		}
		if t := legacy.lastSuccess(); t.After(rec.LastSuccess) {
			rec.LastSuccess = t
		}
	}
	if err := RecordAttempt(w.statusDir, rec); err != nil {
		slog.Warn("backup worker: cannot move the status record beside the database",
			"from", w.dir, "to", w.statusDir, "err", err)
		return
	}
	if err := removeIn(w.dir, filepath.Join(w.dir, StatusFile)); err != nil {
		slog.Warn("backup worker: cannot remove the old status record", "dir", w.dir, "err", err)
	}
}

// housekeep sweeps stranded scratch files and enforces retention,
// independently of whether a backup succeeds. Both steps log their own
// failures and neither is fatal to the worker. A destination that is
// away has nothing to sweep or prune.
func (w *Worker) housekeep() {
	// A snapshot killed while staging strands its scratch on the
	// database volume, which is the volume staging exists to spare.
	if w.stagingDir != "" {
		if _, err := SweepOrphans(w.stagingDir, DefaultOrphanAge); err != nil {
			slog.Warn("backup worker: orphan sweep of staging failed", "dir", w.stagingDir, "err", err)
		}
	}
	if Away(w.dir, w.statusDir) != nil {
		return
	}
	if _, err := SweepOrphans(w.dir, DefaultOrphanAge); err != nil {
		slog.Warn("backup worker: orphan sweep failed", "dir", w.dir, "err", err)
	}
	removed, err := GCOldest(w.dir, w.retention)
	if err != nil {
		slog.Warn("backup worker: scheduled retention failed", "dir", w.dir, "err", err)
		return
	}
	if len(removed) > 0 {
		slog.Info("backup worker: scheduled retention removed old snapshots",
			"count", len(removed), "keep", w.retention.Keep, "keep_manual", w.retention.KeepManual)
	}
}

// loadLastSuccess seeds lastSuccess from StatusFile, so a daemon that
// restarts inside a window which has already produced its snapshot does
// not take another. An unreadable or absent file means "no record",
// which errs towards taking a backup.
//
// It also restores the debt: when the latest recorded attempt is a daily
// snapshot skipped because the destination was away, that snapshot is
// still owed by this process.
func (w *Worker) loadLastSuccess() {
	a, ok, err := LastAttempt(w.statusDir)
	if err != nil {
		slog.Warn("backup worker: cannot read last attempt; assuming no prior success",
			"dir", w.statusDir, "err", err)
		return
	}
	if !ok {
		return
	}
	if t := a.lastDailySuccess(); t.After(w.lastSuccess) {
		w.lastSuccess = t
	}
	if !a.OK && a.Unavailable && a.Tag == TagDaily {
		w.owedSince = a.At
	}
}

// scheduleNext computes the next backup-attempt instant: a random time
// inside the next [windowStart, windowEnd) window relative to now, in
// the local timezone, skipping today's window if it has already
// produced a successful daily snapshot.
func (w *Worker) scheduleNext(now time.Time) time.Time {
	loc := now.Location()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
	start := today.Add(w.windowStart)
	end := today.Add(w.windowEnd)
	// A success that started at or after today's window opened is
	// today's snapshot. That includes one that ran past window_end
	// while waiting for quiescence: the window is spent either way.
	doneToday := !w.lastSuccess.IsZero() && !w.lastSuccess.Before(start)
	if !now.Before(end) || doneToday {
		// Today's window has passed or already has its snapshot; move
		// to tomorrow.
		start = start.Add(24 * time.Hour)
		end = end.Add(24 * time.Hour)
	} else if now.After(start) {
		// We're inside today's window already (daemon started during
		// the window). Aim for a random instant in the remaining span.
		start = now
	}
	spread := end.Sub(start)
	if spread <= 0 {
		// Window collapsed (window_end too close to "now"); pick
		// in the next 24h instead.
		return start.Add(24 * time.Hour)
	}
	return start.Add(time.Duration(w.rng.Int64N(int64(spread))))
}

// attemptBackup waits for quiescence then snapshots. Reports whether a
// snapshot was written; failures are logged and the worker loop
// continues regardless. A success is recorded in lastSuccess (and, via
// BackupWith, in StatusFile) so the window is not used twice.
//
// A destination that is away defers the snapshot: the skip is recorded,
// owedSince is set, and the run loop takes the snapshot when the
// destination returns. Any other failure clears the debt, so a returned
// volume that is, say, too full is not retried every poll interval; the
// usual rule applies (the rest of the window, then tomorrow).
func (w *Worker) attemptBackup(ctx context.Context) bool {
	// Before the wait for quiescence, not after: there is no point
	// waiting up to an hour for a quiet moment to write to a volume that
	// is not there. With staging (🎯T201) there is somewhere to write,
	// and CreateAndRetain decides where once the moment comes.
	if w.stagingDir == "" {
		if err := EnsureDir(w.dir); err != nil {
			slog.Warn("backup worker: snapshot deferred until the destination returns", "err", err)
			RecordUnavailable(w.statusDir, TagDaily, err)
			w.owedSince = time.Now()
			return false
		}
	}
	deadline := time.Now().Add(w.quietDeadline)
	for {
		if w.isQuiescent() {
			break
		}
		if time.Now().After(deadline) {
			slog.Warn("backup worker: no quiet moment within the deadline; taking the snapshot anyway",
				"waited", w.quietDeadline, "quiescence", w.quiescence,
				"last_write_at", w.activity.LastWriteAt())
			break
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(w.pollInterval):
		}
	}

	started := time.Now()
	res, removed, err := CreateAndRetain(w.src, w.dir, TagDaily, w.retention,
		&BackupArgs{StatusDir: w.statusDir, StagingDir: w.stagingDir})
	LogResult("backup worker", res, removed, err)
	if errors.Is(err, ErrDestinationUnavailable) {
		// Went away during the wait for quiescence; CreateAndRetain
		// recorded the skip.
		w.owedSince = started
		return false
	}
	w.owedSince = time.Time{}
	if err != nil {
		return false
	}
	w.lastSuccess = started
	return true
}

// isQuiescent reports whether enough time has passed since the last
// recorded write activity for a backup to be safe. Treats zero last-write
// (no activity yet) as fully quiescent.
func (w *Worker) isQuiescent() bool {
	last := w.activity.LastWriteAt()
	if last.IsZero() {
		return true
	}
	return time.Since(last) >= w.quiescence
}

// Info describes a single backup file on disk.
type Info struct {
	Path string
	Name string
	Tag  Tag
	Time time.Time
	Size int64
}

// List enumerates backup files in dir, parsing tag and timestamp from
// the canonical filename. Returns entries sorted newest-first.
//
// Non-matching files (.tmp, .backup-*.db scratch files, files dropped by
// the user) are silently skipped — List is a read-only inventory and
// doesn't mutate the directory.
func List(dir string) ([]Info, error) {
	entries, err := readDir(dir)
	if err != nil {
		return nil, err
	}
	var out []Info
	for _, e := range entries {
		if e.isDir || e.infoErr != nil {
			continue
		}
		tag, ts, ok := parseFilename(e.name)
		if !ok {
			continue
		}
		out = append(out, Info{
			Path: filepath.Join(dir, e.name),
			Name: e.name,
			Tag:  tag,
			Time: ts,
			Size: e.size,
		})
	}
	// Newest first.
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}

// DefaultKeepManual is how many manual snapshots retention keeps when
// the configuration does not say.
const DefaultKeepManual = 2

// Retention is the pruning policy, as two independent pools.
//
// Daily and pre-migration snapshots share the Keep pool: both are
// machine-taken, and a pre-migration snapshot is superseded by the next
// nightly one exactly as a daily is. Manual snapshots are kept apart in
// a KeepManual pool of their own, because they are taken on purpose —
// before a risky operation, say — and are useful precisely when they
// outlive the schedule. In one shared keep=1 pool the 03:29 nightly run
// on 20 Oct 2026 deleted the manual snapshot taken the evening before.
//
// The manual pool is bounded rather than exempt. Exempting manual
// snapshots from retention would make every backup_now permanent until
// someone deletes it by hand, at ~24 GB a time; an unpruned path is the
// exact defect 🎯T158 removed. Two keeps the snapshot from before a
// risky change plus one more, and caps the worst case on disk.
type Retention struct {
	Keep       int // newest daily + pre-migration snapshots to keep (≥1)
	KeepManual int // newest manual snapshots to keep; ≤0 → DefaultKeepManual
}

// normalized floors both pools: a zero or negative count must never be
// read as "retain nothing" and delete the snapshot just written.
func (r Retention) normalized() Retention {
	if r.Keep < 1 {
		r.Keep = 1
	}
	if r.KeepManual < 1 {
		r.KeepManual = DefaultKeepManual
	}
	return r
}

// GCOldest deletes the oldest backups in dir beyond the retention
// policy: the newest r.Keep daily and pre-migration snapshots and,
// separately, the newest r.KeepManual manual ones survive. Returns the
// list of removed file paths (empty if nothing to remove). Manual
// snapshots never count against r.Keep, so no amount of nightly
// activity can delete one; only a newer manual snapshot can.
func GCOldest(dir string, r Retention) ([]string, error) {
	if r.Keep < 1 {
		return nil, fmt.Errorf("GCOldest: keep must be >0, got %d", r.Keep)
	}
	r = r.normalized()
	list, err := List(dir)
	if err != nil {
		return nil, err
	}
	var scheduled, manual []Info // both newest first, as List returns
	for _, b := range list {
		if b.Tag == TagManual {
			manual = append(manual, b)
		} else {
			scheduled = append(scheduled, b)
		}
	}
	var doomed []Info
	if len(scheduled) > r.Keep {
		doomed = append(doomed, scheduled[r.Keep:]...)
	}
	if len(manual) > r.KeepManual {
		doomed = append(doomed, manual[r.KeepManual:]...)
	}
	if len(doomed) == 0 {
		return nil, nil
	}
	var removed []string
	for _, b := range doomed {
		if err := removeIn(dir, b.Path); err != nil {
			slog.Warn("backup GC: failed to remove",
				"path", b.Path, "err", err)
			continue
		}
		removed = append(removed, b.Path)
	}
	return removed, nil
}

// parseFilename inverts Filename: extracts (tag, time) from a string
// like "mnemo-daily-20260518T031742Z.db.gz". Returns ok=false on any
// shape mismatch — caller treats that as "not a backup file".
func parseFilename(name string) (Tag, time.Time, bool) {
	const prefix = "mnemo-"
	// BOTH extensions, deliberately. Retention only manages files this
	// function recognises, so a format switch that taught it the new
	// suffix and forgot the old one — or vice versa — would leave a pile
	// of snapshots invisible to GC and growing forever. That is precisely
	// how ~187 GB of unmanaged files accumulated beside a correctly
	// functioning retention pool (🎯T158).
	suffix := ""
	for _, ext := range []string{ExtZstd, ExtGzip} {
		if strings.HasSuffix(name, ext) {
			suffix = ext
			break
		}
	}
	if !strings.HasPrefix(name, prefix) || suffix == "" {
		return "", time.Time{}, false
	}
	mid := name[len(prefix) : len(name)-len(suffix)]
	// Split tag from timestamp. Timestamp is the trailing
	// YYYYMMDDTHHMMSSZ component (16 chars). Tag is everything before
	// the final dash that separates them.
	idx := strings.LastIndex(mid, "-")
	if idx < 1 || idx == len(mid)-1 {
		return "", time.Time{}, false
	}
	tag := Tag(mid[:idx])
	ts, err := time.Parse("20060102T150405Z", mid[idx+1:])
	if err != nil {
		return "", time.Time{}, false
	}
	return tag, ts, true
}

// CreateAndRetain takes a snapshot and immediately applies retention.
//
// This exists because "take a backup" and "prune old backups" were
// separate calls, and only ONE of the three call sites made both
// (🎯T158). The pre-migration path and `mnemo_ops op=backup_now` each
// created snapshots and pruned nothing, so a day of migrations — or a
// few manual backups — grew the directory without bound while the daily
// worker's retention looked healthy. At keep=1 a non-pruning path
// doubles the directory every time it runs.
//
// Fixing the two call sites would have fixed the bug; making retention
// part of taking a backup is what stops the fourth call site from
// reintroducing it. New code should reach for this, not Backup.
//
// Retention failure is reported but does not fail the backup: a snapshot
// that exists and was verified is worth more than a tidy directory, and
// the caller has already paid for it.
//
// A destination that cannot be reached, created, or that does not answer
// within AnswerTimeout is replaced by args.StagingDir when one is set
// (🎯T201): the snapshot is staged there, recorded as staged, and the
// staging directory keeps one snapshot per tag. Without a staging
// directory, or when it is unusable too, the attempt is recorded as a
// skip and returned as ErrDestinationUnavailable; nothing is written
// elsewhere.
//
// A destination that answers but lacks working space for the full build
// is handled the same way when staging has room and the destination can
// still hold the finished compressed archive: the build runs in staging,
// then replicateSpaceStaged copies only the .db.zst across, verifies it,
// and deletes the staged copy.
func CreateAndRetain(srcPath, dir string, tag Tag, r Retention, args *BackupArgs) (Result, []string, error) {
	r = r.normalized()
	var staging string
	if args != nil {
		staging = args.StagingDir
	}
	pl, err := Place(dir, staging, srcPath)
	if err != nil {
		status := statusDirFor(dir, args)
		if errors.Is(err, ErrInsufficientSpace) {
			// Space refusal, not an absent volume: record a skip and do
			// not mark the destination unavailable / owed.
			a := Attempt{At: time.Now(), Tag: tag, Skipped: true, Error: err.Error()}
			if rerr := RecordAttempt(status, a); rerr != nil {
				slog.Warn("backup: cannot record attempt", "dir", status, "err", rerr)
			}
			return Result{}, nil, err
		}
		RecordUnavailable(status, tag, err)
		return Result{}, nil, err
	}
	destPath, err := uniqueDest(pl.Dir, tag, time.Now().UTC())
	if err != nil {
		return Result{}, nil, err
	}
	a := BackupArgs{}
	if args != nil {
		a = *args
	}
	if a.StatusDir == "" {
		// The record belongs with the destination's, not the staging
		// directory's.
		a.StatusDir = dir
	}
	if pl.Staged {
		a.StagedBecause = pl.Cause
		if errors.Is(pl.Cause, ErrInsufficientSpace) {
			slog.Warn("backup: destination lacks working space; staging the snapshot on the database volume",
				"staging", pl.Dir, "dest", dir, "cause", pl.Cause)
		} else {
			slog.Warn("backup: destination not answering; staging the snapshot on the database volume",
				"staging", pl.Dir, "cause", pl.Cause)
		}
	}
	res, err := BackupWith(srcPath, destPath, &a)
	if err != nil {
		if pl.Staged && errors.Is(err, ErrInsufficientSpace) {
			// Neither the destination nor staging can take it; the
			// worker owes the snapshot to the destination's return.
			err = fmt.Errorf("%w; staging refused: %w", pl.Cause, err)
		}
		return Result{}, nil, err
	}
	removed, gcErr := RetainPlaced(pl, tag, res.Path, r)
	if gcErr != nil {
		slog.Warn("backup: snapshot written but retention failed; old backups may accumulate",
			"dir", pl.Dir, "err", gcErr)
	} else if len(removed) > 0 {
		slog.Info("backup: retention removed old snapshots",
			"count", len(removed), "keep", r.Keep, "keep_manual", r.KeepManual, "staged", pl.Staged)
	}
	res = FinishSpaceStaged(pl, dir, r, res, tag, a.StatusDir)
	return res, removed, nil
}

// FinishSpaceStaged copies a snapshot that was built in staging
// because the destination lacked working space onto dest, verifies it,
// and removes the staged copy. A destination that was merely away is
// left for the background Replicator. On copy failure the staged
// snapshot is kept and the background replicator retries.
func FinishSpaceStaged(pl Placement, dest string, r Retention, res Result, tag Tag, statusDir string) Result {
	if !pl.Staged || !errors.Is(pl.Cause, ErrInsufficientSpace) {
		return res
	}
	rep := &Replicator{Dest: dest, StagingDir: pl.Dir, Retention: r}
	report, err := rep.Pass(context.Background())
	if err != nil {
		slog.Warn("backup: staged because the destination lacked working space; "+
			"copy to the destination failed, staged copy kept for the replicator",
			"err", err, "staging", pl.Dir, "dest", dest)
		return res
	}
	if len(report.Replicated) == 0 {
		return res
	}
	final := filepath.Join(dest, filepath.Base(res.Path))
	res.Path = final
	// Re-record as a direct success on the destination so status matches
	// where the snapshot now lives.
	at := time.Now()
	if err := RecordAttempt(statusDir, Attempt{
		At: at, Tag: tag, Path: final, OK: true,
		RawSize: res.RawSize, CompressedSize: res.CompressedSize, Elapsed: res.Elapsed,
	}); err != nil {
		slog.Warn("backup: cannot record replicated attempt", "dir", statusDir, "err", err)
	}
	slog.Info("backup: staged build replicated to the destination; staging cleaned",
		"path", final, "copied_gib", fmt.Sprintf("%.2f", gib(report.Copied)))
	return res
}

// uniqueDest picks a destination path that does not already exist.
//
// Filename's timestamp has one-second granularity, so two backups
// started in the same second name the same file and the second silently
// overwrites the first — the rename at the end of Backup replaces
// whatever is there. Backups normally take minutes, so this needs two
// forced manual runs in quick succession to hit, which is exactly what
// happened while testing op=backup_now. Nothing is corrupted, but a
// snapshot the caller was told was written has quietly replaced another,
// and with keep>1 the directory ends up holding fewer snapshots than
// retention promises.
//
// Advancing a second at a time keeps the canonical filename shape, so
// parseFilename, ordering and retention are unaffected.
func uniqueDest(dir string, tag Tag, when time.Time) (string, error) {
	const maxAttempts = 60
	for i := 0; i < maxAttempts; i++ {
		p := filepath.Join(dir, Filename(tag, when.Add(time.Duration(i)*time.Second)))
		_, err := statIn(dir, p)
		if os.IsNotExist(err) {
			return p, nil
		}
		if err != nil {
			return "", fmt.Errorf("stat candidate backup path: %w", err)
		}
	}
	return "", fmt.Errorf("no free backup filename for tag %s near %s after %d attempts",
		tag, when.Format(time.RFC3339), maxAttempts)
}
