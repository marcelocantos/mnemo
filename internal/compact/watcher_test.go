// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package compact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/marcelocantos/mnemo/internal/store"
	"github.com/marcelocantos/mnemo/internal/storetest"
)

// fakeStoreSource implements storeSource for tests. Candidate lists
// are explicit; the token-volume predicate and the compactor-internal
// recursion guard live in store.SelectCompactionCandidates and are
// tested there, so the fake just returns whatever candidates the test
// planted. SessionCWD returns "" — these tests don't exercise the
// target-graph loading path.
type fakeStoreSource struct {
	mu          sync.Mutex
	candidates  []store.CompactionCandidate
	recorded    map[string]int // RecordCompactionFailure calls per session (🎯T77)
	cleared     map[string]int // ClearCompactionFailure calls per session (🎯T77)
	watermark   int64          // backing value for CompactionScanWatermark (🎯T91)
	fixedMark   bool           // when set, CompactionScanWatermark returns watermark verbatim (🎯T91)
	selectCalls int            // SelectCompactionCandidatesSince invocations (🎯T91 idle-gate assertion)
	sinceArgs   []int64        // sinceEntryID of each invocation; -1 = full scan (🎯T120)
}

func (f *fakeStoreSource) SelectCompactionCandidatesSince(
	sinceEntryID int64,
	budgetTokens int64,
	maxBudgetRatio float64,
	quarantineThreshold int,
	quarantineSince time.Time,
	limit int,
) ([]store.CompactionCandidate, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.selectCalls++
	f.sinceArgs = append(f.sinceArgs, sinceEntryID)
	out := make([]store.CompactionCandidate, len(f.candidates))
	copy(out, f.candidates)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, len(f.candidates), nil
}

func (f *fakeStoreSource) SessionCWD(sessionID string) string { return "" }

func (f *fakeStoreSource) RecordCompactionFailure(sessionID, errMsg string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recorded == nil {
		f.recorded = map[string]int{}
	}
	f.recorded[sessionID]++
	return nil
}

func (f *fakeStoreSource) ClearCompactionFailure(sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cleared == nil {
		f.cleared = map[string]int{}
	}
	f.cleared[sessionID]++
	return nil
}

func (f *fakeStoreSource) QuarantinedCount(threshold int, since time.Time) int { return 0 }

// CompactionScanWatermark returns a monotonically increasing value by
// default so the 🎯T91 idle gate never short-circuits a scan in the
// existing tests — each scan must run for the candidate/quarantine
// assertions to hold. setFixedWatermark switches it to a stable value so
// the idle-gate tests can exercise the skip path.
func (f *fakeStoreSource) CompactionScanWatermark() (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.fixedMark {
		f.watermark++
	}
	return f.watermark, nil
}

// setFixedWatermark pins CompactionScanWatermark to v (no auto-increment),
// simulating "no new entries ingested between scans" for the idle gate.
func (f *fakeStoreSource) setFixedWatermark(v int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fixedMark = true
	f.watermark = v
}

// selectCallCount returns how many times SelectCompactionCandidatesSince ran.
func (f *fakeStoreSource) selectCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.selectCalls
}

// fullScanCount returns how many of those calls were full scans — the
// expensive every-session query the 🎯T120 gate exists to avoid.
func (f *fakeStoreSource) fullScanCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, since := range f.sinceArgs {
		if since < 0 {
			n++
		}
	}
	return n
}

func (f *fakeStoreSource) recordCount(sessionID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.recorded[sessionID]
}

func (f *fakeStoreSource) clearCount(sessionID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cleared[sessionID]
}

func (f *fakeStoreSource) setCandidates(cs ...store.CompactionCandidate) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.candidates = append(f.candidates[:0], cs...)
}

// countingStore satisfies the compactor's storeBackend with enough
// behaviour to exercise a tick. ReadSession yields one user message;
// LatestCompaction returns nil so every Compact call covers new
// ground.
type countingStore struct {
	fakeStore
}

func newCountingStore() *countingStore {
	return &countingStore{fakeStore: fakeStore{session: "any"}}
}

func (c *countingStore) ReadSessionAfter(sessionID string, afterID int64, limit int) ([]store.SessionMessage, error) {
	// Always yield one fresh message past the cursor so every tick
	// produces a compaction (the watcher tests assert on compaction
	// counts, not on convergence).
	return []store.SessionMessage{{ID: int(afterID) + 1, Role: "user", Text: "hello"}}, nil
}

