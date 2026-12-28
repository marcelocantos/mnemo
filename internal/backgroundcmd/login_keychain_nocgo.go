// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build darwin && !cgo

package backgroundcmd

import "errors"

func checkLoginKeychain() error {
	return errors.New("login keychain status unavailable in a build without cgo")
}
