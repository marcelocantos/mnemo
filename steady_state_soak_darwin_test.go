// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Bounds from cv job 744 (2026-12-09), the empty-home run of the pinned
// 0.119.0 binary. The noisiest minute was 0.14 CPU-seconds, ten of those
// minutes is 1.40, every idle-wakeup sample was 0, and the footprint
// peak was 21 MB. The tree-build band is not taken yet.
const (
	steadyStateSoak           = 10 * time.Minute
	steadyStateCPUMaxCS       = 140 // 1.40 CPU-seconds, in centiseconds
	steadyStateIdleWakeups    = 0
	steadyStateFootprintMaxKB = 21 * 1024
	steadyStateWakeupGap      = 30 * time.Second
	installedDaemonPort       = 19419

	steadyStateReadyTimeout = 60 * time.Second
	steadyStateStopTimeout  = 15 * time.Second
)

// Switches cv job 744 turned off. image_description and backup and the
// summariser default on; the others are named so this home matches the
// home that produced the bounds.
const steadyStateConfig = `{
  "summariser": {"disabled": true},
  "disable_upgrade_check": true,
  "auto_upgrade": {"enabled": false},
  "backup": {"disabled": true},
  "pricing": {"enabled": false},
  "streaming_segmentation": {"enabled": false},
  "compression": {"auto_backfill": false},
  "cost_reconciliation": {"enabled": false},
  "image_embeddings": {"enabled": false},
  "image_description": {"disabled": true}
}
`

// TestSteadyStateSoak is the make test gate for 🎯T294. It starts the
// built binary with a temporary home, no MCP client, and the workers
// above off, on its own loopback port, and holds it for 10 minutes.
func TestSteadyStateSoak(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, ".mnemo")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "config.json"), []byte(steadyStateConfig), 0o600); err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(t.TempDir(), "mnemo")
	build := exec.Command("go", "build", "-tags", "sqlite_fts5", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}

	port := freeLoopbackPort(t)
	if port == installedDaemonPort {
		t.Fatal("refusing to listen on the installed daemon port 19419")
	}
	addr := fmt.Sprintf("127.0.0.1:%d", port)

	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	liveDB := filepath.Join(userHome, ".mnemo", "mnemo.db")
	tempDB := filepath.Join(home, ".mnemo", "mnemo.db")

	cmd := exec.Command(bin, "--home", home, "--addr", addr)
	cmd.Env = soakEnv(home)
	cmd.Stdin = strings.NewReader("")
	var logBuf bytes.Buffer
	cmd.Stdout = &logBuf
	cmd.Stderr = &logBuf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		stopDaemon(cmd)
		removeOwnEmptyCrashFile(userHome, pid, logBuf.String())
	}
	defer stop()

	loadStart := load1String()
	t.Logf("pid=%d addr=%s home=%s load1_start=%s", pid, addr, home, loadStart)
	windowStart := time.Now()
	startCPU, err := processCPUCentiseconds(pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitListening(addr, pid, steadyStateReadyTimeout); err != nil {
		t.Fatalf("%v\n%s", err, logBuf.String())
	}
	if err := assertDatabase(pid, liveDB, tempDB); err != nil {
		t.Fatal(err)
	}

	deadline := windowStart.Add(steadyStateSoak)
	for time.Now().Before(deadline) {
		if err := processAlive(pid); err != nil {
			t.Fatalf("daemon exited during the soak: %v\n%s", err, logBuf.String())
		}
		remain := time.Until(deadline)
		step := 5 * time.Second
		if remain < step {
			step = remain
		}
		time.Sleep(step)
	}
	if err := processAlive(pid); err != nil {
		t.Fatalf("daemon exited before measurement: %v\n%s", err, logBuf.String())
	}
	endCPU, err := processCPUCentiseconds(pid)
	if err != nil {
		t.Fatal(err)
	}
	cpu := endCPU - startCPU
	footKB, err := processFootprintKB(pid)
	if err != nil {
		t.Fatal(err)
	}
	wakeups, err := processIdleWakeups(pid)
	if err != nil {
		t.Fatal(err)
	}
	loadEnd := load1String()
	t.Logf("steady-state cpu_centiseconds=%d idle_wakeups=%d footprint_kb=%d load1_start=%s load1_end=%s pid=%d", cpu, wakeups, footKB, loadStart, loadEnd, pid)

	var misses []string
	if cpu > steadyStateCPUMaxCS {
		misses = append(misses, fmt.Sprintf("CPU seconds %.2f, bound %.2f", float64(cpu)/100, float64(steadyStateCPUMaxCS)/100))
	}
	if wakeups != steadyStateIdleWakeups {
		misses = append(misses, fmt.Sprintf("idle wakeups %d, bound %d", wakeups, steadyStateIdleWakeups))
	}
	if footKB > steadyStateFootprintMaxKB {
		misses = append(misses, fmt.Sprintf("end footprint %.2f MB, bound %.2f MB", float64(footKB)/1024, float64(steadyStateFootprintMaxKB)/1024))
	}
	if len(misses) > 0 {
		t.Fatalf("steady-state soak exceeded the recorded bound: %s", strings.Join(misses, "; "))
	}
}

