// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"os"
	"syscall"
	"time"
)

func identity(fi os.FileInfo) (ino int64, changed time.Time) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, time.Time{}
	}
	return int64(st.Ino), time.Unix(st.Ctim.Unix())
}

// clockTick is how far a change time can lag the change: the kernel stamps
// files with the time of its last timer tick, 10 ms at the slowest setting.
const clockTick time.Duration = 10 * time.Millisecond
