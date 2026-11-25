// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/store"
	"github.com/marcelocantos/mnemo/internal/upgrade"
)

func TestPortHolderIdentity(t *testing.T) {
	mnemo := formatPortHolder("19419", portHolder{
		pid: 9, command: "mnemo", mnemo: true, version: "0.118.0", lease: "host:9",
	})
	for _, want := range []string{"port 19419 held by pid 9", "mnemo 0.118.0", "lease host:9", "refusing to start"} {
		if !strings.Contains(mnemo, want) {
			t.Errorf("mnemo holder message %q missing %q", mnemo, want)
		}
	}
	if strings.Contains(mnemo, "unrelated") {
		t.Errorf("a mnemo holder must not be described as unrelated: %s", mnemo)
	}

	other := formatPortHolder("19419", portHolder{pid: 9, command: "python"})
	if !strings.Contains(other, "unrelated process python") {
		t.Errorf("unrelated holder: %s", other)
	}
	if strings.Contains(other, "another mnemo") || strings.Contains(other, "lease") {
		t.Errorf("unrelated holder must not look like a mnemo daemon: %s", other)
	}

	bare := formatPortHolder("19419", portHolder{pid: 4, command: "mnemo", mnemo: true})
	if !strings.Contains(bare, "another mnemo") || strings.Contains(bare, "lease") {
		t.Errorf("mnemo without a version or lease: %s", bare)
	}
}

func TestExplainListenErrorDegradesWithoutHolder(t *testing.T) {
	orig := identifyListenHolder
	identifyListenHolder = func(context.Context, string) (portHolder, bool) {
		return portHolder{}, false
	}
	t.Cleanup(func() { identifyListenHolder = orig })

	err := explainListenError("127.0.0.1:19419", syscall.EADDRINUSE)
	if err == nil || strings.Contains(err.Error(), "held by") {
		t.Fatalf("unknown holder must keep today's error, got %v", err)
	}
	if !errorsIsAddrInUse(err) {
		t.Fatalf("bind error should still unwrap, got %v", err)
	}
}

func TestExplainListenErrorDoesNotWaitOnHolderProbe(t *testing.T) {
	origTimeout := listenHolderProbeTimeout
	listenHolderProbeTimeout = 40 * time.Millisecond
	t.Cleanup(func() { listenHolderProbeTimeout = origTimeout })

	orig := identifyListenHolder
	identifyListenHolder = func(ctx context.Context, _ string) (portHolder, bool) {
		<-ctx.Done()
		return portHolder{pid: 1, command: "mnemo", mnemo: true}, true
	}
	t.Cleanup(func() { identifyListenHolder = orig })

	start := time.Now()
	err := explainListenError("127.0.0.1:19419", syscall.EADDRINUSE)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("holder probe blocked startup for %s", elapsed)
	}
	if err == nil || strings.Contains(err.Error(), "held by") {
		t.Fatalf("a probe that misses the deadline must degrade, got %v", err)
	}
}

func TestExplainListenErrorIgnoresOtherFailures(t *testing.T) {
	orig := identifyListenHolder
	identifyListenHolder = func(context.Context, string) (portHolder, bool) {
		t.Error("lookup ran for an error that is not address-in-use")
		return portHolder{pid: 1, mnemo: true}, true
	}
	t.Cleanup(func() { identifyListenHolder = orig })

	err := explainListenError("127.0.0.1:19419", syscall.EACCES)
	if err != syscall.EACCES {
		t.Fatalf("non-bind error changed: %v", err)
	}
}

func TestLeaseMatchesHoldingPIDOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv(store.MnemoHomeEnv, home)
	if err := os.MkdirAll(filepath.Join(home, ".mnemo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(upgrade.DefaultLeasePath(home), []byte("testhost:4242\n1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := leaseMatchingPID(4242); got != "testhost:4242" {
		t.Fatalf("matching pid lease = %q", got)
	}
	if got := leaseMatchingPID(1); got != "" {
		t.Fatalf("a different pid must not inherit the lease, got %q", got)
	}
}

func TestMnemoVersionSkipsNonDaemon(t *testing.T) {
	start := time.Now()
	if got := mnemoVersionOf(context.Background(), os.Getpid()); got != "" {
		t.Fatalf("this test process is not the mnemo daemon, got version %q", got)
	}
	if time.Since(start) > time.Second {
		t.Fatal("version probe executed a non-daemon")
	}
}

func TestIsMnemoDaemonCommand(t *testing.T) {
	if !isMnemoDaemonCommand("mnemo") || !isMnemoDaemonCommand(`C:\mnemo.exe`) {
		t.Fatal("daemon binary should match")
	}
	for _, name := range []string{"mnemo.test", "python", "mnemo-summariser", ""} {
		if isMnemoDaemonCommand(name) {
			t.Errorf("%q is not the daemon", name)
		}
	}
}

func errorsIsAddrInUse(err error) bool {
	return err != nil && strings.Contains(err.Error(), syscall.EADDRINUSE.Error())
}
