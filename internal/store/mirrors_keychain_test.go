// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"github.com/marcelocantos/mnemo/internal/backgroundcmd"
	"os"
	"path/filepath"
	"testing"
)

func TestGitHubPollsSkipLockedLoginKeychain(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	locked := errors.Join(backgroundcmd.ErrKeychainUnavailable, errors.New("login keychain is locked"))
	s.credentialCheck = func() error { return locked }
	marker := filepath.Join(t.TempDir(), "launched")
	t.Setenv("GH_TEST_MARKER", marker)
	gh := fakeGh(t, `printf ran > "$GH_TEST_MARKER"; echo '[]'`)
	ctx := context.Background()
	for name, poll := range map[string]func(context.Context, string, string) error{
		"PRs and issues": s.pollGitHubForRepo, "CI": s.pollCIForRepo,
	} {
		if err := poll(ctx, gh, "o/r"); !errors.Is(err, locked) {
			t.Errorf("%s returned %v, want locked keychain error", name, err)
		}
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("gh spawned while the keychain was locked, stat err: %v", err)
	}
}