func (c *countingStore) LatestCompaction(sessionID string) (*store.Compaction, error) {
	return nil, nil
}

// stubNopLLM returns a valid empty payload without hitting the LLM.
// Records the (connection_id) tag of every compaction it ends up
// producing — tests assert on these to verify attribution.
type stubNopLLM struct {
	calls atomic.Int64
}

func (s *stubNopLLM) Call(ctx context.Context, sys, user string) (LLMResult, error) {
	s.calls.Add(1)
	return LLMResult{
		Text:  `{"targets":[],"decisions":[],"files":[],"open_threads":[],"summary":"nop"}`,
		Model: "stub",
	}, nil
}

// captureSlog installs a text-handler logger that writes into a
// buffer for the duration of the test, returning the buffer and a
// restore function. All levels are enabled so DEBUG lines land.
func captureSlog() (*bytes.Buffer, func()) {
	var buf bytes.Buffer
	h := slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})
	old := slog.Default()
	slog.SetDefault(slog.New(h))
	return &buf, func() { slog.SetDefault(old) }
}

// runUntil starts the watcher, polls `until` until it returns true
// (or a hard deadline elapses), and then stops it cleanly. Use this
// to wait for a specific observable effect — LLM calls, compactions
// written, log lines — rather than racing on "scan started".
func runUntil(t *testing.T, w *Watcher, until func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if until() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
}

// TestWatcherScansAndCompactsSession verifies the activity-driven
// watcher selects sessions from the store and drives a compaction
// for each, with no daemon_connections involvement.
func TestWatcherScansAndCompactsSession(t *testing.T) {
	src := &fakeStoreSource{}
	src.setCandidates(
		store.CompactionCandidate{SessionID: "sess-A"},
		store.CompactionCandidate{SessionID: "sess-B"},
	)

	llm := &stubNopLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval: 10 * time.Millisecond,
	})

	runUntil(t, w, func() bool { return llm.calls.Load() >= 2 })

	if got := llm.calls.Load(); got < 2 {
		t.Fatalf("expected at least 2 LLM calls (one per candidate), got %d", got)
	}
	if got := w.LastScanCount(); got != 2 {
		t.Fatalf("expected LastScanCount=2, got %d", got)
	}
}

// TestWatcherIdleGateSkipsUnchangedScan verifies the 🎯T91 idle gate:
// once a scan establishes a baseline with nothing owed, subsequent scans
// are skipped while the entries watermark is unchanged, and resume the
// moment the watermark advances (new ingest). This is what stops the
// every-interval re-sum of the entries table from burning CPU at idle.
func TestWatcherIdleGateSkipsUnchangedScan(t *testing.T) {
	src := &fakeStoreSource{}
	src.setFixedWatermark(100) // stable: no new entries between scans
	// No candidates → backlog 0, and QuarantinedCount returns 0.

	llm := &stubNopLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{ScanInterval: time.Hour})

	ctx := context.Background()
	w.scan(ctx) // baseline: watermark 0→100 changed → runs, records backlog 0
	w.scan(ctx) // gated: watermark unchanged, backlog 0, quarantine 0
	w.scan(ctx) // gated
	if got := src.selectCallCount(); got != 1 {
		t.Fatalf("idle gate: expected 1 candidate scan, got %d", got)
	}

	src.setFixedWatermark(101) // new ingest → watermark advances
	w.scan(ctx)                // must run again
	if got := src.selectCallCount(); got != 2 {
		t.Fatalf("after watermark bump: expected 2 candidate scans, got %d", got)
	}
}

