// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestFileSnapshotsResolve(t *testing.T) {
	home := t.TempDir()
	other := filepath.Join(t.TempDir(), "snaps")
	if _, ok, err := (FileSnapshotsConfig{Dir: other}).Resolve(home); ok || err != nil {
		t.Errorf("no roots: on=%v err=%v, want off", ok, err)
	}
	cfg, ok, err := FileSnapshotsConfig{Roots: []string{"~/work"}, Exclude: []string{"~/work/big"}, Dir: other}.Resolve(home)
	if !ok || err != nil {
		t.Fatalf("on=%v err=%v", ok, err)
	}
	def := filepath.Join(home, ".mnemo", "file-snapshots")
	if !reflect.DeepEqual(cfg.Policy.Roots, []string{filepath.Join(home, "work")}) || !reflect.DeepEqual(cfg.Policy.Exclude, []string{filepath.Join(home, "work", "big")}) ||
		cfg.Dir != other || cfg.Fallback != def || cfg.MaxBytes != 20<<30 || cfg.Keep != 30*24*time.Hour || cfg.Limits.MaxFile != 1<<20 {
		t.Errorf("%+v", cfg)
	}
	if cfg, _, _ := (FileSnapshotsConfig{Roots: []string{"~/work"}}).Resolve(home); cfg.Dir != def || cfg.Fallback != "" {
		t.Errorf("default store: %q then %q", cfg.Dir, cfg.Fallback)
	}
	for name, bad := range map[string]FileSnapshotsConfig{
		"home":          {Roots: []string{"~"}},
		"home, spelled": {Roots: []string{home + "/work/.."}},
		"disk":          {Roots: []string{"/"}},
		"above home":    {Roots: []string{filepath.Dir(home)}},
		"above, by ..":  {Roots: []string{"~/../.."}},
		"relative root": {Roots: []string{"work"}},
		"relative dir":  {Roots: []string{"~/work"}, Dir: "snaps"},
		"negative":      {Roots: []string{"~/work"}, MaxGB: -1},
	} {
		if _, ok, err := bad.Resolve(home); ok || err == nil {
			t.Errorf("%s: on=%v err=%v, want refused", name, ok, err)
		}
	}
}
