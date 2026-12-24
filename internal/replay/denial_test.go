// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"database/sql"
	"testing"
)

func TestDeniedProviderWritesWithoutErrorFlag(t *testing.T) {
	for _, tc := range []struct{ source, tool, input string }{
		{"cursor", "Write", `{"file_path":"/file","content":"requested"}`},
		{"grok", "write", `{"path":"/file","content":"requested"}`},
		{"omp", "edit", `{"path":"/file","stream_content":"requested"}`},
	} {
		r := evidenceRow{source: tc.source, tool: tc.tool, filePath: "/file", requests: 1, results: 1, input: sql.NullString{String: tc.input, Valid: true}, resText: sql.NullString{String: "Error: Permission denied", Valid: true}, isErr: sql.NullInt64{Valid: true}}
		got := Rebuild("/file", fileToolEvidence(evAt(1, Evidence{}), r))
		if got.Verdict != VerdictPartial && got.Verdict != VerdictNone {
			t.Errorf("%s: %s", tc.source, got.Verdict)
		}
	}
}
