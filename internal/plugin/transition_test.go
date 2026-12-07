// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package plugin

import "testing"

// TestInstanceTransitionTableEnumeratesPairs applies every (state, event)
// pair registered in the table and checks the row's effect on state,
// BaseURL, Err, launch, and inproc. Adding or dropping a pair fails the
// length check. A row whose effect disagrees with that event fails the
// effect check.
func TestInstanceTransitionTableEnumeratesPairs(t *testing.T) {
	states := []State{StateConfigured, StateStarting, StateReady, StateError, StateStopped}
	events := []instanceEvent{
		eventStart,
		eventConnectFail,
		eventLaunchFail,
		eventInprocFail,
		eventUnknownTransport,
		eventAttach,
		eventLaunchError,
		eventStop,
		eventClose,
	}
	visited := map[transitionKey]bool{}
	check := func(from State, ev instanceEvent) {
		t.Helper()
		key := transitionKey{from: from, event: ev}
		row, ok := instanceTransitions[key]
		if !ok {
			t.Fatalf("missing transition from %q on %s", from, ev)
		}
		if visited[key] {
			t.Fatalf("duplicate visit %q on %s", from, ev)
		}
		visited[key] = true
		want := expectedTransition(ev)
		if row != want {
			t.Fatalf("from %q on %s: row %+v, want %+v", from, ev, row, want)
		}

		keepLaunch := &launchSupervisor{}
		keepInproc := &inprocessHost{}
		keepManifest := &Manifest{}
		setLaunch := &launchSupervisor{}
		setInproc := &inprocessHost{}
		setManifest := &Manifest{}
		p := &Instance{
			State:    from,
			BaseURL:  "http://keep",
			Err:      "keep-err",
			Manifest: keepManifest,
			launch:   keepLaunch,
			inproc:   keepInproc,
		}
		applyInstanceTransition(p, ev, transitionInput{
			baseURL:  "http://set",
			errText:  "set-err",
			manifest: setManifest,
			launch:   setLaunch,
			inproc:   setInproc,
		})
		if p.State != row.State {
			t.Fatalf("from %q on %s: state %q, want %q", from, ev, p.State, row.State)
		}
		if got, want := p.BaseURL, appliedString(row.BaseURL, "http://keep", "http://set"); got != want {
			t.Fatalf("from %q on %s: BaseURL %q, want %q", from, ev, got, want)
		}
		if got, want := p.Err, appliedString(row.Err, "keep-err", "set-err"); got != want {
			t.Fatalf("from %q on %s: Err %q, want %q", from, ev, got, want)
		}
		if got, want := p.launch, appliedLaunch(row.Launch, keepLaunch, setLaunch); got != want {
			t.Fatalf("from %q on %s: launch pointer mismatch", from, ev)
		}
		if got, want := p.inproc, appliedInproc(row.Inproc, keepInproc, setInproc); got != want {
			t.Fatalf("from %q on %s: inproc pointer mismatch", from, ev)
		}
		if got, want := p.Manifest, appliedManifest(row.Manifest, keepManifest, setManifest); got != want {
			t.Fatalf("from %q on %s: manifest pointer mismatch", from, ev)
		}
	}

	check("", eventConfigure)
	for _, from := range states {
		for _, ev := range events {
			check(from, ev)
		}
	}
	if len(visited) != len(instanceTransitions) {
		t.Fatalf("enumerated %d pairs, table has %d", len(visited), len(instanceTransitions))
	}
	for key := range instanceTransitions {
		if !visited[key] {
			t.Fatalf("table pair from %q on %s was not enumerated", key.from, key.event)
		}
	}
}

func expectedTransition(ev instanceEvent) instanceTransition {
	switch ev {
	case eventConfigure:
		return instanceTransition{
			State: StateConfigured, BaseURL: effectClear, Err: effectClear,
			Launch: effectClear, Inproc: effectClear,
		}
	case eventStart:
		return instanceTransition{
			State: StateStarting, BaseURL: effectClear, Err: effectClear,
			Launch: effectKeep, Inproc: effectKeep, Manifest: effectClear,
		}
	case eventConnectFail:
		return instanceTransition{
			State: StateError, BaseURL: effectSet, Err: effectSet,
			Launch: effectKeep, Inproc: effectKeep,
		}
	case eventLaunchFail, eventInprocFail, eventUnknownTransport:
		return instanceTransition{
			State: StateError, BaseURL: effectKeep, Err: effectSet,
			Launch: effectKeep, Inproc: effectKeep,
		}
	case eventAttach:
		return instanceTransition{
			State: StateReady, BaseURL: effectSet, Err: effectClear,
			Launch: effectKeep, Inproc: effectKeep, Manifest: effectSet,
		}
	case eventLaunchError:
		return instanceTransition{
			State: StateError, BaseURL: effectClear, Err: effectSet,
			Launch: effectKeep, Inproc: effectKeep, Manifest: effectClear,
		}
	case eventStop, eventClose:
		return instanceTransition{
			State: StateStopped, BaseURL: effectClear, Err: effectClear,
			Launch: effectClear, Inproc: effectClear, Manifest: effectClear,
		}
	default:
		panic("unexpected event " + ev.String())
	}
}

func appliedString(effect fieldEffect, keep, set string) string {
	switch effect {
	case effectClear:
		return ""
	case effectSet:
		return set
	default:
		return keep
	}
}

func appliedLaunch(effect fieldEffect, keep, set *launchSupervisor) *launchSupervisor {
	switch effect {
	case effectClear:
		return nil
	case effectSet:
		return set
	default:
		return keep
	}
}

func appliedInproc(effect fieldEffect, keep, set *inprocessHost) *inprocessHost {
	switch effect {
	case effectClear:
		return nil
	case effectSet:
		return set
	default:
		return keep
	}
}

func appliedManifest(effect fieldEffect, keep, set *Manifest) *Manifest {
	switch effect {
	case effectClear:
		return nil
	case effectSet:
		return set
	default:
		return keep
	}
}
