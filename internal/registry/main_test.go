// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"os"
	"testing"

	"github.com/marcelocantos/mnemo/internal/store"
)

// TestMain keeps every test here away from the user's own ~/.mnemo: an
// exporter made without a StatePath writes the default one.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "mnemo-registry-test")
	if err != nil {
		panic(err)
	}
	os.Setenv(store.MnemoHomeEnv, home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
