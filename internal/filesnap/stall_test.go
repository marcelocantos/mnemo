// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package filesnap

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// soon fails if fn does not return.
func soon(t *testing.T, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s hangs", what)
	}
}

// The health check asks for the status while the store's disk does not
// answer. A pipe nobody writes to stands in for the disk.
func TestStatusAnswersWhenTheStoreDoesNot(t *testing.T) {
	f := newFixture(t)
	w := NewWorker(Config{Dir: filepath.Join(filepath.Dir(f.root), "s2"), Policy: f.s.policy, Limits: f.s.limits})
	w.openStore()
	defer w.closeStore(true)
	db := filepath.Join(w.Status().Dir, DBName)
	move(t, db, db+".held")
	if err := syscall.Mkfifo(db, 0o600); err != nil {
		t.Fatal(err)
	}
	// Lets go of whatever is waiting on it, once the test has failed.
	defer func() {
		if p, err := os.OpenFile(db, os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
			p.Close()
		}
	}()
	soon(t, "Status", func() { w.Status() })
}

// While work is stuck in the store on one volume the worker goes on with
// the other one, and says what is wrong.
func TestTheWorkerLeavesAStuckStoreBehind(t *testing.T) {
	f := newFixture(t)
	base := filepath.Dir(f.root)
	away := false
	stuck := make(chan struct{})
	volume := filepath.Join(base, "volume")
	if err := os.Mkdir(volume, 0o700); err != nil {
		t.Fatal(err)
	}
	w := NewWorker(Config{Dir: filepath.Join(volume, "s"), Fallback: filepath.Join(base, "fallback"), Policy: f.s.policy, Limits: f.s.limits,
		Reach: func(dir string) error {
			if away && dir == volume {
				return os.ErrDeadlineExceeded
			}
			return nil
		}})
	write(t, f.path("a"), "a\n")
	w.resolve()
	w.openStore()
	w.Touch([]string{f.path("a")}, time.Now())
	old := w.session()
	e := w.take(time.Now())
	old.work.Add(1) // a scan that never comes back
	go func() { defer old.work.Done(); <-stuck }()
	e.begun = time.Now().Add(-time.Hour)
	if st := w.Status(); len(st.Failing) != 1 {
		t.Errorf("a scan an hour long goes unmentioned: %+v", st)
	}

	away = true
	soon(t, "changing stores", func() {
		if !w.wantsReopen() {
			t.Error("the worker does not notice")
		}
		w.openStore()
		w.dispatch(context.Background(), w.session())
		w.session().work.Wait()
	})
	if got := contentIn(t, w.cfg.Fallback, f.path("a")); got != "a\n" {
		t.Errorf("the fallback has %q", got)
	}
	if st := w.Status(); st.Away == "" || st.Dir != w.cfg.Fallback {
		t.Errorf("%+v", st)
	}
	close(stuck)
	old.work.Wait()
	w.closeStore(true)
	w.beat = time.Now().Add(-time.Hour)
	if w.Status().Err == "" {
		t.Error("a loop that has stood still for an hour goes unmentioned")
	}
}
