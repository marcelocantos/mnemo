// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package filesnap

import "syscall"

// openFlags refuse a link, and do not wait for a writer if a pipe has
// taken the file's place.
const openFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
