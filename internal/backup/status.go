// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backup

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// StatusFile records the outcome of the most recent snapshot attempt in
// the backup directory. It lives on disk, not in memory, because the
// failure it reports usually outlives the process: on 19 Oct 2026 the
// nightly run failed on a full disk, and /health went on reporting the
// backup directory as healthy with zero snapshots in it.
const StatusFile = ".last-attempt.json"

// Attempt is one snapshot attempt, successful, failed or skipped.
type Attempt struct {
	At      time.Time `json:"at"`
	Tag     Tag       `json:"tag,omitempty"`
	Path    string    `json:"path,omitempty"`
	OK      bool      `json:"ok"`
	Skipped bool      `json:"skipped,omitempty"` // precheck refused to start
	// Unavailable marks a skip caused by the destination being away
	// (ErrDestinationUnavailable). The worker reads it to know a daily
	// snapshot is owed once the destination returns, and /health uses it
	// to say "reconnect the volume" rather than "free some space".
	Unavailable bool `json:"unavailable,omitempty"`
	// Staged marks a snapshot written to the staging directory on the
	// database volume because the destination did not answer (🎯T201).
	// A staged success is a success: the store is protected against
	// losing the database file, and the replicator copies it to the
	// destination when that returns. StagedBecause names the cause.
	Staged         bool          `json:"staged,omitempty"`
	StagedBecause  string        `json:"staged_because,omitempty"`
	Error          string        `json:"error,omitempty"`
	RawSize        int64         `json:"raw_size,omitempty"`
	CompressedSize int64         `json:"compressed_size,omitempty"`
	Elapsed        time.Duration `json:"elapsed,omitempty"`
	// LastDailySuccess is when the most recent successful DAILY snapshot
	// started. Unlike the fields above it is carried forward across
	// attempts — a later manual snapshot or a failed run does not erase
	// it — because the worker reads it at startup to tell whether the
	// current window has already produced its snapshot. Without it a
	// daemon restarting inside the window (as on 20 Oct 2026, at 03:00)
	// has no memory of the run it just made.
	LastDailySuccess time.Time `json:"last_daily_success,omitzero"`
	// LastSuccess is when the most recent successful snapshot of any tag
	// started (daily, manual backup_now, pre-migration). Carried forward
	// like LastDailySuccess. backup.recent reads this so following the
	// warning's remediation (`mnemo ops backup_now`) actually clears it;
	// last_daily_success stays daily-only for the worker window.
	LastSuccess time.Time `json:"last_success,omitzero"`
}

// Outcome names the flag tuple (OK, Skipped, Unavailable, Staged) of an
// Attempt. The four bools stay the on-disk form; Outcome is derived from
// them. The production writers leave exactly seven tuples (🎯T282,
// docs/lenses/state-machines.md "Backup attempt"); the other nine of the
// sixteen representable combinations are OutcomeIllegal, and
// RecordAttempt refuses to write one.
type Outcome int

const (
	// OutcomeIllegal is any tuple no writer produces, e.g. OK && Skipped,
	// OK && Unavailable, or Unavailable && !Skipped.
	OutcomeIllegal Outcome = iota
	// OutcomeSuccess: snapshot written to the destination.
	// (true, false, false, false)
	OutcomeSuccess
	// OutcomeSuccessStaged: snapshot written to the staging directory
	// because the destination did not answer. (true, false, false, true)
	OutcomeSuccessStaged
	// OutcomeInsufficientSpace: the space precheck refused to start.
	// (false, true, false, false)
	OutcomeInsufficientSpace
	// OutcomeInsufficientSpaceStaged: the destination was away and the
	// staging volume could not hold the snapshot either, so the
	// destination is still owed one. (false, true, true, true)
	OutcomeInsufficientSpaceStaged
	// OutcomeFailed: the snapshot or its size check failed.
	// (false, false, false, false)
	OutcomeFailed
	// OutcomeFailedStaged: a staged snapshot failed.
	// (false, false, false, true)
	OutcomeFailedStaged
	// OutcomeDestinationAway: not started because the destination was
	// away and nothing was staged. (false, true, true, false)
	OutcomeDestinationAway
)

