// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux

package filesnap

import (
	"os"
	"time"
)

// identity has nothing to offer here, so every known file is read again on
// each scan and a snapshot is dated by its read.
func identity(os.FileInfo) (ino int64, changed time.Time) { return 0, time.Time{} }

// clockTick has nothing to add where there is no change time.
const clockTick time.Duration = 0
