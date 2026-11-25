// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package store

import "strings"

// deprecatedColumns is the shared read/GC contract. Compression roots
// are cleared only by their verified packer; generated entries columns
// become NULL when that same packer clears entries.raw, after preserving
// their materialised twins. No columns are dropped.
//
// The read ratchet inspects SQL string literals in Go source, using the
// existing SQL-shape heuristics and storage-test exemptions. It cannot
// decide dynamically assembled SQL or user queries through mnemo_query.
// Adding a column here extends the ratchet and the packer's mapping.
type deprecatedColumn struct {
	table, column, replacement string
	compression                *familySpec
}

var deprecatedColumns = func() []deprecatedColumn {
	var columns []deprecatedColumn
	for _, root := range []struct{ table, column, decoder, sentinel string }{
		{"messages", "text", textSQLFunc, "''"},
		{"docs", "content", textSQLFunc, "''"},
		{"entries", "raw", rawSQLFunc, "NULL"},
		{"tool_outputs", "text", textSQLFunc, "''"},
	} {
		fs := &familySpec{table: root.table, plainCol: root.column, zCol: root.column + "_z",
			readExpr: root.column, sentinel: root.sentinel, decodeFn: root.decoder,
			zLenIdx:     "idx_" + root.table + "_" + root.column + "_z_len",
			plainLenIdx: "idx_" + root.table + "_" + root.column + "_plain_len"}
		if root.table == "entries" {
			fs.readExpr = "json(raw)"
		}
		columns = append(columns, deprecatedColumn{root.table, root.column,
			root.decoder + "(" + root.column + ", " + fs.zCol + ")", fs})
	}
	for _, column := range strings.Fields(`uuid model stop_reason input_tokens output_tokens
		cache_read_tokens cache_creation_tokens agent_id version slug is_sidechain
		data_type data_command data_hook_event top_tool_use_id parent_tool_use_id`) {
		columns = append(columns, deprecatedColumn{"entries", column, "entries." + column + "_m", nil})
	}
	return columns
}()

func deprecatedEntryColumns() []string {
	var names []string
	for _, column := range deprecatedColumns {
		if column.table == "entries" {
			names = append(names, column.column)
		}
	}
	return names
}
