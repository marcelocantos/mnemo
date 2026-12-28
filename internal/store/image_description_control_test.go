// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestImageDescriptionDisableAppliesWithoutRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture executable uses the local POSIX shell")
	}
	home := t.TempDir()
	t.Setenv(MnemoHomeEnv, home)
	s := newTestStore(t, t.TempDir())
	s.AwaitStartup()
	if err := os.MkdirAll(filepath.Join(home, ".mnemo"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 91\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	id, err := storeImage(s.writeDB, []byte("fixture image"), "image/png", "")
	if err != nil {
		t.Fatal(err)
	}
	configure := func(disabled bool) {
		t.Helper()
		body := `{"image_description":{"disabled":false}}`
		if disabled {
			body = `{"image_description":{"disabled":true}}`
		}
		if err := os.WriteFile(filepath.Join(home, ".mnemo", "config.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	count := func(want int) {
		t.Helper()
		var got int
		if err := s.readDB.QueryRow(`SELECT COUNT(*) FROM image_descriptions`).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("description claims=%d, want %d", got, want)
		}
	}
	configure(true)
	s.StartImageDescriber()
	s.AwaitStartup()
	count(0)
	s.describeOneImage(id, []byte("fixture image"), "image/png")
	count(0)
	configure(false)
	s.credentialCheck = func() error { return errors.New("login keychain is locked") }
	s.describeOneImage(id, []byte("fixture image"), "image/png")
	count(0) // A blocked launch leaves the image eligible for backfill.
	s.credentialCheck = func() error { return nil }
	s.describeOneImage(id, []byte("fixture image"), "image/png")
	count(1) // The fixture executable failed; its attempt is recorded.
	if _, err := s.writeDB.Exec(`DELETE FROM image_descriptions`); err != nil {
		t.Fatal(err)
	}
	configure(true)
	s.describeOneImage(id, []byte("fixture image"), "image/png")
	count(0)
	configure(false)
	batch, err := claimPendingBatch(s.writeDB, 1)
	if err != nil || len(batch) != 1 {
		t.Fatalf("claim before toggle: %v, %v", batch, err)
	}
	configure(true)
	s.describeBatchAndStore(batch)
	count(0) // A toggle after claim must not strand the placeholder.
}
