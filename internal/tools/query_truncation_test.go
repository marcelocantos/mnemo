// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/mnemo/internal/store"
)

func TestQueryResultMarksTruncation(t *testing.T) {
	s, err := store.New(filepath.Join(t.TempDir(), "db.sqlite"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h := &callHandler{mem: s}

	over, isErr, err := h.query(map[string]any{"query": `WITH RECURSIVE numbers(n) AS (
		VALUES (1) UNION ALL SELECT n + 1 FROM numbers WHERE n < 150
	) SELECT n FROM numbers ORDER BY n`})
	if err != nil || isErr {
		t.Fatalf("over-cap query: isErr=%v err=%v body=%s", isErr, err, over)
	}
	if !strings.Contains(over, "[truncated]") {
		t.Fatalf("over-cap query looked complete:\n%s", over)
	}
	if strings.Count(over, "\n") < 100 {
		t.Fatalf("over-cap query dropped the capped rows:\n%s", over)
	}

	under, isErr, err := h.query(map[string]any{"query": `WITH RECURSIVE numbers(n) AS (
		VALUES (1) UNION ALL SELECT n + 1 FROM numbers WHERE n < 3
	) SELECT n FROM numbers ORDER BY n`})
	if err != nil || isErr {
		t.Fatalf("under-cap query: isErr=%v err=%v body=%s", isErr, err, under)
	}
	if strings.Contains(under, "[truncated]") {
		t.Fatalf("under-cap query carried a truncation marker:\n%s", under)
	}
}

func TestQueryDescriptionSaysHowToPage(t *testing.T) {
	var desc string
	for _, tool := range Definitions() {
		if tool.Name == "mnemo_query" {
			desc = tool.Description
		}
	}
	if desc == "" {
		t.Fatal("mnemo_query is not registered")
	}
	if !strings.Contains(desc, "100") || !strings.Contains(desc, "OFFSET") || !strings.Contains(desc, "[truncated]") {
		t.Fatalf("mnemo_query description should document the cap and how to page, got:\n%s", desc)
	}
}
