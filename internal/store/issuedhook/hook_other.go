// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package issuedhook

import "fmt"

// Counts is how many bytes SQLite has passed to pwrite and write.
type Counts struct {
	Pwrite uint64
	Write  uint64
}

// Install is Darwin-only. The unix VFS system-call table is not wrapped
// on other platforms.
func Install() error {
	return fmt.Errorf("sqlite issued counter: darwin only")
}

// Read returns zero counters where Install cannot run.
func Read() Counts { return Counts{} }