// TestWatcherIncrementalScanUnderContinuousIngest is the 🎯T120 case the
// 🎯T91 equality gate could not cover: the entries watermark advances on
// every scan (some session, somewhere, is being appended to), so the gate
// never fires and the full every-session query ran once a minute forever
// for candidates=0. With an established baseline and nothing owed or
// quarantined, only the *first* scan may be a full scan; every later one
// is bounded by the previous scan's watermark.
func TestWatcherIncrementalScanUnderContinuousIngest(t *testing.T) {
	src := &fakeStoreSource{} // default: watermark increments per read
	llm := &stubNopLLM{}
	compactor := New(newCountingStore(), llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{ScanInterval: time.Hour})

	ctx := context.Background()
	for i := 0; i < 5; i++ {
		w.scan(ctx)
	}

	if got := src.selectCallCount(); got != 5 {
		t.Fatalf("continuous ingest must keep scanning, got %d scans", got)
	}
	if got := src.fullScanCount(); got != 1 {
		t.Errorf("only the baseline scan may be full, got %d full scans", got)
	}
	// Each incremental window starts where the previous scan's watermark
	// stopped, so no ingest can slip between two scans.
	src.mu.Lock()
	defer src.mu.Unlock()
	want := []int64{-1, 1, 2, 3, 4}
	for i, since := range src.sinceArgs {
		if since != want[i] {
			t.Errorf("scan %d: sinceEntryID = %d, want %d (args %v)", i, since, want[i], src.sinceArgs)
		}
	}
}

// TestWatcherIdleGateRunsWhenBacklog verifies the gate never strands a
// backlog: while sessions remain owed, scans keep firing even when the
// watermark is unchanged, so the per-scan cap can drain them over
// successive ticks (🎯T91).
func TestWatcherIdleGateRunsWhenBacklog(t *testing.T) {
	src := &fakeStoreSource{}
	src.setFixedWatermark(100)
	src.setCandidates(store.CompactionCandidate{SessionID: "s1"}) // backlog stays > 0

	llm := &stubNopLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{ScanInterval: time.Hour})

	ctx := context.Background()
	w.scan(ctx)
	w.scan(ctx)
	w.scan(ctx)
	if got := src.selectCallCount(); got != 3 {
		t.Fatalf("backlog present: expected every scan to run (3), got %d", got)
	}
}

// asstUsage is an assistant transcript entry carrying the per-turn token
// usage the addenda metric reads (output + cache-creation).
func asstUsage(text, ts string, outTokens, cacheCreation, inputTokens int) map[string]any {
	return map[string]any{
		"type":      "assistant",
		"timestamp": ts,
		"message": map[string]any{
			"role":    "assistant",
			"content": text,
			"usage": map[string]any{
				"input_tokens":                inputTokens,
				"output_tokens":               outTokens,
				"cache_creation_input_tokens": cacheCreation,
			},
		},
	}
}

// appendJSONL grows an existing fixture transcript, as a live session
// does between ingest passes.
func appendJSONL(t *testing.T, dir, project, sessionID string, entries []map[string]any) {
	t.Helper()
	f, err := os.OpenFile(
		filepath.Join(dir, project, sessionID+".jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			t.Fatal(err)
		}
	}
}

// TestWatcherIncrementalScanCatchesThresholdCrossing is the correctness
// half of 🎯T120, driven against a real store rather than the fake: a
// session that crosses the addenda-token budget between two scans must be
// selected by the very next scan, even though that scan is the cheap
// incremental one. A second session stays quiet throughout and must never
// be selected — that is the work the incremental window skips.
func TestWatcherIncrementalScanCatchesThresholdCrossing(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }

	storetest.WriteJSONL(t, dir, "p", "sess-quiet", []map[string]any{
		storetest.Msg("user", "a question with enough text here", ts(-9*time.Minute)),
		asstUsage("small reply", ts(-8*time.Minute), 100, 0, 300),
	})
	storetest.WriteJSONL(t, dir, "p", "sess-grow", []map[string]any{
		storetest.Msg("user", "another question with enough text", ts(-7*time.Minute)),
		asstUsage("small reply", ts(-6*time.Minute), 100, 0, 300),
	})
	src := storetest.NewStore(t, dir)
	if err := src.IngestAll(); err != nil {
		t.Fatalf("IngestAll: %v", err)
	}

	cs := newCountingStore()
	compactor := New(cs, &stubNopLLM{}, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval:        time.Hour,
		AddendaBudgetTokens: 500,
	})

	ctx := context.Background()
	w.scan(ctx) // baseline: both sessions below the budget
	if got := w.LastScanCount(); got != 0 {
		t.Fatalf("baseline scan: expected no candidates, got %d", got)
	}

	// sess-grow crosses the budget; sess-quiet is untouched.
	appendJSONL(t, dir, "p", "sess-grow", []map[string]any{
		storetest.Msg("user", "a follow-up question with text", ts(-2*time.Minute)),
		asstUsage("a much longer reply", ts(-1*time.Minute), 600, 0, 900),
	})
	if err := src.IngestAll(); err != nil {
		t.Fatalf("IngestAll (append): %v", err)
	}

	w.scan(ctx)
	if got := w.LastScanCount(); got != 1 {
		t.Fatalf("expected the crossing session on the next scan, got %d candidates", got)
	}
	if len(cs.compacts) != 1 || cs.compacts[0].SessionID != "sess-grow" {
		t.Fatalf("expected sess-grow to be compacted, got %+v", cs.compacts)
	}
}