// outcomeFlags is the one table from Outcome to its flag tuple.
var outcomeFlags = [...]struct {
	name                             string
	ok, skipped, unavailable, staged bool
}{
	OutcomeIllegal:                 {name: "illegal"},
	OutcomeSuccess:                 {name: "success", ok: true},
	OutcomeSuccessStaged:           {name: "success_staged", ok: true, staged: true},
	OutcomeInsufficientSpace:       {name: "insufficient_space", skipped: true},
	OutcomeInsufficientSpaceStaged: {name: "insufficient_space_staged", skipped: true, unavailable: true, staged: true},
	OutcomeFailed:                  {name: "failed"},
	OutcomeFailedStaged:            {name: "failed_staged", staged: true},
	OutcomeDestinationAway:         {name: "destination_away", skipped: true, unavailable: true},
}

func (o Outcome) String() string {
	if o < 0 || int(o) >= len(outcomeFlags) {
		return fmt.Sprintf("Outcome(%d)", int(o))
	}
	return outcomeFlags[o].name
}

// Outcome classifies a's flag tuple. A tuple outside the seven the
// writers produce is OutcomeIllegal.
func (a Attempt) Outcome() Outcome {
	for o := OutcomeSuccess; int(o) < len(outcomeFlags); o++ {
		f := outcomeFlags[o]
		if a.OK == f.ok && a.Skipped == f.skipped && a.Unavailable == f.unavailable && a.Staged == f.staged {
			return o
		}
	}
	return OutcomeIllegal
}

// ErrIllegalAttempt is returned by RecordAttempt for a flag tuple no
// writer produces. Nothing is written.
var ErrIllegalAttempt = errors.New("backup: illegal attempt flag tuple")

// lastDailySuccess reports when the most recent successful daily
// snapshot started, as far as this record knows. A record written
// before LastDailySuccess existed still answers when it is itself a
// daily success.
func (a Attempt) lastDailySuccess() time.Time {
	t := a.LastDailySuccess
	if a.OK && a.Tag == TagDaily && a.At.After(t) {
		t = a.At
	}
	return t
}

// lastSuccess reports when the most recent successful snapshot of any
// tag started. A record written before LastSuccess existed still
// answers from a successful At, or from lastDailySuccess.
func (a Attempt) lastSuccess() time.Time {
	t := a.LastSuccess
	if d := a.lastDailySuccess(); d.After(t) {
		t = d
	}
	if a.OK && a.At.After(t) {
		t = a.At
	}
	return t
}

// SuccessAt reports when the most recent successful snapshot of any tag
// started, as far as this record knows; zero when none is recorded.
func (a Attempt) SuccessAt() time.Time { return a.lastSuccess() }

// RecordAttempt writes a to dir/StatusFile atomically, carrying
// LastDailySuccess and LastSuccess forward from the previous record. dir
// is created if missing: with a custom `backup.dir` the record lives in
// the default directory beside the database, which nothing else creates.
// A flag tuple outside the seven named Outcomes is refused with
// ErrIllegalAttempt and nothing is written.
func RecordAttempt(dir string, a Attempt) error {
	if a.Outcome() == OutcomeIllegal {
		return fmt.Errorf("%w: ok=%v skipped=%v unavailable=%v staged=%v",
			ErrIllegalAttempt, a.OK, a.Skipped, a.Unavailable, a.Staged)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if prev, ok, err := LastAttempt(dir); err == nil && ok {
		if t := prev.lastDailySuccess(); t.After(a.LastDailySuccess) {
			a.LastDailySuccess = t
		}
		if t := prev.lastSuccess(); t.After(a.LastSuccess) {
			a.LastSuccess = t
		}
	}
	if t := a.lastDailySuccess(); t.After(a.LastDailySuccess) {
		a.LastDailySuccess = t
	}
	if t := a.lastSuccess(); t.After(a.LastSuccess) {
		a.LastSuccess = t
	}
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, StatusFile+".new")
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, StatusFile))
}

// LastAttempt reads dir/StatusFile. ok is false when none was recorded.
func LastAttempt(dir string) (a Attempt, ok bool, err error) {
	b, err := readFileIn(dir, filepath.Join(dir, StatusFile))
	if errors.Is(err, os.ErrNotExist) {
		return Attempt{}, false, nil
	}
	if err != nil {
		return Attempt{}, false, err
	}
	if err := json.Unmarshal(b, &a); err != nil {
		return Attempt{}, false, fmt.Errorf("parse %s: %w", StatusFile, err)
	}
	return a, true, nil
}

