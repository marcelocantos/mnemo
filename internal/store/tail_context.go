// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"os"
)

// tailContextLookback bounds how far before a tail read's offset a parser
// looks for context the lines it reads depend on (the latest model line,
// the latest timestamp). The context is normally a few KiB back; a gap
// longer than this leaves the tail as it would have been, rather than
// costing a scan of the whole file on every watcher event.
const tailContextLookback = 8 << 20

// lastLineBefore returns the last complete line below offset, searching
// back at most lookback bytes, for which match is true, or nil. offset
// must be a line boundary, as every committed cursor is. Read errors
// return nil: callers then parse the tail as they would without context.
//
// Parsers keep per-file state (the current model, the last timestamp) in
// locals of one call, so a read that starts past the line that set it
// stored different values for the same record than a read from byte 0
// (ingest-invariants-2026-11-22 D5, D7). This recovers that state.
func lastLineBefore(path string, offset, lookback int64, match func(line []byte) bool) []byte {
	if offset <= 0 {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	from := max(offset-lookback, 0)
	window := make([]byte, offset-from)
	n, _ := f.ReadAt(window, from)
	window = window[:n]
	if from > 0 {
		// The window starts inside a line; drop that fragment.
		i := bytes.IndexByte(window, '\n')
		if i < 0 {
			return nil
		}
		window = window[i+1:]
	}
	for len(window) > 0 {
		end := len(window)
		if window[end-1] == '\n' {
			end--
		}
		start := bytes.LastIndexByte(window[:end], '\n') + 1
		line := window[start:end]
		window = window[:start]
		if len(line) > 0 && match(line) {
			return line
		}
	}
	return nil
}
