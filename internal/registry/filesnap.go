// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/marcelocantos/mnemo/internal/backup"
	"github.com/marcelocantos/mnemo/internal/diag"
	"github.com/marcelocantos/mnemo/internal/filesnap"
	"github.com/marcelocantos/mnemo/internal/store"
)

// startFileSnapshots starts keeping copies of the files agents change
// (🎯T299), if the config names any roots. It takes the section as an
// argument because startWorkers runs with r.mu held and Reload without.
//
// Neither this nor stopFileSnapshots waits for anything, or touches a
// disk: Reload holds reloadMu, which Close needs, and startWorkers r.mu,
// which everything needs. The goroutine does the waiting, first for the
// worker before it, which may be stuck on a disk.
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
	cfg.Reach = func(dir string) error {
		// Away gives up on a volume that does not answer. Its error is
		// about backups, and this is not one.
		if err := backup.Away(dir, ""); err != nil {
			return errors.New("not available: " + strings.TrimPrefix(err.Error(), backup.ErrDestinationUnavailable.Error()+": "))
		}
		return nil
	}
	w := filesnap.NewWorker(cfg)
	ctx, cancel := context.WithCancel(r.baseCtx)
	before, done := e.snapDone, make(chan struct{})
	e.snap, e.snapCancel, e.snapDone = w, cancel, done
	e.workers.Add(1)
	go func() {
		defer e.workers.Done()
		defer close(done)
		defer cancel()
		if before != nil {
			<-before
		}
		err := e.store.AwaitSchemaUpgradeContext(ctx)
		if err == nil {
			err = followToolCalls(ctx, w, e)
		}
		if err != nil && ctx.Err() == nil {
			slog.Warn("file snapshots: not started", "err", err)
			e.snapMu.Lock()
			if e.snap == w {
				e.snap, e.snapErr = nil, err
			}
			e.snapMu.Unlock()
		}
	}()
}

// followToolCalls runs w until ctx ends. The error is why it could not.
func followToolCalls(ctx context.Context, w *filesnap.Worker, e *userEntry) error {
	db, err := store.OpenReadOnly(e.store.DBPath(), 5*time.Second)
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	feed, err := filesnap.NewFeed(ctx, db, e.homeDir)
	if err != nil {
		return err
	}
	w.Run(ctx, feed.Next)
	return nil
}

func (r *Registry) stopFileSnapshots(e *userEntry) {
	e.snapMu.Lock()
	defer e.snapMu.Unlock()
	if e.snapCancel != nil {
		e.snapCancel()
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
	var wrong []string
	todo := fix
	if st.Away != "" {
		wrong = append(wrong, "using the fallback inside the home folder: "+st.Away)
		todo = "mount the volume file_snapshots.dir is on; until then the copies would be lost with the home folder"
	}
	if st.Err != "" {
		wrong, todo = append(wrong, st.Err), fix
	}
	if len(st.Failing) > 0 {
		wrong, todo = append(wrong, fmt.Sprintf("%d trees cannot be scanned, first %s", len(st.Failing), st.Failing[0])), fix
	}
	if len(wrong) > 0 {
		return diag.Warning(strings.Join(append(wrong, detail), "; "), todo)
	}
	if filesnap.Within(st.Dir, home) {
		// Chosen, not broken: a machine may have one disk.
		detail += "; inside the home folder, so lost with it (set file_snapshots.dir to another volume)"
	}
	return diag.Healthy(detail)
}
