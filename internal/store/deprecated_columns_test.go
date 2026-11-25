// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"strings"
	"testing"
)

func TestDeprecatedRegistryCoversTheShippedSchema(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	s.AwaitStartup()
	registered := map[string]deprecatedColumn{}
	for _, column := range deprecatedColumns {
		name := column.table + "." + column.column
		if _, duplicate := registered[name]; duplicate {
			t.Errorf("duplicate deprecated column %s", name)
		}
		registered[name] = column
		if column.replacement == "" {
			t.Errorf("%s has no replacement", name)
		}
		if got := bareColumnReads("SELECT " + column.column + " FROM " + column.table); len(got) == 0 {
			t.Errorf("registry entry %s did not extend the read ratchet", name)
		}
		if column.compression != nil {
			if _, err := familyOf(name); err != nil {
				t.Errorf("%s has no GC route: %v", name, err)
			}
		} else if !strings.Contains(entriesMaterialiseSet, column.column+"_m = COALESCE(") {
			t.Errorf("%s would not be preserved before raw GC", name)
		}
	}
	// The denominator comes from the shipped schema, including new compressed
	// columns and generated entries fields, rather than this registry's list.
	rows, err := s.readDB.Query(`SELECT s.name, c.name
		FROM sqlite_schema s JOIN pragma_table_xinfo(s.name) c ON 1 = 1
		WHERE s.type = 'table' AND c.name GLOB '*_z'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var table, packed string
		if err := rows.Scan(&table, &packed); err != nil {
			t.Fatal(err)
		}
		name := table + "." + strings.TrimSuffix(packed, "_z")
		if _, ok := registered[name]; !ok {
			t.Errorf("compressed column %s has no registry/GC contract", name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	generated, err := s.readDB.Query(`SELECT name FROM pragma_table_xinfo('entries') WHERE hidden IN (2, 3)`)
	if err != nil {
		t.Fatal(err)
	}
	defer generated.Close()
	for generated.Next() {
		var name string
		if err := generated.Scan(&name); err != nil {
			t.Fatal(err)
		}
		if _, ok := registered["entries."+name]; !ok {
			t.Errorf("generated entries.%s has no materialised replacement", name)
		}
	}
	if err := generated.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestToolOutputGCUsesTheRegistry(t *testing.T) {
	s := newTestStore(t, t.TempDir())
	s.AwaitStartup()
	result, err := s.writeDB.Exec(`INSERT INTO messages (session_id, project, role, type, text, timestamp)
		VALUES ('registry', 'fixture', 'assistant', 'text', '', '2026-11-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("registry tool output content ", 100)
	if _, err := s.writeDB.Exec(`INSERT INTO tool_outputs (message_id, session_id, project, source, text, plain_len)
		VALUES (?, 'registry', 'fixture', 'fixture', ?, ?)`, id, text, len(text)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompressBackfill(t.Context(), "tool_outputs.text"); err != nil {
		t.Fatal(err)
	}
	var decoded string
	var packed int
	if err := s.readDB.QueryRow(`SELECT mnemo_text(text, text_z), length(text_z) FROM tool_outputs WHERE message_id = ?`, id).Scan(&decoded, &packed); err != nil {
		t.Fatal(err)
	}
	if decoded != text || packed == 0 {
		t.Fatalf("registry GC did not preserve content: packed=%d same=%v", packed, decoded == text)
	}
}
