// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package backgroundcmd

func checkLoginKeychain() error { return nil }
