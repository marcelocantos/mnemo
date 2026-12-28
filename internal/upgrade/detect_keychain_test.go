// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package upgrade

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestGHReleaseFetcherSkipsLockedLoginKeychain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture executable uses POSIX shell")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "launched")
	t.Setenv("GH_TEST_MARKER", marker)
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\nprintf ran > \"$GH_TEST_MARKER\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	locked := errors.New("login keychain is locked")
	fetch := ghReleaseFetcher("", func() error { return locked })
	if _, err := fetch(context.Background()); !errors.Is(err, locked) {
		t.Fatalf("fetch returned %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("gh launched despite the preflight failure, stat err: %v", err)
	}
}
