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
	return int64(st.Ino), time.Unix(st.Ctimespec.Unix())
}
