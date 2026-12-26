// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/marcelocantos/mnemo/internal/backup"
	"github.com/marcelocantos/mnemo/internal/diag"
	"github.com/marcelocantos/mnemo/internal/filesnap"
	"github.com/marcelocantos/mnemo/internal/store"
)

// startFileSnapshots starts keeping copies of the files agents change
// (🎯T299), if the config names any roots. It takes the section as an
// argument because startWorkers runs with r.mu held and Reload without.
func (r *Registry) startFileSnapshots(e *userEntry, section store.FileSnapshotsConfig) {
	cfg, on, err := section.Resolve(e.homeDir)
	e.snapMu.Lock()
	defer e.snapMu.Unlock()
	e.snap, e.snapErr, e.snapCancel = nil, err, nil
	if err != nil {
		slog.Warn("file snapshots: not started", "err", err)
		return
	}
	if !on {
		return
	}
	cfg.Free = backup.FreeBytes
	// Away gives up on a volume that does not answer.
	cfg.Reach = func(dir string) error { return backup.Away(dir, "") }
	w := filesnap.NewWorker(cfg)
	ctx, cancel := context.WithCancel(r.baseCtx)
	e.snap, e.snapCancel = w, cancel
	e.workers.Add(1)
	e.snapWorkers.Add(1)
	go func() {
		defer e.workers.Done()
		defer e.snapWorkers.Done()
		e.store.AwaitSchemaUpgrade()
		db, err := store.OpenReadOnly(e.store.DBPath(), 5*time.Second)
		if err == nil {
			defer db.Close()
			db.SetMaxOpenConns(1)
			var feed *filesnap.Feed
			if feed, err = filesnap.NewFeed(ctx, db, e.homeDir); err == nil {
				w.Run(ctx, feed.Next)
				return
			}
		}
		if ctx.Err() == nil {
			slog.Warn("file snapshots: not started", "err", err)
			e.snapMu.Lock()
			e.snap, e.snapErr = nil, err
			e.snapMu.Unlock()
		}
	}()
}

func (r *Registry) stopFileSnapshots(e *userEntry) {
	e.snapMu.Lock()
	cancel := e.snapCancel
	e.snapMu.Unlock()
	if cancel != nil {
		cancel()
		e.snapWorkers.Wait()
	}
}

func (e *userEntry) fileSnapshots() (*filesnap.Worker, error) {
	e.snapMu.Lock()
	defer e.snapMu.Unlock()
	return e.snap, e.snapErr
}

// fileSnapshotsHealth judges the worker for the doctor and /health.
func fileSnapshotsHealth(w *filesnap.Worker, startErr error, home string) diag.CheckResult {
	const fix = "see file_snapshots in `mnemo --help-config`; files changed meanwhile are not being kept"
	if startErr != nil {
		return diag.Warning("file snapshots are not running: "+startErr.Error(), fix)
	}
	if w == nil {
		return diag.Healthy("off (file_snapshots.roots is empty)")
	}
	st := w.Status()
	if st.Dir == "" {
		if st.Err == "" {
			return diag.Healthy("starting")
		}
		return diag.Warning("nothing is being kept: "+st.Err, fix)
	}
	u := st.Usage
	detail := fmt.Sprintf("%d versions of %d files in %.2f GiB at %s; %d trees watched, %d files withheld as credentials, %d too large",
		u.Versions, u.Files, float64(u.Bytes)/(1<<30), st.Dir, st.Watching, u.Withheld, u.TooLarge)
	switch {
	case st.Err != "":
		return diag.Warning(st.Err+"; "+detail, fix)
	case st.Away != "":
		return diag.Warning("using the fallback inside the home folder: "+st.Away+"; "+detail,
			"mount the volume file_snapshots.dir is on; until then the copies would be lost with the home folder")
	case len(st.Failing) > 0:
		return diag.Warning(fmt.Sprintf("%d trees cannot be scanned, first %s; %s", len(st.Failing), st.Failing[0], detail), fix)
	case filesnap.Within(st.Dir, home):
		// Chosen, not broken: a machine may have one disk.
		detail += "; inside the home folder, so lost with it (set file_snapshots.dir to another volume)"
	}
	return diag.Healthy(detail)
}
