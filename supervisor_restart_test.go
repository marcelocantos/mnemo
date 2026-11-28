// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/mnemo/internal/service"
)

// TestRestartPlanNeverStartsASecondDaemon is the 🎯T164/🎯T236 oracle.
// `brew services restart mnemo` restarts the daemon only when Homebrew's
// launchd job is the one running it. Under supervisord, or under the
// operator's own LaunchAgent, it loads Homebrew's job beside the real
// daemon and two processes share one database.
func TestRestartPlanNeverStartsASecondDaemon(t *testing.T) {
	cases := []struct {
		name string
		s    service.Supervisor
		goos string
		want restartPlan
	}{
		{"brew services (old label)", service.Supervisor{Kind: service.BrewServices, Label: "homebrew.mxcl.mnemo"}, "darwin", planBrewServicesRestart},
		{"brew services", service.Supervisor{Kind: service.BrewServices, Label: "sh.brew.mnemo"}, "darwin", planBrewServicesRestart},
		{"supervisord", service.Supervisor{Kind: service.Supervisord}, "darwin", planExit},
		{"own LaunchAgent", service.Supervisor{Kind: service.Launchd, Label: "com.marcelocantos.mnemo"}, "darwin", planExit},
		{"shell on macOS", service.Supervisor{Kind: service.None}, "darwin", planLeaveRunning},
		{"linuxbrew systemd", service.Supervisor{Kind: service.None}, "linux", planBrewServicesRestart},
	}
	for _, c := range cases {
		if got := restartPlanFor(c.s, c.goos); got != c.want {
			t.Errorf("%s: plan %d, want %d", c.name, got, c.want)
		}
	}
}

// TestRestartManagedDaemonGatesBrewServices keeps the brew services
// restart behind the plan: it is defined once and called once, from
// restartManagedDaemon, which DrainOld still goes through.
func TestRestartManagedDaemonGatesBrewServices(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	if n := strings.Count(body, "runBrewServicesRestart("); n != 2 {
		t.Fatalf("runBrewServicesRestart must be defined once and called once from restartManagedDaemon; found %d", n)
	}
	idx := strings.Index(body, "func restartManagedDaemon")
	if idx < 0 {
		t.Fatal("restartManagedDaemon is gone — auto-upgrade has no supervisor-safe bounce")
	}
	next := strings.Index(body[idx+1:], "\nfunc ")
	if next < 0 {
		t.Fatal("could not bound restartManagedDaemon")
	}
	fn := body[idx : idx+1+next]
	if !strings.Contains(fn, "restartPlanFor(") || !strings.Contains(fn, "runBrewServicesRestart(") {
		t.Fatal("restartManagedDaemon must choose through restartPlanFor and own the brew-services path")
	}
	if !strings.Contains(body, "return restartManagedDaemon(ctx)") {
		t.Fatal("DrainOld no longer goes through restartManagedDaemon")
	}
}

// TestHomebrewInstallAtPinnedCopy: a daemon-pin copy of the keg is still
// a Homebrew install (brew upgrade updates the keg it is refreshed from),
// so auto-upgrade stays armed under the pin. A copy of anything else, or
// no stamp, is not.
func TestHomebrewInstallAtPinnedCopy(t *testing.T) {
	root := t.TempDir()
	pinned := filepath.Join(root, "pinned", "mnemo")
	if err := os.MkdirAll(filepath.Join(pinned, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(pinned, "bin", "mnemo")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if homebrewInstallAt(exe) {
		t.Fatal("a binary with no pin stamp outside Homebrew is not a Homebrew install")
	}
	stamp := filepath.Join(pinned, pinStampName)
	if err := os.WriteFile(stamp, []byte("/opt/homebrew/Cellar/mnemo/0.118.0 d4ec65 com.marcelocantos.mnemo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !homebrewInstallAt(exe) {
		t.Fatal("a daemon-pin copy of the mnemo keg must count as a Homebrew install")
	}
	if err := os.WriteFile(stamp, []byte("/opt/homebrew/Cellar/blurter/1.0.0 abc com.marcelocantos.blurter\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if homebrewInstallAt(exe) {
		t.Fatal("a pin stamp for another formula is not a mnemo Homebrew install")
	}
	if !homebrewInstallAt("/opt/homebrew/Cellar/mnemo/0.118.0/bin/mnemo") {
		t.Fatal("the Cellar path is a Homebrew install")
	}
}
