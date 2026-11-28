// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDetect(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		ppid int
		want Supervisor
	}{
		{"brew services", map[string]string{"XPC_SERVICE_NAME": "sh.brew.mnemo"}, 1,
			Supervisor{Kind: BrewServices, Label: "sh.brew.mnemo"}},
		{"brew services, old label", map[string]string{"XPC_SERVICE_NAME": "homebrew.mxcl.mnemo"}, 1,
			Supervisor{Kind: BrewServices, Label: "homebrew.mxcl.mnemo"}},
		{"own LaunchAgent", map[string]string{"XPC_SERVICE_NAME": "com.marcelocantos.mnemo"}, 1,
			Supervisor{Kind: Launchd, Label: "com.marcelocantos.mnemo"}},
		// supervisord runs under launchd; its children inherit its label.
		{"supervisord under launchd", map[string]string{"SUPERVISOR_ENABLED": "1", "XPC_SERVICE_NAME": "homebrew.mxcl.supervisor"}, 2,
			Supervisor{Kind: Supervisord}},
		// A tree build started by an agent inside another launchd job.
		{"child of another job", map[string]string{"XPC_SERVICE_NAME": "com.marcelocantos.jevonsd"}, 4242,
			Supervisor{Kind: None}},
		{"terminal", map[string]string{"XPC_SERVICE_NAME": "0"}, 1, Supervisor{Kind: None}},
		{"app", map[string]string{"XPC_SERVICE_NAME": "application.com.googlecode.iterm2.1234"}, 1, Supervisor{Kind: None}},
		{"no launchd", map[string]string{}, 1, Supervisor{Kind: None}},
	}
	for _, c := range cases {
		got := Detect(Env{Getenv: func(k string) string { return c.env[k] }, PPID: c.ppid})
		if got != c.want {
			t.Errorf("%s: got %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestRestartCommandNamesTheRunningJob(t *testing.T) {
	if got := (Supervisor{Kind: BrewServices, Label: "sh.brew.mnemo"}).RestartCommand(); got != "brew services restart mnemo" {
		t.Errorf("brew services: %q", got)
	}
	got := (Supervisor{Kind: Launchd, Label: "com.example.mnemo"}).RestartCommand()
	if !strings.HasPrefix(got, "launchctl kickstart -k gui/") || !strings.HasSuffix(got, "/com.example.mnemo") {
		t.Errorf("own LaunchAgent: %q", got)
	}
	if strings.Contains((Supervisor{Kind: Supervisord}).RestartCommand(), "brew services") {
		t.Error("supervisord's restart must not be brew services")
	}
}

func TestStartHintPrefersTheOperatorsLaunchAgent(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("LaunchAgents are macOS")
	}
	home := t.TempDir()
	agents := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if got := StartHint(); !strings.Contains(got, "brew services start mnemo") {
		t.Errorf("no agent: %q", got)
	}
	// Homebrew's own plist does not count as the operator's.
	if err := os.WriteFile(filepath.Join(agents, "sh.brew.mnemo.plist"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := StartHint(); !strings.Contains(got, "brew services start mnemo") {
		t.Errorf("brew plist only: %q", got)
	}
	// mnemo-offload is a different job, not the daemon.
	if err := os.WriteFile(filepath.Join(agents, "com.example.mnemo-offload.plist"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agents, "com.example.mnemo.plist"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := StartHint()
	if !strings.Contains(got, "launchctl kickstart gui/") || !strings.Contains(got, "/com.example.mnemo`") {
		t.Errorf("own agent: %q", got)
	}
}
