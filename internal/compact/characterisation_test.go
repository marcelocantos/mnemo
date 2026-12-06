// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package compact

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/store"
)

// TestCharacteriseCompactionTick drives one watcher tick for each of the
// seven outcomes and records LastTickOutcome and the counter. failed and
// timeout are included: nothing else in this package asserts them as a
// result that happens. A deadline inside the tick is recorded as timeout,
// not failed.
func TestCharacteriseCompactionTick(t *testing.T) {
	type row struct {
		name    string
		outcome tickOutcome
		count   string
	}
	// The count key is the outcome string. failed stays 0 on the timeout
	// row because tick reclassifies a deadline.
	rows := []struct {
		name    string
		build   func() (*Watcher, store.CompactionCandidate)
		outcome tickOutcome
		failed  int64
		timeout int64
	}{
		{
			name: "compacted", outcome: outcomeCompacted,
			build: func() (*Watcher, store.CompactionCandidate) {
				fs := &fakeStore{session: "s", msgs: []store.SessionMessage{{ID: 1, Role: "user", Text: "hello"}}}
				w := NewWatcher(&fakeStoreSource{}, New(fs, &stubLLM{response: LLMResult{Text: `{"summary":"ok"}`, Model: "stub"}}, Config{}), WatcherConfig{TickTimeout: time.Second})
				return w, store.CompactionCandidate{SessionID: "s", ConnectionID: "c"}
			},
		},
		{
			name: "nothing_to_compact", outcome: outcomeNothingToCompact,
			build: func() (*Watcher, store.CompactionCandidate) {
				fs := &fakeStore{session: "s"}
				w := NewWatcher(&fakeStoreSource{}, New(fs, &stubLLM{}, Config{}), WatcherConfig{TickTimeout: time.Second})
				return w, store.CompactionCandidate{SessionID: "s", ConnectionID: "c"}
			},
		},
		{
			name: "budget_exceeded", outcome: outcomeBudgetExceeded,
			build: func() (*Watcher, store.CompactionCandidate) {
				fs := &fakeStore{
					session: "s", sessionIn: 100,
					compacts: []store.Compaction{{SessionID: "s", PromptTokens: 50}},
					msgs:     []store.SessionMessage{{ID: 1, Role: "user", Text: "hello"}},
				}
				w := NewWatcher(&fakeStoreSource{}, New(fs, &stubLLM{response: LLMResult{Text: `{"summary":"ok"}`}}, Config{}), WatcherConfig{TickTimeout: time.Second})
				return w, store.CompactionCandidate{SessionID: "s", ConnectionID: "c"}
			},
		},
		{
			name: "failed", outcome: outcomeFailed, failed: 1,
			build: func() (*Watcher, store.CompactionCandidate) {
				fs := &fakeStore{session: "s", msgs: []store.SessionMessage{{ID: 1, Role: "user", Text: "hello"}}}
				w := NewWatcher(&fakeStoreSource{}, New(fs, &stubLLM{err: errors.New("boom")}, Config{}), WatcherConfig{TickTimeout: time.Second})
				return w, store.CompactionCandidate{SessionID: "s", ConnectionID: "c"}
			},
		},
		{
			name: "timeout", outcome: outcomeTimeout, timeout: 1,
			build: func() (*Watcher, store.CompactionCandidate) {
				fs := &fakeStore{session: "s", msgs: []store.SessionMessage{{ID: 1, Role: "user", Text: "hello"}}}
				w := NewWatcher(&fakeStoreSource{}, New(fs, blockLLM{}, Config{}), WatcherConfig{TickTimeout: 50 * time.Millisecond})
				return w, store.CompactionCandidate{SessionID: "s", ConnectionID: "c"}
			},
		},
		{
			name: "rate_limited", outcome: outcomeRateLimited,
			build: func() (*Watcher, store.CompactionCandidate) {
				fs := &fakeStore{session: "s", msgs: []store.SessionMessage{{ID: 1, Role: "user", Text: "hello"}}}
				w := NewWatcher(&fakeStoreSource{}, New(fs, &stubLLM{response: LLMResult{Text: "You've hit your session limit · resets 10:10pm"}}, Config{}), WatcherConfig{TickTimeout: time.Second})
				return w, store.CompactionCandidate{SessionID: "s", ConnectionID: "c"}
			},
		},
		{
			name: "deferred", outcome: outcomeDeferred,
			build: func() (*Watcher, store.CompactionCandidate) {
				fs := &fakeStore{session: "s", msgs: []store.SessionMessage{{ID: 1, Role: "user", Text: "hello"}}}
				w := NewWatcher(&fakeStoreSource{}, New(fs, &stubLLM{response: LLMResult{Text: "Understood — waiting for your direction."}}, Config{}), WatcherConfig{TickTimeout: time.Second})
				return w, store.CompactionCandidate{SessionID: "s", ConnectionID: "c"}
			},
		},
	}
	if len(rows) != 7 {
		t.Fatalf("tick rows = %d, want 7", len(rows))
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			w, cand := r.build()
			got := w.tick(context.Background(), cand)
			if got != r.outcome {
				t.Fatalf("cell %s: tick returned %s, want %s", r.name, got, r.outcome)
			}
			hs := w.Health()
			if hs.LastTickOutcome != string(r.outcome) {
				t.Fatalf("cell %s: LastTickOutcome=%q, want %q", r.name, hs.LastTickOutcome, r.outcome)
			}
			if hs.Counts[string(r.outcome)] != 1 {
				t.Fatalf("cell %s: count=%d, want 1", r.name, hs.Counts[string(r.outcome)])
			}
			if hs.Counts[string(outcomeFailed)] != r.failed {
				t.Fatalf("cell %s: failed count=%d, want %d", r.name, hs.Counts[string(outcomeFailed)], r.failed)
			}
			if r.outcome == outcomeTimeout && hs.Counts[string(outcomeTimeout)] != 1 {
				t.Fatalf("cell timeout: count=%d, want 1", hs.Counts[string(outcomeTimeout)])
			}
			if hs.InFlightSession != "" {
				t.Fatalf("cell %s: in flight %q, want empty", r.name, hs.InFlightSession)
			}
			_ = r.timeout
		})
	}
}

