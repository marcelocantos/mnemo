// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package replay

import (
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/storetest"
)

// messages is tens of GB on a long-lived index, so the timeline query
// must reach it through the calls in the window and never scan it.
func TestTimelineQueryDoesNotScan(t *testing.T) {
	s := storetest.NewStore(t, t.TempDir())
	db, err := OpenReadOnly(s.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	at := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	q, args := timelineQuery(EvidenceScope{Since: &at, Until: &at})
	rs, err := db.Query("EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	var plan []string
	for rs.Next() {
		var id, parent, unused int
		var detail string
		if err := rs.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	all := strings.Join(plan, "\n")
	for _, step := range plan {
		for _, table := range []string{"m", "e", "tr", "re", "sm", "x"} {
			if step == "SCAN "+table || strings.HasPrefix(step, "SCAN "+table+" ") {
				t.Errorf("full scan: %q in\n%s", step, all)
			}
		}
	}
	for _, step := range plan {
		if strings.HasPrefix(step, "SEARCH x ") && !strings.Contains(step, "idx_messages_tool_use_id") {
			t.Errorf("calls are not paired through the tool_use_id index: %q", step)
		}
	}
	if !strings.Contains(all, "idx_entries_timestamp") {
		t.Errorf("the window is not read from the timestamp index:\n%s", all)
	}
}
