// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// The daemon's real MCP surface accepts both session spellings, retains
// legacy pagination, and discloses capped SQL results.
func TestSessionAndQueryContracts(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, ".claude", "projects", "contract")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	const id = "abcdef01-1234-5678-9012-123456789012"
	var transcript strings.Builder
	for i, role := range []string{"user", "assistant", "user"} {
		fmt.Fprintf(&transcript, `{"type":%q,"uuid":"record-%d","cwd":"/work/session-contract","timestamp":"2026-11-01T10:00:0%dZ","message":{"role":%q,"content":"contract body %d"}}`+"\n", role, i, i, role, i)
	}
	if err := os.WriteFile(filepath.Join(project, id+".jsonl"), []byte(transcript.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	// A short record with no cwd/branch/topic creates messages without
	// optional session metadata; legacy id reads must still work.
	orphan := `{"type":"user","uuid":"orphan-record","timestamp":"2026-11-01T10:00:00Z","message":{"content":"tinybody"}}` + "\n"
	if err := os.WriteFile(filepath.Join(project, "orphan.jsonl"), []byte(orphan), 0o600); err != nil {
		t.Fatal(err)
	}
	d := Start(t, Options{Home: home, Env: []string{"HOME=" + home}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Start waits for the listener, not the asynchronous cold ingest. Wait
	// for both fixtures and the cwd used by latest/path resolution before
	// testing reads, so a startup race cannot mask a contract failure.
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		out, err := d.Call(ctx, "mnemo_query", map[string]any{"query": `SELECT COUNT(*) AS ready
			FROM session_summary AS ss
			LEFT JOIN session_meta AS sm ON sm.session_id = ss.session_id
			WHERE ss.session_id = 'orphan' OR sm.cwd = '/work/session-contract'`})
		if err == nil && strings.TrimSpace(out) == "ready: 2" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("contract fixtures did not finish ingesting: %q, err %v\n%s", out, err, d.Log())
		case <-tick.C:
		}
	}
	listed, err := d.client.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range listed.Tools {
		if tool.Name == "mnemo_read_session" || tool.Name == "mnemo_compacted_session" {
			for _, name := range tool.InputSchema.Required {
				if name == "session_id" || name == "session" {
					t.Fatalf("wire schema requires %s, so its alias is unusable", name)
				}
			}
		}
	}
	for _, args := range []map[string]any{
		{"session_id": id, "role": "user", "offset": 1, "limit": 1},
		{"session": id, "role": "user", "offset": 1, "limit": 1},
	} {
		out, err := d.Call(ctx, "mnemo_read_session", args)
		if err != nil || !strings.Contains(out, "contract body 2") || strings.Contains(out, "contract body 0") {
			t.Fatalf("legacy pagination or alias: %q, err %v", out, err)
		}
	}
	for _, tool := range []string{"mnemo_read_session", "mnemo_compacted_session"} {
		out, err := d.Call(ctx, tool, map[string]any{"session": "latest session-contract"})
		if err != nil || !strings.Contains(out, "Compacted view") || !strings.Contains(out, "contract body 2") {
			t.Fatalf("%s: %q, err %v", tool, out, err)
		}
		out, err = d.Call(ctx, tool, map[string]any{"session_id": "orpha"})
		if err != nil || !strings.Contains(out, "tinybody") {
			t.Fatalf("legacy metadata-free %s call: %q, err %v", tool, out, err)
		}
	}
	bin, err := ensureBinary()
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"read-session", id, "--limit", "1"},
		{"read-session", "--session", id, "--limit", "1"},
	} {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = append(os.Environ(), "MNEMO_HOME="+home, "HOME="+home, "MNEMO_ADDR="+strings.TrimSuffix(d.URL, "/mcp"))
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "contract body 0") || strings.Contains(string(out), "contract body 2") {
			t.Fatalf("CLI %v: %s, err %v", args, out, err)
		}
	}
	for _, n := range []int{100, 101} {
		out, err := d.Call(ctx, "mnemo_query", map[string]any{"query": fmt.Sprintf(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<%d) SELECT x FROM n`, n)})
		if err != nil || strings.Contains(out, "[truncated]") != (n > 100) || strings.Count(out, "x:") != 100 {
			t.Fatalf("n=%d: %q, err %v", n, out, err)
		}
	}
	out, err := d.Call(ctx, "mnemo_search", map[string]any{"query": "contract", "kinds": "message,doc", "expand": "segment"})
	if err != nil || !strings.Contains(out, "hits across message, doc") || !strings.Contains(out, "[message]") {
		t.Fatalf("expanded search left the unified surface: %q, err %v", out, err)
	}
	out, err = d.Call(ctx, "mnemo_ops", map[string]any{"op": "compress_gc", "family": "tool_outputs.text", "wait": true})
	if err != nil || !strings.Contains(out, "tool_outputs.text") {
		t.Fatalf("registry GC root is unreachable from MCP: %q, err %v", out, err)
	}
}

func TestDaemonBindFailureNamesHolder(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	bin, err := ensureBinary()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--addr", ln.Addr().String())
	home := t.TempDir()
	cmd.Env = append(os.Environ(), "MNEMO_HOME="+home, "HOME="+home)
	out, err := cmd.CombinedOutput()
	if err == nil || ctx.Err() != nil || !strings.Contains(string(out), "held by pid "+strconv.Itoa(os.Getpid())) {
		t.Fatalf("bind failure must name this listener: %s, err %v", out, err)
	}
}

func TestImageDescriptionDisabledIsDeliberate(t *testing.T) {
	home := t.TempDir()
	configDir := filepath.Join(home, ".mnemo")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	configure := func(disabled bool) {
		t.Helper()
		body := fmt.Sprintf(`{"summariser":{"disabled":true},"image_description":{"disabled":%t}}`, disabled)
		if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	configure(true)
	d := Start(t, Options{Home: home, Env: []string{"HOME=" + home}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, disabled := range []bool{true, false, true} {
		configure(disabled)
		out, err := d.Call(ctx, "mnemo_ops", map[string]any{"op": "doctor"})
		if err != nil || strings.Contains(out, "image description disabled by config") != disabled {
			t.Fatalf("disabled=%v: %s, err %v", disabled, out, err)
		}
	}
}

func TestTranscriptExclusionsApplyToLiveIngest(t *testing.T) {
	home := t.TempDir()
	project := filepath.Join(home, ".claude", "projects", "fixture")
	configDir := filepath.Join(home, ".mnemo")
	for _, dir := range []string{project, configDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write := func(id, cwd string) {
		t.Helper()
		line := fmt.Sprintf(`{"type":"user","uuid":%q,"cwd":%q,"gitBranch":"master","timestamp":"2026-11-01T10:00:00Z","message":{"content":"transcript exclusion contract"}}`+"\n", id, cwd)
		if err := os.WriteFile(filepath.Join(project, id+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"summariser":{"disabled":true},"image_description":{"disabled":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	write("included", "/work/ordinary")
	d := Start(t, Options{Home: home, Env: []string{"HOME=" + home}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Wait for the actual watch backend before creating a new transcript.
	awaitStatus := func(ready func(string) bool) {
		t.Helper()
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			out, err := d.Call(ctx, "mnemo_status", map[string]any{"max_sessions": float64(1)})
			if err == nil && ready(out) {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("status did not converge: %s, err %v", out, err)
			case <-tick.C:
			}
		}
	}
	awaitStatus(func(s string) bool { return strings.Contains(s, `"running": true`) })
	if err := os.WriteFile(filepath.Join(configDir, "config.json"), []byte(`{"summariser":{"disabled":true},"image_description":{"disabled":true},"transcript_exclusions":["/work/excluded"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	write("excluded", "/work/excluded")
	awaitStatus(func(s string) bool { return strings.Contains(s, `"excluded_files": 1`) })
	out, err := d.Call(ctx, "mnemo_query", map[string]any{"query": `SELECT COUNT(*) AS n FROM session_meta WHERE session_id = 'excluded'`})
	if err != nil || strings.TrimSpace(out) != "n: 0" {
		t.Fatalf("excluded session entered the index: %s, err %v", out, err)
	}
}
