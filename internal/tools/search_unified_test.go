// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/store"
)

type expandedSearchBackend struct {
	store.Backend
	t *testing.T
}

func (f expandedSearchBackend) Search(string, int, string, string, int, int, bool) ([]store.SearchResult, error) {
	f.t.Fatal("expand left unified search for the legacy backend")
	return nil, nil
}

func (f expandedSearchBackend) UnifiedSearchOpts(_ string, opts store.UnifiedOpts, _ time.Time) (*store.UnifiedSearchResult, error) {
	if opts.Repo != "fixture" || len(opts.Kinds) != 2 {
		f.t.Fatalf("expand lost unified filters: %+v", opts)
	}
	return &store.UnifiedSearchResult{Ranking: "calibrated", Corpora: []string{"message", "doc"}, Hits: []store.UnifiedHit{
		{Kind: "message", ID: 7, Body: "message body", Ranking: "calibrated", Score: 0.9, Message: &store.SearchResult{MessageID: 7}},
		{Kind: "doc", ID: 8, Body: "document body", Ranking: "calibrated", Score: 0.8},
	}}, nil
}

func (f expandedSearchBackend) AttachSegmentExpand(hits []store.SearchResult, mode string) ([]store.SearchResult, error) {
	if len(hits) != 1 || hits[0].MessageID != 7 || mode != store.SegmentExpandFine {
		f.t.Fatalf("expand must receive only unified message hits: %+v, %q", hits, mode)
	}
	hits[0].Segment = &store.SegmentExpandHit{Label: "enclosing span", Summary: "span summary"}
	return hits, nil
}

func TestExpandedSearchKeepsUnifiedRankingAndCorpora(t *testing.T) {
	h := &callHandler{mem: expandedSearchBackend{t: t}}
	out, bad, err := h.searchWith(map[string]any{"query": "fixture", "repo": "fixture", "kinds": "message,doc", "expand": "segment"}, "", "", false)
	if err != nil || bad {
		t.Fatalf("expanded search: %s, %v", out, err)
	}
	for _, want := range []string{"[message]", "[doc]", "calibrated 0.90", "document body", "enclosing span", "span summary"} {
		if !strings.Contains(out, want) {
			t.Errorf("expanded unified output omits %q: %s", want, out)
		}
	}
}

// Tool-level tests for 🎯T144's unified search.
//
// The store tests prove the ranking and the corpora. These prove the
// TOOL exposes them: that `kinds` reaches the unified path, that the
// output names the corpus and the ranking method, and — most
// importantly — that omitting `kinds` leaves the pre-🎯T144 behaviour
// exactly as it was. mnemo_search is 55% of all agent calls; a
// regression there costs more than this feature adds.

// TestSearchToolDeclaresKinds pins that the parameter exists and that
// the description states what a caller needs to decide with: which
// corpora, how ranking works, and what it costs.
func TestSearchToolDeclaresKinds(t *testing.T) {
	var found bool
	for _, tool := range Definitions() {
		if tool.Name != "mnemo_search" {
			continue
		}
		found = true
		desc := tool.Description

		for _, want := range []string{
			"kinds",      // the scoping parameter
			"calibrated", // how hits are ranked
			"fusion",     // and how they are ranked when they cannot be
			"COST",       // the per-call cost, stated
		} {
			if !strings.Contains(desc, want) {
				t.Errorf("mnemo_search description does not mention %q — a caller "+
					"cannot choose corpora sensibly without it", want)
			}
		}
		// The removed per-corpus tools must be discoverable here, since
		// subsumption is the entire justification for having deleted them.
		for _, corpus := range []string{"doc", "target", "commit", "memory"} {
			if !strings.Contains(desc, corpus) {
				t.Errorf("description does not name the %q corpus; the tools removed "+
					"in 🎯T143 are meant to be reachable through this one", corpus)
			}
		}
		if _, ok := tool.InputSchema.Properties["kinds"]; !ok {
			t.Error("mnemo_search has no kinds parameter in its input schema")
		}
	}
	if !found {
		t.Fatal("mnemo_search is not registered")
	}
}

// TestSegmentsAndDecisionsAreSubsumed is the retirement oracle: those
// two tools are gone, and their corpora must be reachable through
// search instead. Removing a tool without its capability landing
// somewhere is deletion, not subsumption — and 🎯T144 exists precisely
// because 🎯T143 did the former.
func TestSegmentsAndDecisionsAreSubsumed(t *testing.T) {
	registered := map[string]bool{}
	for _, tool := range Definitions() {
		registered[tool.Name] = true
	}
	for _, gone := range []string{"mnemo_segments", "mnemo_decisions"} {
		if registered[gone] {
			t.Errorf("%s is still registered; 🎯T144 subsumes it into mnemo_search", gone)
		}
	}

	var desc string
	for _, tool := range Definitions() {
		if tool.Name == "mnemo_search" {
			desc = tool.Description
		}
	}
	for _, corpus := range []string{"segment", "decision"} {
		if !strings.Contains(desc, corpus) {
			t.Errorf("mnemo_search does not offer the %q corpus, so retiring its tool "+
				"lost the capability rather than moving it", corpus)
		}
	}
}

// TestSearchDefaultsToTheUnifiedSet is the criterion 🎯T144's
// acceptance actually asks for and that the first implementation did
// NOT meet: omitting `kinds` must search the default corpus set, not
// fall back to messages alone. The description and the optional schema
// are pinned here. The handler call is TestSearchHandlerOmitsKinds
// (🎯T262): reading the description stays green if the old message-only
// branch comes back.
func TestSearchDefaultsToTheUnifiedSet(t *testing.T) {
	var desc string
	for _, tool := range Definitions() {
		if tool.Name == "mnemo_search" {
			desc = tool.Description
		}
	}
	if !strings.Contains(desc, "Default kinds:") {
		t.Error("the description must state what the default set is, since callers " +
			"cannot see the registry")
	}
	// The kinds parameter must be optional — a required one would make
	// spanning opt-in again by another route.
	for _, tool := range Definitions() {
		if tool.Name != "mnemo_search" {
			continue
		}
		for _, req := range tool.InputSchema.Required {
			if req == "kinds" {
				t.Error("kinds is required; the unified set must be the default, not a request")
			}
		}
	}
}

// recordingSearch is a store.Backend whose only reached method is
// UnifiedSearchOpts. An empty hit list skips AttachSegmentExpand.
type recordingSearch struct {
	store.Backend
	called bool
	kinds  []string
}

func (r *recordingSearch) UnifiedSearchOpts(_ string, opts store.UnifiedOpts, _ time.Time) (*store.UnifiedSearchResult, error) {
	r.called = true
	r.kinds = append([]string(nil), opts.Kinds...)
	return &store.UnifiedSearchResult{}, nil
}

func TestSearchHandlerOmitsKinds(t *testing.T) {
	rec := &recordingSearch{}
	h := &callHandler{mem: rec}
	_, isErr, err := h.search(map[string]any{"query": "watcher"})
	if err != nil || isErr {
		t.Fatal(err)
	}
	// An empty kinds slice is also what a handler that never searched
	// leaves behind.
	if !rec.called {
		t.Fatal("omitted kinds never reached UnifiedSearchOpts")
	}
	if len(rec.kinds) != 0 {
		t.Fatalf("omitted kinds reached UnifiedSearchOpts as %v", rec.kinds)
	}
}
