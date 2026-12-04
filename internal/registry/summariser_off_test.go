// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/store"
)

// TestSummariserDisabledStopsTheSummariserWorkers is the regression test
// for 🎯T185.
//
// Before this there was no way to turn compaction off: the only gate was
// an empty summariser workdir, which is a failure path (the temp dir
// could not be created), not an owner control. Turning it off meant
// stopping the whole daemon and losing search with it.
func TestSummariserDisabledStopsTheSummariserWorkers(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
		wantOff  bool
	}{
		{name: "default keeps summarising", disabled: false, wantOff: false},
		{name: "disabled stops the workers", disabled: true, wantOff: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := store.Config{}
			cfg.Summariser.Disabled = tc.disabled
			r := NewRegistry(context.Background(), cfg, t.TempDir())
			enabled := summariserWorkersEnabled(tc.disabled, r.summariserWorkDir)
			if enabled != !tc.wantOff {
				t.Fatalf("workers enabled = %v, want off=%v", enabled, tc.wantOff)
			}
			// The workdir is non-empty, so the historical gate would have
			// started the workers regardless — the config must be what
			// decides.
			if r.summariserWorkDir == "" {
				t.Fatal("fixture must supply a usable workdir, or the test proves nothing")
			}
		})
	}
}

// TestStartSummariserWorkersHonoursDisabled drives the start path
// startWorkers calls, not only the predicate: a start path that went back
// to the workdir-only gate passed the predicate test with the compactor
// running.
//
// The registry context is cancelled before the call, so a worker that
// does start returns at its first context check and spawns no provider.
func TestStartSummariserWorkersHonoursDisabled(t *testing.T) {
	t.Setenv(store.MnemoHomeEnv, t.TempDir())
	dir := t.TempDir()
	s, err := store.New(filepath.Join(dir, "mnemo.db"), filepath.Join(dir, "projects"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for _, tc := range []struct {
		name        string
		disabled    bool
		wantStarted bool
	}{
		{name: "default starts them", disabled: false, wantStarted: true},
		{name: "disabled does not", disabled: true, wantStarted: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			cfg := store.Config{}
			cfg.Summariser.Disabled = tc.disabled
			r := NewRegistry(ctx, cfg, t.TempDir())
			e := &userEntry{store: s}
			started := r.startSummariserWorkers(slog.Default(), e)
			e.workers.Wait()
			if started != tc.wantStarted {
				t.Fatalf("summariser workers started = %v, want %v", started, tc.wantStarted)
			}
		})
	}
}

// TestSummariserDisabledIsReportedAsDeliberate guards the diagnostic:
// a compactor that is off on purpose must not read as one that failed to
// start, or the next person debugging goes looking for a fault.
func TestSummariserDisabledIsReportedAsDeliberate(t *testing.T) {
	cfg := store.Config{}
	cfg.Summariser.Disabled = true
	r := NewRegistry(context.Background(), cfg, t.TempDir())
	reg := r.BuildDiagRegistry("default", time.Now())
	rep := reg.Run(context.Background(), false, time.Now())
	for _, res := range rep.Results {
		if res.Name != "compactor.breaker" {
			continue
		}
		if res.Severity != "ok" {
			t.Errorf("severity = %q, want ok — disabling on purpose is not a fault", res.Severity)
		}
		const want = "compaction disabled by config (summariser.disabled)"
		if res.Detail != want {
			t.Fatalf("detail = %q, want %q", res.Detail, want)
		}
		return
	}
	t.Fatal("compactor.breaker check not present in the report")
}
