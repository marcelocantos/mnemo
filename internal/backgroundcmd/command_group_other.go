// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build unix && !darwin

package backgroundcmd

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func backgroundGroupMembers(pgid int) (pids []int, hasSecurity bool, err error) {
	const listTimeout = time.Second
	ctx, cancel := context.WithTimeout(context.Background(), listTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ax", "-o", "pid=,pgid=,comm=").Output()
	if err != nil {
		return nil, false, err
	}
	for line := range strings.Lines(string(out)) {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			return nil, false, fmt.Errorf("incomplete process listing")
		}
		if fields[1] == strconv.Itoa(pgid) {
			pid, err := strconv.Atoi(fields[0])
			if err != nil {
				return nil, false, err
			}
			pids = append(pids, pid)
			hasSecurity = hasSecurity || filepath.Base(fields[2]) == "security"
		}
	}
	return pids, hasSecurity, nil
}
