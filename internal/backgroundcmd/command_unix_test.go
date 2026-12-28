// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package backgroundcmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBackgroundCommandCleansUpProcessGroup(t *testing.T) {
	for _, leaderExits := range []bool{false, true} {
		name := "running leader"
		if leaderExits {
			name = "exited leader"
		}
		t.Run(name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "child.pid")
			// The only descendant is a fixed, harmless sleep. It keeps stdout
			// open, including when the shell deliberately exits first.
			script := `/bin/sleep 10 & printf '%s %s\n' "$$" "$!" > "$1"; wait`
			if leaderExits {
				script = `/bin/sleep 10 & printf '%s %s\n' "$$" "$!" > "$1"; exit 0`
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cmd := Command(ctx, "/bin/sh", "-c", script, "fixture", pidFile)
			var output strings.Builder
			cmd.Stdout = &output
			done := make(chan error, 1)
			go func() { done <- run(ctx, cmd, func() error { return nil }) }()

			var leader, pid int
			for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				body, err := os.ReadFile(pidFile)
				if fields := strings.Fields(string(body)); err == nil && len(fields) == 2 {
					leader, _ = strconv.Atoi(fields[0])
					pid, _ = strconv.Atoi(fields[1])
					if leader > 1 && pid > 1 {
						break
					}
				}
			}
			if leader <= 1 || pid <= 1 {
				t.Fatal("fixture did not report its leader and child PIDs")
			}
			childGone := false
			t.Cleanup(func() {
				if !childGone {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			})
			if leaderExits {
				deadline := time.Now().Add(750 * time.Millisecond)
				for !errors.Is(syscall.Kill(leader, 0), syscall.ESRCH) {
					if time.Now().After(deadline) {
						t.Fatal("fixture leader never exited")
					}
					time.Sleep(time.Millisecond)
				}
			}

			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Error("cancelled command returned success")
				}
			case <-time.After(2 * time.Second):
				t.Error("cancelled command still waiting on the descendant")
			}
			for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
					childGone = true
					return
				}
			}
			t.Errorf("descendant %d survived cancellation", pid)
		})
	}
}

func TestBackgroundCommandLeavesProtectedGroupAlive(t *testing.T) {
	dir := t.TempDir()
	security := filepath.Join(dir, "security")
	binary, err := os.ReadFile("/bin/sleep")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(security, binary, 0o700); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		if out, err := exec.Command("/usr/bin/codesign", "--force", "--sign", "-", security).CombinedOutput(); err != nil {
			t.Fatalf("ad-hoc sign copied sleep: %s: %v", out, err)
		}
	}
	for _, tc := range []struct {
		name, binary string
		checkErr     error
		cause        error
	}{
		{"security descendant on cancel", security, nil, context.Canceled},
		{"security descendant on drain timeout", security, nil, exec.ErrWaitDelay},
		{"plain descendant after lock", "/bin/sleep", errors.New("login keychain locked"), context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "child.pid")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			script := `"$1" 10 & printf '%s\n' "$!" > "$2"; wait`
			if tc.cause == exec.ErrWaitDelay {
				script = `"$1" 10 & printf '%s\n' "$!" > "$2"; exit 0`
			}
			cmd := Command(ctx, "/bin/sh", "-c", script, "fixture", tc.binary, pidFile)
			cmd.Stdout = new(strings.Builder)
			done := make(chan error, 1)
			go func() { done <- run(ctx, cmd, func() error { return tc.checkErr }) }()
			var pid int
			for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				raw, err := os.ReadFile(pidFile)
				if err == nil {
					pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
					if pid > 1 {
						break
					}
				}
			}
			if pid <= 1 {
				t.Fatal("fixture did not report its child PID")
			}
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			// Wait for the forked shell child to exec the fixture binary.
			alive := func() bool {
				out, err := exec.Command("/bin/ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
				return err == nil && filepath.Base(strings.TrimSpace(string(out))) == filepath.Base(tc.binary)
			}
			for deadline := time.Now().Add(time.Second); !alive(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("fixture PID %d did not exec %s", pid, tc.binary)
				}
			}
			if tc.cause == context.Canceled {
				cancel()
			}
			select {
			case err := <-done:
				if !errors.Is(err, ErrAbandoned) || !errors.Is(err, tc.cause) {
					t.Errorf("expected abandonment with cause %v, got %v", tc.cause, err)
				}
			case <-time.After(3 * time.Second):
				t.Error("runner did not return while the protected group was alive")
			}
			if !alive() {
				t.Errorf("protected process %d did not survive", pid)
			}
		})
	}
}
