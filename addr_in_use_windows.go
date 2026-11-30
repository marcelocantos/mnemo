// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package main

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// addrInUse reports whether err is a bind failure because another
// process already listens on the address. Winsock reports this as
// WSAEADDRINUSE, which syscall.EADDRINUSE (an invented errno on
// Windows) does not match, so without this the netstat lookup in
// explainListenError was never reached on Windows.
func addrInUse(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE) || errors.Is(err, syscall.EADDRINUSE)
}