func load1String() string {
	out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output()
	if err != nil {
		return "unknown"
	}
	fields := strings.Fields(strings.Trim(string(out), "{}\n "))
	if len(fields) == 0 {
		return "unknown"
	}
	return fields[0]
}

func soakEnv(home string) []string {
	drop := map[string]bool{
		"GROK_HOME":           true,
		"CODEX_HOME":          true,
		"OMP_HOME":            true,
		"CURSOR_HOME":         true,
		"PI_CODING_AGENT_DIR": true,
		"MNEMO_HOME":          true,
		"MNEMO_ADDR":          true,
	}
	env := make([]string, 0, len(os.Environ())+1)
	for _, e := range os.Environ() {
		key, _, _ := strings.Cut(e, "=")
		if drop[key] {
			continue
		}
		env = append(env, e)
	}
	return append(env, "MNEMO_HOME="+home)
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func waitListening(addr string, pid int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := processAlive(pid); err != nil {
			return fmt.Errorf("daemon exited before listening: %w", err)
		}
		conn, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err == nil {
			conn.Close()
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("daemon did not listen on %s within %s", addr, timeout)
}

func assertDatabase(pid int, liveDB, tempDB string) error {
	out, err := exec.Command("lsof", "-nP", "-p", strconv.Itoa(pid)).CombinedOutput()
	text := string(out)
	if strings.Contains(text, liveDB) {
		return fmt.Errorf("daemon opened the live database %s", liveDB)
	}
	if !strings.Contains(text, tempDB) {
		if err != nil {
			return fmt.Errorf("lsof: %v\n%s", err, text)
		}
		return fmt.Errorf("daemon has not opened %s\n%s", tempDB, text)
	}
	return nil
}

func processAlive(pid int) error {
	if err := syscall.Kill(pid, 0); err != nil {
		return err
	}
	return nil
}

func processCPUCentiseconds(pid int) (int, error) {
	out, err := exec.Command("ps", "-o", "time=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, fmt.Errorf("ps time: %w", err)
	}
	cs, err := parsePSTimeCentiseconds(string(out))
	if err != nil {
		return 0, err
	}
	return cs, nil
}

// parsePSTimeCentiseconds reads a macOS ps TIME field. Minutes can
// exceed 59 (144:27.44 is 144 minutes), and the fraction is hundredths.
func parsePSTimeCentiseconds(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty ps time")
	}
	parts := strings.Split(s, ":")
	var hours, minutes int
	var secField string
	switch len(parts) {
	case 1:
		secField = parts[0]
	case 2:
		var err error
		minutes, err = strconv.Atoi(parts[0])
		if err != nil {
			return 0, fmt.Errorf("ps time %q: %w", s, err)
		}
		secField = parts[1]
	case 3:
		var err error
		hours, err = strconv.Atoi(parts[0])
		if err != nil {
			return 0, fmt.Errorf("ps time %q: %w", s, err)
		}
		minutes, err = strconv.Atoi(parts[1])
		if err != nil {
			return 0, fmt.Errorf("ps time %q: %w", s, err)
		}
		secField = parts[2]
	default:
		return 0, fmt.Errorf("ps time %q", s)
	}
	sec, err := strconv.ParseFloat(secField, 64)
	if err != nil {
		return 0, fmt.Errorf("ps time %q: %w", s, err)
	}
	total := (hours*3600+minutes*60)*100 + int(sec*100+0.5)
	return total, nil
}

func processFootprintKB(pid int) (int, error) {
	out, err := exec.Command("footprint", strconv.Itoa(pid)).CombinedOutput()
	if err != nil && !bytes.Contains(out, []byte("phys_footprint:")) {
		return 0, fmt.Errorf("footprint: %w\n%s", err, out)
	}
	kb, err := parseFootprintKB(string(out))
	if err != nil {
		return 0, err
	}
	return kb, nil
}

var physFootprintRE = regexp.MustCompile(`(?m)^[ \t]*phys_footprint:\s+([0-9]+(?:\.[0-9]+)?)\s*(B|KB|MB|GB)\s*$`)

func parseFootprintKB(text string) (int, error) {
	m := physFootprintRE.FindStringSubmatch(text)
	if m == nil {
		return 0, fmt.Errorf("footprint output has no phys_footprint line:\n%s", text)
	}
	value, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, err
	}
	var kb float64
	switch m[2] {
	case "B":
		kb = value / 1024
	case "KB":
		kb = value
	case "MB":
		kb = value * 1024
	case "GB":
		kb = value * 1024 * 1024
	default:
		return 0, fmt.Errorf("footprint unit %q", m[2])
	}
	return int(kb + 0.5), nil
}