// TestWatcherPerScanCap verifies 🎯T68.1's throughput bound: a single
// scan performs at most MaxCompactionsPerScan real compactions even
// when more sessions are owed, and the backlog is surfaced via
// Health(). The remainder is left for subsequent scans (here the scan
// interval is long enough that only the first scan fires during the
// test), so a large historical backlog never floods the LLM in one
// pass.
func TestWatcherPerScanCap(t *testing.T) {
	src := &fakeStoreSource{}
	src.setCandidates(
		store.CompactionCandidate{SessionID: "s1"},
		store.CompactionCandidate{SessionID: "s2"},
		store.CompactionCandidate{SessionID: "s3"},
		store.CompactionCandidate{SessionID: "s4"},
		store.CompactionCandidate{SessionID: "s5"},
	)

	llm := &stubNopLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	// Long scan interval: only the immediate first scan runs in-test.
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval:          10 * time.Second,
		MaxCompactionsPerScan: 2,
	})

	runUntil(t, w, func() bool { return llm.calls.Load() >= 2 })

	if got := llm.calls.Load(); got != 2 {
		t.Fatalf("expected exactly 2 compactions (per-scan cap), got %d", got)
	}
	hs := w.Health()
	if hs.Backlog != 5 {
		t.Errorf("expected Backlog=5 (all owed sessions), got %d", hs.Backlog)
	}
	if hs.MaxCompactionsPerScan != 2 {
		t.Errorf("expected MaxCompactionsPerScan=2 in health, got %d", hs.MaxCompactionsPerScan)
	}
}

// TestWatcherUnboundSessionCompacts verifies that a candidate with
// no ConnectionID still produces a compaction — the core 🎯T59 fix.
// The compaction row stores NULL/empty for connection_id while the
// summariser output lands normally.
func TestWatcherUnboundSessionCompacts(t *testing.T) {
	src := &fakeStoreSource{}
	src.setCandidates(store.CompactionCandidate{
		SessionID: "sess-unbound", ConnectionID: "",
	})

	llm := &stubNopLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval: 10 * time.Millisecond,
	})

	runUntil(t, w, func() bool { return llm.calls.Load() >= 1 })

	if llm.calls.Load() == 0 {
		t.Fatal("expected LLM call for unbound session, got 0")
	}
	if len(cs.compacts) == 0 {
		t.Fatal("expected a compaction to be written, got none")
	}
	if cs.compacts[0].ConnectionID != "" {
		t.Errorf("expected empty ConnectionID on unbound compaction, got %q", cs.compacts[0].ConnectionID)
	}
}

// TestWatcherBoundSessionTagsConnection verifies that when a
// candidate carries a non-empty ConnectionID, the resulting
// compaction is tagged with it (best-effort attribution).
func TestWatcherBoundSessionTagsConnection(t *testing.T) {
	src := &fakeStoreSource{}
	src.setCandidates(store.CompactionCandidate{
		SessionID: "sess-bound", ConnectionID: "conn-xyz",
	})

	llm := &stubNopLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval: 10 * time.Millisecond,
	})

	runUntil(t, w, func() bool { return llm.calls.Load() >= 1 })

	if len(cs.compacts) == 0 {
		t.Fatal("expected a compaction, got none")
	}
	if cs.compacts[0].ConnectionID != "conn-xyz" {
		t.Errorf("expected ConnectionID=conn-xyz, got %q", cs.compacts[0].ConnectionID)
	}
}

