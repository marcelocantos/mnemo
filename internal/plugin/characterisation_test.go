// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package plugin

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/store"
)

// instView is the combination the state-machines lens counts for one
// plugin instance: state, whether BaseURL and Err are set, and whether
// the launch and in-process pointers are set.
type instView struct {
	state  State
	urlSet bool
	errSet bool
	launch bool
	inproc bool
	url    string
	err    string
}

func viewOf(inst *Instance) instView {
	if inst == nil {
		return instView{}
	}
	return instView{
		state: inst.State, urlSet: inst.BaseURL != "", errSet: inst.Err != "",
		launch: inst.launch != nil, inproc: inst.inproc != nil,
		url: inst.BaseURL, err: inst.Err,
	}
}

func (m *Manager) lockedView(name string) (instView, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inst, ok := m.instances[name]
	if !ok {
		return instView{}, false
	}
	return viewOf(inst), true
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestCharacterisePluginInstanceTransitions is the 🎯T281 ratchet for
// the plugin instance. It drives the ten combinations the writers leave
// and records today's fields, including connect-failure keeping BaseURL
// and noteLaunchError clearing it. One further row records what a
// second startLocked does without stopLocked: both pointers stay set.
func TestCharacterisePluginInstanceTransitions(t *testing.T) {
	ctx := context.Background()
	quiet := launchConfig{
		HandshakeTimeout: time.Second,
		StopGrace:        200 * time.Millisecond,
		BackoffMin:       time.Hour,
		BackoffMax:       time.Hour,
		BreakerThreshold: 100,
		BreakerCooldown:  time.Hour,
	}

	seen := map[instView]string{}
	note := func(name string, v instView) instView {
		t.Helper()
		key := instView{state: v.state, urlSet: v.urlSet, errSet: v.errSet, launch: v.launch, inproc: v.inproc}
		if prev, ok := seen[key]; ok && prev != name {
			// Same combination, second writer. Keep the first label.
			return key
		}
		seen[key] = name
		return key
	}

	// 1. Configured, nothing else set. newInstance does not start.
	{
		m := NewManager(t.TempDir(), nil, testLogger())
		inst := m.newInstance(store.PluginEntry{Name: "fresh", Enabled: true, Transport: store.PluginTransportConnect})
		v := viewOf(inst)
		if v.state != StateConfigured || v.urlSet || v.errSet || v.launch || v.inproc {
			t.Fatalf("cell configured: %+v", v)
		}
		note("configured", v)
	}

	// 2 and 7. Connect: Starting is visible on the request goroutine,
	// which is this one, before ProbeReady returns. The error result
	// keeps the URL that was tried.
	const connectURL = "http://127.0.0.1:9"
	{
		var m *Manager
		var mid instView
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			// Reconcile already holds m.mu on this goroutine. The mutex
			// is not reentrant, so the sample reads the instance directly.
			mid = viewOf(m.instances["connect"])
			return nil, errObserved
		})}
		m = NewManager(t.TempDir(), client, testLogger())
		t.Cleanup(m.Close)
		m.Reconcile(ctx, []store.PluginEntry{{
			Name: "connect", Enabled: true, Transport: store.PluginTransportConnect, URL: connectURL,
		}})
		if mid.state != StateStarting || mid.url != "" || mid.err != "" || mid.launch || mid.inproc {
			t.Fatalf("cell starting connect: %+v", mid)
		}
		note("starting connect", mid)
		after, ok := m.lockedView("connect")
		if !ok {
			t.Fatal("cell connect failure: instance missing")
		}
		// http.Client wraps a RoundTrip error as Get "<url>": <err> before
		// ProbeReady adds its own prefix. The URL that was tried stays set.
		const connectErr = `ready probe: Get "http://127.0.0.1:9/ready": observed`
		if after.state != StateError || after.url != connectURL || after.err != connectErr || after.launch || after.inproc {
			t.Fatalf("cell connect failure: %+v", after)
		}
		note("connect failure keeps url", after)
	}

	bin := compiledTestPlugin(t)

	// 3 and 8. Launch: the supervisor pointer is set while State is still
	// Starting, and AttachConnect runs on this goroutine. A failed first
	// start leaves the pointer set and clears the URL.
	{
		var m *Manager
		var mid instView
		client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			mid = viewOf(m.instances["launch-fail"])
			return nil, errObserved
		})}
		m = NewManager(t.TempDir(), client, testLogger())
		m.launchCfg = quiet
		t.Cleanup(m.Close)
		m.Reconcile(ctx, []store.PluginEntry{{
			Name: "launch-fail", Enabled: true, Transport: store.PluginTransportLaunch, Command: bin,
		}})
		if !mid.launch || mid.state != StateStarting || mid.url != "" || mid.err != "" || mid.inproc {
			t.Fatalf("cell starting launch: %+v", mid)
		}
		note("starting launch", mid)
		after, ok := m.lockedView("launch-fail")
		if !ok {
			t.Fatal("cell launch failure: instance missing")
		}
		// The probed port is chosen by the child, so the literal is the wrap
		// around it: ready probe: Get "http://127.0.0.1:<port>/ready": observed.
		launchErrOK := strings.HasPrefix(after.err, `ready probe: Get "http://127.0.0.1:`) &&
			strings.HasSuffix(after.err, `/ready": observed`)
		if after.state != StateError || after.url != "" || !launchErrOK || !after.launch || after.inproc {
			t.Fatalf("cell launch failure: %+v", after)
		}
		note("launch failure", after)
	}

	// 4. Connect success. Neither pointer is set.
	{
		srv := httptest.NewServer(pluginHandler(t, "lab"))
		t.Cleanup(srv.Close)
		m := NewManager(t.TempDir(), srv.Client(), testLogger())
		t.Cleanup(m.Close)
		m.Reconcile(ctx, []store.PluginEntry{{
			Name: "lab", Enabled: true, Transport: store.PluginTransportConnect, URL: srv.URL,
		}})
		v, ok := m.lockedView("lab")
		if !ok || v.state != StateReady || v.url != srv.URL || v.err != "" || v.launch || v.inproc {
			t.Fatalf("cell ready connect: %+v", v)
		}
		note("ready connect", v)

		// 10. Disable stops and clears every field.
		m.Reconcile(ctx, []store.PluginEntry{{
			Name: "lab", Enabled: false, Transport: store.PluginTransportConnect, URL: srv.URL,
		}})
		stopped, ok := m.lockedView("lab")
		if !ok || stopped.state != StateStopped || stopped.url != "" || stopped.err != "" || stopped.launch || stopped.inproc {
			t.Fatalf("cell stopped: %+v", stopped)
		}
		note("stopped", stopped)
	}

	// 5. Launch success, then noteLaunchError clears the URL and keeps
	// the supervisor. That is the same flag tuple as a first-launch failure.
	{
		m := NewManager(t.TempDir(), nil, testLogger())
		m.launchCfg = quiet
		t.Cleanup(m.Close)
		m.Reconcile(ctx, []store.PluginEntry{{
			Name: "launch-ok", Enabled: true, Transport: store.PluginTransportLaunch, Command: bin,
		}})
		v, ok := m.lockedView("launch-ok")
		if !ok || v.state != StateReady || !v.urlSet || !strings.HasPrefix(v.url, "http://127.0.0.1:") || v.err != "" || !v.launch || v.inproc {
			t.Fatalf("cell ready launch: %+v", v)
		}
		note("ready launch", v)

		m.mu.Lock()
		inst := m.instances["launch-ok"]
		sup := inst.launch
		m.mu.Unlock()
		m.noteLaunchError(inst, sup, "characterisation crash")
		after, ok := m.lockedView("launch-ok")
		if !ok || after.state != StateError || after.url != "" || after.err != "characterisation crash" || !after.launch || after.inproc {
			t.Fatalf("cell noteLaunchError: %+v", after)
		}
		note("noteLaunchError", after)
	}

	// 6. In-process success.
	{
		dir := t.TempDir()
		script := filepath.Join(dir, "main.js")
		if err := os.WriteFile(script, []byte(sampleJSPlugin), 0o644); err != nil {
			t.Fatal(err)
		}
		m := NewManager(t.TempDir(), nil, testLogger())
		t.Cleanup(m.Close)
		m.Reconcile(ctx, []store.PluginEntry{{
			Name: "inproc", Enabled: true, Transport: store.PluginTransportInProcess, Script: script,
		}})
		v, ok := m.lockedView("inproc")
		if !ok || v.state != StateReady || !v.urlSet || !strings.HasPrefix(v.url, "http://127.0.0.1:") || v.err != "" || v.launch || !v.inproc {
			t.Fatalf("cell ready inproc: %+v", v)
		}
		note("ready inproc", v)
	}

	// 9. In-process failure and an unknown transport both leave Error
	// with neither pointer. The missing-script error names the path.
	{
		script := filepath.Join(t.TempDir(), "missing.js")
		m := NewManager(t.TempDir(), nil, testLogger())
		t.Cleanup(m.Close)
		m.Reconcile(ctx, []store.PluginEntry{{
			Name: "missing", Enabled: true, Transport: store.PluginTransportInProcess, Script: script,
		}})
		v, ok := m.lockedView("missing")
		wantPrefix := "read script " + script + ": "
		if !ok || v.state != StateError || v.url != "" || !strings.HasPrefix(v.err, wantPrefix) || v.launch || v.inproc {
			t.Fatalf("cell inproc failure: %+v", v)
		}
		note("inproc failure", v)
	}
	{
		m := NewManager(t.TempDir(), nil, testLogger())
		t.Cleanup(m.Close)
		m.Reconcile(ctx, []store.PluginEntry{{
			Name: "bogus", Enabled: true, Transport: "nope",
		}})
		v, ok := m.lockedView("bogus")
		if !ok || v.state != StateError || v.url != "" || v.err != `unknown transport "nope"` || v.launch || v.inproc {
			t.Fatalf("cell unknown transport: %+v", v)
		}
		note("unknown transport", v)
	}

	// startLocked does not clear launch or inproc. A second start on an
	// instance that was not stopped holds both pointers. Recorded, not fixed.
	{
		dir := t.TempDir()
		script := filepath.Join(dir, "main.js")
		if err := os.WriteFile(script, []byte(sampleJSPlugin), 0o644); err != nil {
			t.Fatal(err)
		}
		m := NewManager(t.TempDir(), nil, testLogger())
		m.launchCfg = quiet
		t.Cleanup(m.Close)
		m.Reconcile(ctx, []store.PluginEntry{{
			Name: "both", Enabled: true, Transport: store.PluginTransportLaunch, Command: bin,
		}})
		m.mu.Lock()
		inst := m.instances["both"]
		inst.Entry.Transport = store.PluginTransportInProcess
		inst.Entry.Script = script
		m.mu.Unlock()
		m.startLocked(ctx, inst)
		v := viewOf(inst)
		if v.state != StateReady || !v.urlSet || v.err != "" || !v.launch || !v.inproc {
			t.Fatalf("cell start without stop: %+v", v)
		}
	}

	if len(seen) != 10 {
		t.Fatalf("plugin combinations left by the driven writers = %d (%v), want 10", len(seen), seen)
	}
	states := []State{StateConfigured, StateStarting, StateReady, StateError, StateStopped}
	if got := len(states) * 2 * 2 * 2 * 2; got != 80 {
		t.Fatalf("representable plugin combinations = %d, want 80", got)
	}
}

var errObserved = observedError{}

type observedError struct{}

func (observedError) Error() string { return "observed" }

// TestPluginStateWritersStayAtTen locks the by-reading counts: State is
// assigned at 10 sites in manager.go, and the field space is 5×2×2×2×2.
func TestPluginStateWritersStayAtTen(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "manager.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ast.Inspect(f, func(node ast.Node) bool {
		switch x := node.(type) {
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				sel, ok := lhs.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "State" {
					continue
				}
				id, ok := sel.X.(*ast.Ident)
				if ok && id.Name == "inst" {
					n++
				}
			}
		case *ast.CompositeLit:
			for _, elt := range x.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok || key.Name != "State" {
					continue
				}
				val, ok := kv.Value.(*ast.Ident)
				if ok && strings.HasPrefix(val.Name, "State") {
					n++
				}
			}
		}
		return true
	})
	if n != 10 {
		t.Fatalf("plugin State writers = %d, want 10", n)
	}
}