// blockLLM waits out the tick deadline so tick reclassifies the failure.
type blockLLM struct{}

func (blockLLM) Call(ctx context.Context, sys, user string) (LLMResult, error) {
	<-ctx.Done()
	return LLMResult{}, ctx.Err()
}

// TestCompactionOutcomeCoverageStaysFiveOfSeven locks the pre-ratchet
// suite: five of the seven outcomes already have a positive test.
// This file is excluded from that count. failed and timeout are driven
// above, and they stay absent from the older tests until a later commit
// changes this literal and docs/lenses/state-machines.md together.
func TestCompactionOutcomeCoverageStaysFiveOfSeven(t *testing.T) {
	consts := tickOutcomeConstants(t)
	if len(consts) != 7 {
		t.Fatalf("tickOutcome constants = %d (%v), want 7", len(consts), consts)
	}
	positive := positiveTickOutcomes(t)
	want := map[string]bool{
		"compacted": true, "nothing_to_compact": true, "budget_exceeded": true,
		"deferred": true, "rate_limited": true,
	}
	if len(positive) != 5 {
		t.Fatalf("compaction outcomes with a positive test = %d (%v), want 5 of 7", len(positive), positive)
	}
	for name := range want {
		if !positive[name] {
			t.Errorf("missing positive test for %s", name)
		}
	}
	if positive["failed"] || positive["timeout"] {
		t.Fatalf("pre-ratchet suite positively tests %v; failed and timeout must stay out of that count", positive)
	}
}

func tickOutcomeConstants(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "watcher.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			typ, _ := vs.Type.(*ast.Ident)
			if typ == nil || typ.Name != "tickOutcome" {
				continue
			}
			for i, name := range vs.Names {
				lit, ok := vs.Values[i].(*ast.BasicLit)
				if !ok {
					t.Fatalf("%s is not a literal", name.Name)
				}
				got = append(got, lit.Value)
			}
		}
	}
	return got
}

func positiveTickOutcomes(t *testing.T) map[string]bool {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	positive := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, "_test.go") || name == "characterisation_test.go" {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, name, src, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			start := fset.Position(fn.Body.Pos()).Offset
			end := fset.Position(fn.Body.End()).Offset
			body := string(src[start:end])
			if strings.Contains(body, "outcomeCompacted") {
				positive["compacted"] = true
			}
			if strings.Contains(body, "outcomeNothingToCompact") {
				positive["nothing_to_compact"] = true
			}
			if strings.Contains(body, "outcomeBudgetExceeded") {
				positive["budget_exceeded"] = true
			}
			if strings.Contains(body, `Counts["deferred"]`) && strings.Contains(body, ">= 1") {
				positive["deferred"] = true
			}
			if strings.Contains(body, "inGlobalCooldown") && strings.Contains(body, "rateLimitLLM") {
				positive["rate_limited"] = true
			}
			if strings.Contains(body, "outcomeFailed") || strings.Contains(body, `Counts["failed"] >=`) {
				positive["failed"] = true
			}
			if strings.Contains(body, "outcomeTimeout") || strings.Contains(body, `Counts["timeout"]`) {
				positive["timeout"] = true
			}
		}
	}
	return positive
}
