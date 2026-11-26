// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Losing singleton ownership stops the shipped daemon's workers through
// its bounded drain. Use real persistence, MCP and a private lease file.
func TestDaemonDrainsAfterLeaseLoss(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, ".mnemo")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	config := `{"disable_upgrade_check":true,"summariser":{"disabled":true},"image_description":{"disabled":true},"backup":{"disabled":true}}`
	if err := os.WriteFile(filepath.Join(state, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	d := Start(t, Options{Home: home, Env: []string{"HOME=" + home}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := d.Call(ctx, "mnemo_stats", nil); err != nil {
		t.Fatal(err)
	}
	lease := filepath.Join(state, "background.lease")
	// Readiness implies the initial acquisition has run; confirm it before
	// supplying another holder so a missing acquisition cannot pass.
	data, err := os.ReadFile(lease)
	if err != nil || !strings.Contains(string(data), fmt.Sprintf(":%d\n", d.cmd.Process.Pid)) {
		t.Fatalf("daemon did not own lease: %q %v", data, err)
	}
	done := make(chan error, 1)
	cmd := d.cmd
	d.cmd = nil // This test owns Wait; Stop still closes the client/cancels.
	go func() { done <- cmd.Wait() }()
	exited := false
	defer func() {
		if !exited {
			d.cancel()
			<-done
		}
	}()
	thief := fmt.Sprintf("fixture-thief\n%d\n", time.Now().UnixNano())
	if err := os.WriteFile(lease, []byte(thief), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		exited = true
		if err != nil {
			t.Fatalf("daemon did not drain cleanly: %v\n%s", err, d.Log())
		}
	case <-ctx.Done():
		t.Fatalf("daemon kept running after lease loss\n%s", d.Log())
	}
	if !strings.Contains(d.Log(), "background lease lost") || !strings.Contains(d.Log(), "mnemo serve drained cleanly") {
		t.Fatalf("missing bounded drain evidence\n%s", d.Log())
	}
	remaining, err := os.ReadFile(lease)
	if err != nil || string(remaining) != thief {
		t.Fatalf("drain changed the new holder's lease: %q %v", remaining, err)
	}
}
