// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package filesnap

import (
	"fmt"
	"os"
)

func openRegular(path string) (*os.File, error) {
	if fi, err := os.Lstat(path); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return os.Open(path)
}

func notDirectory(error) bool { return false }