// LogResult logs a finished snapshot attempt. Every path that takes a
// snapshot (the nightly worker, mnemo_ops op=backup_now) logs through it,
// so "snapshot complete" and "snapshot failed" are greppable regardless
// of what triggered the run. source prefixes the message.
func LogResult(source string, res Result, removed []string, err error) {
	if err != nil {
		slog.Error(source+": snapshot failed", "err", err)
		return
	}
	slog.Info(source+": snapshot complete",
		"path", res.Path,
		"raw_mb", res.RawSize/(1<<20),
		"compressed_mb", res.CompressedSize/(1<<20),
		"elapsed", res.Elapsed.Round(time.Second),
		"retention_removed", len(removed))
}

// Running describes a snapshot in progress in this process.
type Running struct {
	Path    string
	Started time.Time
	Step    string
}

var (
	runMu  sync.Mutex
	runNow *Running
)

// InProgress reports the snapshot this process is taking, if any.
func InProgress() (Running, bool) {
	runMu.Lock()
	defer runMu.Unlock()
	if runNow == nil {
		return Running{}, false
	}
	return *runNow, true
}

func setRunning(r *Running) {
	runMu.Lock()
	runNow = r
	runMu.Unlock()
}

func setRunningStep(step string) {
	runMu.Lock()
	if runNow != nil {
		runNow.Step = step
	}
	runMu.Unlock()
}

// MaxAge is how old the last successful backup may be before /health
// warns.
//
// The nightly worker picks a random instant in the 03:00-04:00 window and
// then waits up to an hour for a quiet moment, and a snapshot of a ~40 GB
// store takes 10-15 minutes. The widest legitimate gap between two
// successful nightly snapshots is therefore 03:00 one day to about 05:15
// the next, 26h15m. 30h leaves under four hours for a slow disk or a
// sleeping machine; past that, a night was missed, which is the failure
// this check exists to report. A successful backup_now or pre-migration
// snapshot inside that window counts as well: the store is protected.
const MaxAge = 30 * time.Hour

// Freshness judges whether the store is protected by a recent successful
// snapshot of any tag.
//
// last is the recorded attempt (StatusFile). The verdict is the age of
// last_success (falling back to last_daily_success on older files), not
// of a snapshot file in the backup directory: nightly snapshots may be
// offloaded, so a missing file is not a missing backup. list is ignored
// and may be nil; it remains in the signature so existing callers compile.
//
// A missing or stale success time warns. A failed or skipped latest
// attempt warns even when last_success is still within maxAge.
func Freshness(list []Info, last *Attempt, now time.Time, maxAge time.Duration) (healthy bool, detail, remediation string) {
	_ = list
	if last != nil && !last.OK {
		what := "failed"
		if last.Skipped {
			what = "was skipped"
		}
		detail = fmt.Sprintf("last backup attempt %s %s ago: %s", what,
			now.Sub(last.At).Round(time.Minute), last.Error)
		if t := last.lastSuccess(); !t.IsZero() {
			detail += fmt.Sprintf("; last successful backup %s ago",
				now.Sub(t).Round(time.Minute))
		} else {
			detail += "; no successful backup recorded"
		}
		if last.Unavailable {
			return false, detail, "the backup destination was missing when the snapshot was due; " +
				"reconnect its volume and the nightly snapshot is taken at the first quiet " +
				"moment after it returns, or run `mnemo ops backup_now`"
		}
		return false, detail, "free space on the backup volume if that was the cause, then run " +
			"`mnemo ops backup_now` and watch `mnemo ops backup_status`"
	}
	var success time.Time
	if last != nil {
		success = last.lastSuccess()
	}
	if success.IsZero() {
		return false, "no successful backup recorded", "run `mnemo ops backup_now`; check that backups are " +
			"enabled in config.json and the daemon log for 'backup worker'"
	}
	age := now.Sub(success)
	if age > maxAge {
		return false, fmt.Sprintf("last successful backup is %s old (threshold %s)",
				age.Round(time.Minute), maxAge),
			"the nightly worker has missed at least one run: check the daemon log for " +
				"'backup worker', then run `mnemo ops backup_now`"
	}
	return true, fmt.Sprintf("last successful backup is %s old", age.Round(time.Minute)), ""
}