// TestTickLogCompacted verifies a successful compaction emits an
// INFO line with outcome=compacted and the resolved IDs.
func TestTickLogCompacted(t *testing.T) {
	buf, restore := captureSlog()
	defer restore()

	src := &fakeStoreSource{}
	src.setCandidates(store.CompactionCandidate{
		SessionID: "sess-ok", ConnectionID: "conn-1",
	})

	llm := &stubNopLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval: 10 * time.Millisecond,
	})

	runUntil(t, w, func() bool { return strings.Contains(buf.String(), string(outcomeCompacted)) })

	got := buf.String()
	if !strings.Contains(got, string(outcomeCompacted)) {
		t.Errorf("expected outcome=%s in log, got: %s", outcomeCompacted, got)
	}
	if !strings.Contains(got, "compaction_id=") {
		t.Errorf("expected compaction_id field in log, got: %s", got)
	}
	if !strings.Contains(got, "level=INFO") {
		t.Errorf("compacted should be INFO, got: %s", got)
	}
}

// TestTickLogBudgetExceededIsDebug verifies 🎯T67's log-level
// demotion: budget_exceeded ticks log at DEBUG, not INFO, so the
// default daemon log no longer accumulates thousands of
// budget_exceeded INFO lines per day.
func TestTickLogBudgetExceededIsDebug(t *testing.T) {
	buf, restore := captureSlog()
	defer restore()

	// fakeStore configured so checkBudget returns ErrBudgetExceeded
	// on the very first call (compTokens=100, sessTokens=100, ratio
	// 1.0 >> 0.10).
	// Seed: session tokens 100 in / 0 out, plus a prior compaction
	// of 80 + 20 = 100 tokens. The ratio (100/100 = 1.0) exceeds
	// the default 0.10 budget, so the next Compact call returns
	// ErrBudgetExceeded.
	fs := &fakeStore{
		session:   "sess-broke",
		msgs:      []store.SessionMessage{{ID: 1, Role: "user", Text: "hi"}},
		sessionIn: 100,
	}
	if _, err := fs.PutCompaction(store.Compaction{
		SessionID:    "sess-broke",
		PromptTokens: 80,
		OutputTokens: 20,
	}); err != nil {
		t.Fatal(err)
	}
	src := &fakeStoreSource{}
	src.setCandidates(store.CompactionCandidate{
		SessionID: "sess-broke",
	})
	llm := &stubNopLLM{}
	compactor := New(fs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval: 10 * time.Millisecond,
	})

	runUntil(t, w, func() bool { return strings.Contains(buf.String(), string(outcomeBudgetExceeded)) })

	got := buf.String()
	if !strings.Contains(got, string(outcomeBudgetExceeded)) {
		t.Errorf("expected outcome=%s in log, got: %s", outcomeBudgetExceeded, got)
	}
	// The pre-T67 implementation logged this at INFO. The 🎯T67 fix
	// demotes it to DEBUG; the only INFO lines we should see are from
	// the test harness itself (vault, etc.) — there should be no
	// compact: tick INFO entry for budget_exceeded.
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "compact: tick") &&
			strings.Contains(line, string(outcomeBudgetExceeded)) &&
			strings.Contains(line, "level=INFO") {
			t.Errorf("budget_exceeded should be DEBUG, got INFO line: %s", line)
		}
	}
}

// TestWatcherHealthSnapshot verifies the runtime introspection
// surface added in 🎯T67: Health() reflects scan/tick activity and
// the lifetime outcome counters increment correctly.
func TestWatcherHealthSnapshot(t *testing.T) {
	src := &fakeStoreSource{}
	src.setCandidates(store.CompactionCandidate{
		SessionID: "sess-ok",
	})
	llm := &stubNopLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval: 10 * time.Millisecond,
	})

	runUntil(t, w, func() bool { return llm.calls.Load() >= 1 })

	hs := w.Health()
	if hs.LastScanAt.IsZero() {
		t.Errorf("expected LastScanAt to be set after at least one scan")
	}
	if hs.LastTickAt.IsZero() {
		t.Errorf("expected LastTickAt to be set after at least one tick")
	}
	if hs.LastTickOutcome != string(outcomeCompacted) {
		t.Errorf("expected LastTickOutcome=%s, got %q", outcomeCompacted, hs.LastTickOutcome)
	}
	if hs.Counts[string(outcomeCompacted)] < 1 {
		t.Errorf("expected compacted count >= 1, got %d", hs.Counts[string(outcomeCompacted)])
	}
	if hs.ScanInterval == 0 {
		t.Errorf("expected ScanInterval to be reported")
	}
	if hs.AddendaBudgetTokens == 0 {
		t.Errorf("expected AddendaBudgetTokens default to be reported")
	}
}

