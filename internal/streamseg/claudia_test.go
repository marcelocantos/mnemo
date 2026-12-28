// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package streamseg

import (
	"context"
	"errors"
	"testing"

	"github.com/marcelocantos/claudia"
	"github.com/marcelocantos/mnemo/internal/backgroundcmd"
)

func TestRunnerDefersDripWhenLoginKeychainUnavailable(t *testing.T) {
	for _, provider := range []string{"claude", "grok"} {
		t.Run(provider, func(t *testing.T) {
			summ := NewClaudiaSummariser(ClaudiaSummariserOpts{Provider: provider, WorkDir: t.TempDir()}).(*claudiaSummariser)
			summ.keychainCheck = func() error { return backgroundcmd.ErrKeychainUnavailable }
			r := &Runner{SessionID: "s", Store: newMemStore(10), Summ: summ, DripSize: 5}
			n, err := r.Step(context.Background())
			if n != 0 || !errors.Is(err, backgroundcmd.ErrKeychainUnavailable) || r.auto.LastTailID() != 0 {
				t.Fatalf("expected to defer the drip before spawn or cursor advance: n=%d, tail=%d, err=%v", n, r.auto.LastTailID(), err)
			}
			r.Summ = &scriptedSummariser{}
			n, err = r.Step(context.Background())
			if n != 5 || err != nil || r.auto.LastTailID() != 5 {
				t.Fatalf("expected to process the same drip after recovery: n=%d, tail=%d, err=%v", n, r.auto.LastTailID(), err)
			}
		})
	}
}

func TestSummariserGrokFromOpts(t *testing.T) {
	cfg := NewClaudiaSummariser(ClaudiaSummariserOpts{
		WorkDir: "/tmp/x", Provider: "grok",
	}).(*claudiaSummariser).taskConfig()
	if cfg.Provider != claudia.ProviderGrok {
		t.Fatalf("provider=%q", cfg.Provider)
	}
	if len(cfg.DisallowTools) != 0 {
		t.Fatalf("Grok DisallowTools=%v", cfg.DisallowTools)
	}
}

func TestSummariserClaudeStripsTools(t *testing.T) {
	cfg := NewClaudiaSummariser(ClaudiaSummariserOpts{
		WorkDir: "/tmp/x", Provider: "claude",
	}).(*claudiaSummariser).taskConfig()
	if cfg.Provider != claudia.ProviderClaude {
		t.Fatalf("provider=%q", cfg.Provider)
	}
	if len(cfg.DisallowTools) == 0 {
		t.Fatal("Claude path must DisallowTools")
	}
}

func TestSpendCeilingStopsRatherThanRetries(t *testing.T) {
	c := &claudiaSummariser{workDir: "/tmp/x", ceiling: 1000}
	c.inTokens, c.outTok = 900, 200
	_, err := c.Ask(context.Background(), "another drip")
	if !errors.Is(err, ErrSpendCeiling) {
		t.Fatalf("expected ErrSpendCeiling, got %v", err)
	}
}

func TestSpendCeilingIsOnByDefault(t *testing.T) {
	c, ok := NewClaudiaSummariser(ClaudiaSummariserOpts{WorkDir: "/tmp/x"}).(*claudiaSummariser)
	if !ok {
		t.Fatal("unexpected type")
	}
	if c.ceiling <= 0 {
		t.Error("no default spend ceiling")
	}
}