func processIdleWakeups(pid int) (int, error) {
	gap := strconv.Itoa(int(steadyStateWakeupGap / time.Second))
	cmd := exec.Command("top", "-l", "2", "-s", gap, "-pid", strconv.Itoa(pid), "-stats", "pid,idlew")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("top: %w\n%s", err, out)
	}
	n, err := parseIdleWakeups(string(out))
	if err != nil {
		return 0, err
	}
	return n, nil
}

var idleWakeupRE = regexp.MustCompile(`(?m)^[ \t]*(\d+)[ \t]+(\d+)[ \t]*$`)

// parseIdleWakeups returns the second top sample. top -l 2 prints a
// cumulative sample and then the interval sample; the record uses the
// second.
func parseIdleWakeups(text string) (int, error) {
	matches := idleWakeupRE.FindAllStringSubmatch(text, -1)
	if len(matches) < 2 {
		return 0, fmt.Errorf("top did not print two idle-wakeup samples:\n%s", text)
	}
	return strconv.Atoi(matches[1][2])
}

func stopDaemon(cmd *exec.Cmd) {
	if cmd.Process == nil {
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(steadyStateStopTimeout):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		<-done
	}
}

var crashPathRE = regexp.MustCompile(`crash-\d{8}-\d{6}-(\d+)\.log`)

// removeOwnEmptyCrashFile deletes the empty crash log this process
// created. Crash logs follow the OS home, not --home. Only a zero-byte
// file whose name contains this pid is removed.
func removeOwnEmptyCrashFile(userHome string, pid int, logText string) {
	dir := filepath.Join(userHome, ".mnemo", "crash")
	for _, m := range crashPathRE.FindAllStringSubmatch(logText, -1) {
		if m[1] != strconv.Itoa(pid) {
			continue
		}
		path := filepath.Join(dir, m[0])
		st, err := os.Stat(path)
		if err != nil || st.Size() != 0 {
			continue
		}
		_ = os.Remove(path)
	}
}

func TestSteadyStateSampleParsing(t *testing.T) {
	cs, err := parsePSTimeCentiseconds("  0:00.16\n")
	if err != nil || cs != 16 {
		t.Fatalf("0:00.16 -> %d %v", cs, err)
	}
	cs, err = parsePSTimeCentiseconds("144:27.44")
	if err != nil || cs != (144*60+27)*100+44 {
		t.Fatalf("144:27.44 -> %d %v", cs, err)
	}
	cs, err = parsePSTimeCentiseconds("1:02:03.50")
	if err != nil || cs != (1*3600+2*60)*100+350 {
		t.Fatalf("1:02:03.50 -> %d %v", cs, err)
	}

	kb, err := parseFootprintKB("    phys_footprint: 1120 KB\n    phys_footprint_peak: 1120 KB\n")
	if err != nil || kb != 1120 {
		t.Fatalf("1120 KB -> %d %v", kb, err)
	}
	kb, err = parseFootprintKB("phys_footprint: 21 MB\n")
	if err != nil || kb != 21*1024 {
		t.Fatalf("21 MB -> %d %v", kb, err)
	}
	kb, err = parseFootprintKB("phys_footprint: 19.5 MB\n")
	if err != nil || kb != 19968 {
		t.Fatalf("19.5 MB -> %d %v", kb, err)
	}

	wake, err := parseIdleWakeups("PID    IDLEW\n28183  5\nPID    IDLEW\n28183  0\n")
	if err != nil || wake != 0 {
		t.Fatalf("second sample -> %d %v", wake, err)
	}
	wake, err = parseIdleWakeups("PID IDLEW\n1  0\nPID IDLEW\n1  22\n")
	if err != nil || wake != 22 {
		t.Fatalf("second sample 22 -> %d %v", wake, err)
	}
}