// rateLimitLLM always returns a usage-limit notice as prose, which the
// compactor classifies as ErrLLMUnavailable (🎯T72).
type rateLimitLLM struct {
	calls atomic.Int64
}

func (r *rateLimitLLM) Call(ctx context.Context, sys, user string) (LLMResult, error) {
	r.calls.Add(1)
	return LLMResult{Text: "You've hit your session limit · resets 10:10pm"}, nil
}

// nonPayloadLLM returns a conversational reply instead of a JSON payload.
type nonPayloadLLM struct {
	calls atomic.Int64
}

func (n *nonPayloadLLM) Call(ctx context.Context, sys, user string) (LLMResult, error) {
	n.calls.Add(1)
	return LLMResult{Text: "Understood — waiting for your direction."}, nil
}

// TestWatcherDefersNonPayload covers 🎯T77 + 🎯T163: a non-payload
// (conversational) reply is a "deferred" outcome — NOT a hard failure
// and NOT a RecordCompactionFailure call.
func TestWatcherDefersNonPayload(t *testing.T) {
	src := &fakeStoreSource{}
	src.setCandidates(store.CompactionCandidate{SessionID: "s1"})
	llm := &nonPayloadLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{ScanInterval: 10 * time.Millisecond})

	runUntil(t, w, func() bool { return w.Health().Counts["deferred"] >= 1 })

	hs := w.Health()
	if hs.Counts["deferred"] < 1 {
		t.Errorf("a non-payload reply must record a deferred outcome, got counts %v", hs.Counts)
	}
	if hs.Counts["failed"] != 0 {
		t.Errorf("a non-payload reply must NOT count as a hard failure, got %d", hs.Counts["failed"])
	}
	if src.recordCount("s1") != 0 {
		t.Errorf("a deferred tick must not record a quarantine failure, got %d", src.recordCount("s1"))
	}
}

// TestWatcherClearsFailureOnSuccess covers 🎯T77: a clean compaction
// clears the session's durable quarantine record.
func TestWatcherClearsFailureOnSuccess(t *testing.T) {
	src := &fakeStoreSource{}
	src.setCandidates(store.CompactionCandidate{SessionID: "s-ok"})
	llm := &stubNopLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{ScanInterval: 10 * time.Millisecond})

	runUntil(t, w, func() bool { return src.clearCount("s-ok") >= 1 })

	if src.clearCount("s-ok") < 1 {
		t.Errorf("a successful tick must clear the durable quarantine record, got %d", src.clearCount("s-ok"))
	}
	if src.recordCount("s-ok") != 0 {
		t.Errorf("a successful tick must not record a failure, got %d", src.recordCount("s-ok"))
	}
}

// TestWatcherRateLimitGlobalCooldown verifies that a rate-limited tick
// puts the whole watcher into a cooldown and stops the scan, so the
// remaining owed sessions are not marched through the same wall (🎯T72).
func TestWatcherRateLimitGlobalCooldown(t *testing.T) {
	buf, restore := captureSlog()
	defer restore()

	src := &fakeStoreSource{}
	src.setCandidates(
		store.CompactionCandidate{SessionID: "s1"},
		store.CompactionCandidate{SessionID: "s2"},
	)
	llm := &rateLimitLLM{}
	cs := newCountingStore()
	compactor := New(cs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval: 5 * time.Millisecond,
	})

	runUntil(t, w, func() bool { return strings.Contains(buf.String(), "backing off") })

	if cooling, _ := w.inGlobalCooldown(time.Now()); !cooling {
		t.Error("expected a global cooldown after the rate limit")
	}
	// The cooldown stopped the scan after the first candidate and blocks
	// every later scan, so the LLM was hit exactly once despite many
	// scan intervals elapsing.
	if got := llm.calls.Load(); got != 1 {
		t.Errorf("expected exactly 1 LLM call before cooldown, got %d", got)
	}
}

