// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import "testing"

// TestCursorTimestampKeepsUTCOffset: a Cursor <timestamp> carries its
// zone as "(UTC+10)"; dropping it parsed the local wall time as UTC, off
// by the offset (ingest-invariants-2026-11-22 D8).
func TestCursorTimestampKeepsUTCOffset(t *testing.T) {
	cases := map[string]string{
		"Wednesday, Apr 1, 2026, 8:00 PM (UTC+10)":      "2026-04-01T10:00:00Z",
		"Wednesday, Apr 1, 2026, 8:00 PM (UTC-5)":       "2026-04-02T01:00:00Z",
		"Wednesday, Apr 1, 2026, 8:00 PM (UTC+5:30)":    "2026-04-01T14:30:00Z",
		"Wednesday, Apr 1, 2026, 8:00 PM (UTC)":         "2026-04-01T20:00:00Z",
		"Wednesday, April 1, 2026, 8:00 PM (UTC+10:00)": "2026-04-01T10:00:00Z",
		"Wednesday, Apr 1, 2026, 8:00 PM":               "2026-04-01T20:00:00Z",
		"2026-04-01T20:00:00+10:00":                     "2026-04-01T10:00:00Z",
		// An unrecognised parenthetical keeps the old behaviour.
		"Wednesday, Apr 1, 2026, 8:00 PM (AEST)":   "2026-04-01T20:00:00Z",
		"Wednesday, Apr 1, 2026, 8:00 PM (UTC+99)": "2026-04-01T20:00:00Z",
	}
	for in, want := range cases {
		if got := cursorParseTimestamp(in); got != want {
			t.Errorf("cursorParseTimestamp(%q) = %q, want %q", in, got, want)
		}
	}
}
