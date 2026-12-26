// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"path/filepath"
	"testing"
)

// State must move with MNEMO_HOME like everything else under ~/.mnemo. It
// did not, so a vault test overwrote the owner's live vault record.
func TestStateFollowsMnemoHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv(MnemoHomeEnv, home)
	got, err := DefaultStatePath()
	if want := filepath.Join(home, ".mnemo", "state.json"); err != nil || got != want {
		t.Errorf("state is at %q (%v), want %q", got, err, want)
	}
}
