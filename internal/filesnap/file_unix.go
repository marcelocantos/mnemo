// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package filesnap

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// openRegular opens a regular file and nothing else: not through a link,
// and without waiting for a writer if a pipe has taken its place.
func openRegular(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return f, nil
}

func notDirectory(err error) bool { return errors.Is(err, syscall.ENOTDIR) }