// TestTickLogNothingToCompact verifies that an idle tick (no new
// messages past the latest compaction) emits DEBUG with
// outcome=nothing_to_compact.
func TestTickLogNothingToCompact(t *testing.T) {
	buf, restore := captureSlog()
	defer restore()

	// Seed a compaction covering the only available message so
	// filterNew returns empty → ErrNothingToCompact.
	fs := &fakeStore{
		session: "sess-idle",
		msgs:    []store.SessionMessage{{ID: 1, Role: "user", Text: "hi"}},
	}
	if err := insertSeed(fs, 1); err != nil {
		t.Fatal(err)
	}
	src := &fakeStoreSource{}
	src.setCandidates(store.CompactionCandidate{
		SessionID: "sess-idle",
	})
	llm := &stubNopLLM{}
	compactor := New(fs, llm, Config{})
	w := NewWatcher(src, compactor, WatcherConfig{
		ScanInterval: 10 * time.Millisecond,
	})

	runUntil(t, w, func() bool { return strings.Contains(buf.String(), string(outcomeNothingToCompact)) })

	got := buf.String()
	if !strings.Contains(got, string(outcomeNothingToCompact)) {
		t.Errorf("expected outcome=%s in log, got: %s", outcomeNothingToCompact, got)
	}
	// The per-tick "nothing_to_compact" outcome must stay at DEBUG so
	// idle ticks don't spam the log. The per-scan elapsed line (🎯T70.4)
	// runs at INFO regardless of tick outcomes — only tick lines are
	// scrutinised here.
	for _, line := range strings.Split(strings.TrimSpace(got), "\n") {
		if !strings.Contains(line, `msg="compact: tick"`) {
			continue
		}
		if strings.Contains(line, "level=INFO") || strings.Contains(line, "level=WARN") {
			t.Errorf("nothing_to_compact tick should be DEBUG, got: %s", line)
		}
	}
}

// errLLM fails every call, so runTick's default arm records outcomeFailed.
type errLLM struct{}

func (errLLM) Call(context.Context, string, string) (LLMResult, error) {
	return LLMResult{}, errors.New("boom")
}

// TestWatcherTickFailedRecordsOutcome is the positive test for outcomeFailed
// (🎯T283). One tick whose summariser errors asserts LastTickOutcome and
// the counter the way TestWatcherHealthSnapshot asserts outcomeCompacted.
func TestWatcherTickFailedRecordsOutcome(t *testing.T) {
	fs := &fakeStore{
		session: "sess-fail",
		msgs:    []store.SessionMessage{{ID: 1, Role: "user", Text: "hello"}},
	}
	w := NewWatcher(&fakeStoreSource{}, New(fs, errLLM{}, Config{}), WatcherConfig{
		TickTimeout: time.Second,
	})
	got := w.tick(context.Background(), store.CompactionCandidate{
		SessionID: "sess-fail", ConnectionID: "c",
	})
	if got != outcomeFailed {
		t.Fatalf("tick returned %s, want %s", got, outcomeFailed)
	}

	hs := w.Health()
	if hs.LastTickOutcome != string(outcomeFailed) {
		t.Errorf("expected LastTickOutcome=%s, got %q", outcomeFailed, hs.LastTickOutcome)
	}
	if hs.Counts[string(outcomeFailed)] < 1 {
		t.Errorf("expected failed count >= 1, got %d", hs.Counts[string(outcomeFailed)])
	}
}

// TestWatcherTickTimeoutRecordsOutcome is the positive test for outcomeTimeout
// (🎯T283). A deadline inside the tick is reclassified from failed to timeout,
// and LastTickOutcome and the counter follow that reclassification.
func TestWatcherTickTimeoutRecordsOutcome(t *testing.T) {
	fs := &fakeStore{
		session: "sess-slow",
		msgs:    []store.SessionMessage{{ID: 1, Role: "user", Text: "hello"}},
	}
	w := NewWatcher(&fakeStoreSource{}, New(fs, blockLLM{}, Config{}), WatcherConfig{
		TickTimeout: 50 * time.Millisecond,
	})
	got := w.tick(context.Background(), store.CompactionCandidate{
		SessionID: "sess-slow", ConnectionID: "c",
	})
	if got != outcomeTimeout {
		t.Fatalf("tick returned %s, want %s", got, outcomeTimeout)
	}

	hs := w.Health()
	if hs.LastTickOutcome != string(outcomeTimeout) {
		t.Errorf("expected LastTickOutcome=%s, got %q", outcomeTimeout, hs.LastTickOutcome)
	}
	if hs.Counts[string(outcomeTimeout)] < 1 {
		t.Errorf("expected timeout count >= 1, got %d", hs.Counts[string(outcomeTimeout)])
	}
}
