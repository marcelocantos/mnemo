// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backgroundcmd

import "golang.org/x/sys/unix"

func backgroundGroupMembers(pgid int) (pids []int, hasSecurity bool, err error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, false, err
	}
	for _, proc := range procs {
		if int(proc.Eproc.Pgid) == pgid {
			pids = append(pids, int(proc.Proc.P_pid))
			hasSecurity = hasSecurity || unix.ByteSliceToString(proc.Proc.P_comm[:]) == "security"
		}
	}
	return pids, hasSecurity, nil
}
