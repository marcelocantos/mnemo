// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"errors"
	"syscall"
)

// addrInUse reports whether err is a bind failure because another
// process already listens on the address.
func addrInUse(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}
