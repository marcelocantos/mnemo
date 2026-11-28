// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package service works out what supervises the mnemo daemon, so that
// restarting it, and telling people how to, never starts a second daemon
// on the same database.
//
// The default macOS deployment is `brew services` (launchd job
// homebrew.mxcl.mnemo or sh.brew.mnemo). A host may instead run mnemo as
// a supervisord program, or as its own LaunchAgent (launchd/install.sh
// installs com.marcelocantos.mnemo, which runs a fixed, signed copy so
// macOS privacy grants survive upgrades). On such a host
// `brew services restart mnemo` does not restart the running daemon: it
// loads Homebrew's job beside it.
package service

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// Kind is what restarts the daemon when it exits.
type Kind int

const (
	// None: nothing recognised supervises this process (a shell, a test,
	// a tree build). Exiting would leave the daemon down.
	None Kind = iota
	// BrewServices: Homebrew's launchd job. `brew services restart mnemo`
	// is the restart.
	BrewServices
	// Supervisord: a supervisord program with autorestart.
	Supervisord
	// Launchd: a launchd job that is not Homebrew's. Restart it with
	// launchctl, or exit and let KeepAlive start it again.
	Launchd
)

func (k Kind) String() string {
	switch k {
	case BrewServices:
		return "brew-services"
	case Supervisord:
		return "supervisord"
	case Launchd:
		return "launchd"
	}
	return "none"
}

// brewLabels are the launchd labels `brew services` gives the mnemo
// formula: homebrew.mxcl.<name> before Homebrew 4.x, sh.brew.<name> after.
var brewLabels = []string{"homebrew.mxcl.mnemo", "sh.brew.mnemo"}

// IsBrewLabel reports whether label is Homebrew's job for mnemo.
func IsBrewLabel(label string) bool {
	for _, l := range brewLabels {
		if label == l {
			return true
		}
	}
	return false
}

// Supervisor is the result of Detect.
type Supervisor struct {
	Kind Kind
	// Label is the launchd job label, for BrewServices and Launchd.
	Label string
}

// Env is the process state Detect reads. Tests fill it in; Current
// reads the real process.
type Env struct {
	Getenv func(string) string
	// PPID is the parent process id. A launchd job's program has
	// launchd (pid 1) as its parent; a process it spawned does not.
	PPID int
}

// Current detects the supervisor of the running process.
func Current() Supervisor {
	return Detect(Env{Getenv: os.Getenv, PPID: os.Getppid()})
}

// Detect classifies the supervisor from the environment.
//
// supervisord marks its children with SUPERVISOR_ENABLED, and is checked
// first because supervisord itself usually runs under launchd, whose job
// label its children inherit. launchd puts the job label in
// XPC_SERVICE_NAME. Processes started from a terminal or an app inherit
// "0" or an "application." name, and children of any launchd job inherit
// its label, so a label counts as mnemo's own job only for a direct child
// of launchd, except Homebrew's label, which only mnemo's service carries.
func Detect(e Env) Supervisor {
	if e.Getenv("SUPERVISOR_ENABLED") != "" {
		return Supervisor{Kind: Supervisord}
	}
	label := e.Getenv("XPC_SERVICE_NAME")
	if IsBrewLabel(label) {
		return Supervisor{Kind: BrewServices, Label: label}
	}
	if label == "" || label == "0" || strings.HasPrefix(label, "application.") || e.PPID != 1 {
		return Supervisor{Kind: None}
	}
	return Supervisor{Kind: Launchd, Label: label}
}

// RestartCommand is the command an operator runs to restart this
// daemon, for remediation text in health checks.
func (s Supervisor) RestartCommand() string {
	switch s.Kind {
	case BrewServices:
		return "brew services restart mnemo"
	case Supervisord:
		return "supervisorctl restart mnemo"
	case Launchd:
		return fmt.Sprintf("launchctl kickstart -k gui/%d/%s", os.Getuid(), s.Label)
	}
	return "restart mnemo with your service manager (brew services restart mnemo on a default macOS install)"
}

// StartHint tells a CLI user how to start a daemon that is not
// answering. The CLI runs from a shell, not under the daemon's
// supervisor, so it looks for a LaunchAgent of the operator's own for
// mnemo (a label ending in ".mnemo" that is not Homebrew's) and names
// that, because `brew services start mnemo` would add a second daemon
// beside it. With none, it names `brew services`.
func StartHint() string {
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" && home != "" {
		if label := ownLaunchAgent(filepath.Join(home, "Library", "LaunchAgents")); label != "" {
			return fmt.Sprintf("is it running? check `launchctl print gui/%d/%s`, "+
				"and start it with `launchctl kickstart gui/%d/%s` "+
				"(not `brew services`, which would start a second daemon)",
				os.Getuid(), label, os.Getuid(), label)
		}
	}
	if runtime.GOOS == "darwin" {
		return "is it running? start it with `brew services start mnemo`."
	}
	return "is it running? start it with your service manager."
}

// ownLaunchAgent returns the label of a non-Homebrew LaunchAgent for
// mnemo in dir, or "". Several are sorted so the answer is stable.
func ownLaunchAgent(dir string) string {
	matches, _ := filepath.Glob(filepath.Join(dir, "*.mnemo.plist"))
	sort.Strings(matches)
	for _, m := range matches {
		label := strings.TrimSuffix(filepath.Base(m), ".plist")
		if !IsBrewLabel(label) {
			return label
		}
	}
	return ""
}
