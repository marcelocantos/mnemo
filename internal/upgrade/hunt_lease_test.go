// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package upgrade

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestHuntLiveHolderKeepsWorkersAfterLeaseTheft(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "background.lease")
	var clock time.Time
	now := func() time.Time { return clock }
	clock = time.Unix(1_700_000_000, 0)
	a, err := NewLease(&LeaseArgs{Path: path, HolderID: "holder-a", TTL: time.Second, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewLease(&LeaseArgs{Path: path, HolderID: "holder-b", TTL: time.Second, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := a.TryAcquire(); err != nil || !ok {
		t.Fatalf("acquire: ok=%v err=%v", ok, err)
	}
	a.SetRunningBackground(true)
	defer a.Release()
	defer b.Release()
	clock = clock.Add(2 * time.Second)
	if ok, err := b.TryAcquire(); err != nil || ok {
		t.Fatalf("a live holder must not lose its workers to an expired heartbeat: ok=%v err=%v", ok, err)
	}
	if err := a.Heartbeat(); err != nil {
		t.Fatal(err)
	}
	if !a.Held() || !a.RunningBackground() || b.Held() {
		t.Fatalf("after attempted theft held=%v runningBG=%v thiefHeld=%v",
			a.Held(), a.RunningBackground(), b.Held())
	}
}

func TestHuntLeaseLossCancelsWorkers(t *testing.T) {
	for _, mode := range []string{"stolen", "missing", "malformed", "acquire"} {
		t.Run(mode, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "lease")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var a *Lease
			calls := 0
			var err error
			a, err = NewLease(&LeaseArgs{Path: path, HolderID: "a", OnLost: func() {
				calls++
				if a.Held() || a.RunningBackground() {
					t.Error("loss callback saw held workers")
				}
				cancel()
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer a.Release()
			if ok, err := a.TryAcquire(); err != nil || !ok {
				t.Fatalf("acquire: %v %v", ok, err)
			}
			a.SetRunningBackground(true)
			switch mode {
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "malformed":
				if err := os.WriteFile(path, []byte("bad"), 0o600); err != nil {
					t.Fatal(err)
				}
			default:
				data := fmt.Sprintf("b\n%d\n", time.Now().UnixNano())
				if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "acquire" {
				_, _ = a.TryAcquire()
			} else {
				_ = a.Heartbeat()
			}
			if ctx.Err() != context.Canceled || calls != 1 {
				t.Fatalf("workers not cancelled once: %v calls=%d", ctx.Err(), calls)
			}
			_ = a.Heartbeat()
			if calls != 1 {
				t.Fatal("repeated loss notification")
			}
		})
	}
}

func TestHuntLeaseHeartbeatWriteFailureCancelsWorkers(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lease")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a, err := NewLease(&LeaseArgs{Path: path, HolderID: "a", OnLost: cancel})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	if ok, err := a.TryAcquire(); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	a.SetRunningBackground(true)
	if err := os.Mkdir(path+".tmp."+strconv.Itoa(os.Getpid()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := a.Heartbeat(); err == nil {
		t.Fatal("heartbeat should fail writing temp")
	}
	a.SetRunningBackground(true) // A start already in flight cannot restore the flag.
	if ctx.Err() != context.Canceled || a.Held() || a.RunningBackground() {
		t.Fatal("write failure retained workers")
	}
}

func TestLeaseLockProcessFixture(t *testing.T) {
	path := os.Getenv("MNEMO_LEASE_FIXTURE")
	if path == "" {
		return
	}
	a, err := NewLease(&LeaseArgs{Path: path, HolderID: "fixture", TTL: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := a.TryAcquire(); err != nil || !ok {
		t.Fatalf("acquire: %v %v", ok, err)
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
	// Deliberately skip Release: process death must release the OS lock.
	os.Exit(0)
}

func TestLeaseLockSurvivesTTLUntilProcessExit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lease")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLeaseLockProcessFixture$")
	cmd.Env = append(os.Environ(), "MNEMO_LEASE_FIXTURE="+path)
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	}()
	if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("child readiness: %q %v", line, err)
	}
	b, err := NewLease(&LeaseArgs{Path: path, HolderID: "parent", TTL: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	time.Sleep(10 * time.Millisecond)
	if ok, err := b.TryAcquire(); err != nil || ok {
		t.Fatalf("stole live process lock: %v %v", ok, err)
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := b.TryAcquire(); err != nil || !ok {
		t.Fatalf("lock not released by process exit: %v %v", ok, err)
	}
}
