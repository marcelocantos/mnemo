// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/marcelocantos/mnemo/internal/store"
	"github.com/marcelocantos/mnemo/internal/upgrade"
)

// listenHolderProbeTimeout bounds identification of the process that
// already holds a listen port (🎯T161). Past this, startup reports the
// bind error alone rather than waiting on lsof, netstat, or a version
// probe.
const defaultListenHolderProbeTimeout = 2 * time.Second

var listenHolderProbeTimeout = defaultListenHolderProbeTimeout

// portHolder is what could be learned about the process listening on a
// port. mnemo is true only when the command is the daemon binary, not a
// test or a path that merely contains the name.
type portHolder struct {
	pid     int
	command string
	mnemo   bool
	version string
	lease   string
}

// identifyListenHolder is the process lookup. Tests replace it.
var identifyListenHolder = identifyListenHolderReal

// explainListenError adds the holding pid to an address-in-use failure.
// Any other error, a non-numeric port, or an unidentified holder is
// returned unchanged so a missing lsof (stock Windows, or a hung probe)
// still prints today's bind message.
func explainListenError(addr string, err error) error {
	if err == nil || !errors.Is(err, syscall.EADDRINUSE) {
		return err
	}
	port := listenPort(addr)
	if _, ok := numericPort(port); !ok {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), listenHolderProbeTimeout)
	defer cancel()
	type result struct {
		h  portHolder
		ok bool
	}
	ch := make(chan result, 1)
	go func() {
		h, ok := identifyListenHolder(ctx, port)
		ch <- result{h, ok}
	}()
	select {
	case r := <-ch:
		if ctx.Err() != nil || !r.ok || r.h.pid <= 0 {
			return err
		}
		return fmt.Errorf("%s: %w", formatPortHolder(port, r.h), err)
	case <-ctx.Done():
		return err
	}
}

func formatPortHolder(port string, h portHolder) string {
	return fmt.Sprintf("port %s held by pid %d (%s); refusing to start", port, h.pid, h.identity())
}

func (h portHolder) identity() string {
	if h.mnemo {
		id := "another mnemo"
		if h.version != "" {
			id = "mnemo " + h.version
		}
		if h.lease != "" {
			return id + ", lease " + h.lease
		}
		return id
	}
	name := h.command
	if name == "" {
		name = "unknown"
	}
	return "unrelated process " + name
}

func numericPort(port string) (string, bool) {
	if port == "" {
		return "", false
	}
	for _, r := range port {
		if r < '0' || r > '9' {
			return "", false
		}
	}
	return port, true
}

func identifyListenHolderReal(ctx context.Context, port string) (portHolder, bool) {
	var h portHolder
	var ok bool
	if runtime.GOOS == "windows" {
		h, ok = holderFromNetstat(ctx, port)
	} else {
		h, ok = holderFromLsof(ctx, port)
	}
	if !ok || h.pid <= 0 {
		return portHolder{}, false
	}
	h.mnemo = isMnemoDaemonCommand(h.command)
	if !h.mnemo {
		return h, true
	}
	h.version = mnemoVersionOf(ctx, h.pid)
	h.lease = leaseMatchingPID(h.pid)
	return h, true
}

func isMnemoDaemonCommand(command string) bool {
	base := strings.TrimSpace(command)
	// Command strings arrive from lsof, ps, and tasklist. Split on both
	// separators so a Windows path is still the daemon when this check
	// runs in a cross-compiled test.
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	base = strings.TrimSuffix(strings.ToLower(base), ".exe")
	return base == "mnemo"
}

// holderFromLsof reads `lsof -F pcn` for listeners on port. The command
// name is lsof's `c` field, which is the process name rather than a path.
func holderFromLsof(ctx context.Context, port string) (portHolder, bool) {
	out, err := exec.CommandContext(ctx, "lsof", "-nP", "-iTCP:"+port, "-sTCP:LISTEN", "-F", "pcn").Output()
	if err != nil || len(out) == 0 {
		return portHolder{}, false
	}
	var h portHolder
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			if h.pid == 0 {
				h.pid, _ = strconv.Atoi(strings.TrimSpace(line[1:]))
			}
		case 'c':
			if h.command == "" {
				h.command = strings.TrimSpace(line[1:])
			}
		}
	}
	if h.pid <= 0 {
		return portHolder{}, false
	}
	return h, true
}

func holderFromNetstat(ctx context.Context, port string) (portHolder, bool) {
	out, err := exec.CommandContext(ctx, "netstat", "-ano", "-p", "TCP").Output()
	if err != nil {
		return portHolder{}, false
	}
	needle := ":" + port
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.Contains(line, "LISTENING") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		local := fields[1]
		if !strings.HasSuffix(local, needle) {
			continue
		}
		pid, err := strconv.Atoi(fields[len(fields)-1])
		if err != nil || pid <= 0 {
			continue
		}
		return portHolder{pid: pid, command: windowsImageName(ctx, pid)}, true
	}
	return portHolder{}, false
}

func windowsImageName(ctx context.Context, pid int) string {
	out, err := exec.CommandContext(ctx, "tasklist", "/FI", "PID eq "+strconv.Itoa(pid), "/FO", "CSV", "/NH").Output()
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(out))
	if !strings.HasPrefix(line, `"`) {
		return ""
	}
	rest := line[1:]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return ""
	}
	return rest[:end]
}

// mnemoVersionOf runs `<exe> --version` only when pid's executable is
// the mnemo daemon. A test binary or an unrelated command is not executed.
func mnemoVersionOf(ctx context.Context, pid int) string {
	if ctx.Err() != nil {
		return ""
	}
	exe := executablePath(ctx, pid)
	if !isMnemoDaemonCommand(exe) {
		return ""
	}
	if _, err := os.Stat(exe); err != nil {
		return ""
	}
	out, err := exec.CommandContext(ctx, exe, "--version").Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	if len(fields) >= 2 && fields[0] == "mnemo" {
		return fields[1]
	}
	return ""
}

func executablePath(ctx context.Context, pid int) string {
	if runtime.GOOS == "windows" {
		out, err := exec.CommandContext(ctx, "powershell", "-NoProfile", "-Command",
			"(Get-Process -Id "+strconv.Itoa(pid)+").Path").Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	out, err := exec.CommandContext(ctx, "ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// leaseMatchingPID returns the background-lease holder id when that
// holder is this pid. A lease owned by a different process is not
// reported against the port, because the two are not the same fact.
func leaseMatchingPID(pid int) string {
	if pid <= 0 {
		return ""
	}
	home, err := store.EffectiveHome()
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(upgrade.DefaultLeasePath(home))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(data), "\n")
	holder := strings.TrimSpace(line)
	if holder == "" || holderPID(holder) != pid {
		return ""
	}
	return holder
}

func holderPID(holder string) int {
	i := strings.LastIndex(holder, ":")
	if i < 0 || i == len(holder)-1 {
		return 0
	}
	n, err := strconv.Atoi(holder[i+1:])
	if err != nil {
		return 0
	}
	return n
}
