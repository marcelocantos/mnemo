// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/marcelocantos/mnemo/internal/store"
)

func TestHTTPBackendSurface(t *testing.T) {
	port := reflect.TypeOf((&Handler{}).resolve).Out(0)
	const methods = 9
	if port.NumMethod() != methods {
		t.Fatalf("HTTP backend has %d methods, want %d; review every new dependency", port.NumMethod(), methods)
	}
}

// fakeBackend is a minimal stub that satisfies the HTTP Backend for handler tests.
// Only the methods called by the api handlers are implemented; the rest panic
// so any unexpected call is immediately visible.
type fakeBackend struct {
	statsResult   *store.StatsResult
	usageResult   *store.UsageResult
	sessions      []store.SessionInfo
	activity      []store.RecentActivityInfo
	whatsupResult *store.WhatsupResult
	queryResult   []map[string]any
	messages      []store.SessionMessage
}

func (f *fakeBackend) Stats() (*store.StatsResult, error) { return f.statsResult, nil }
func (f *fakeBackend) AgentTrees(store.AgentTreeParams) ([]store.AgentTree, error) {
	return nil, nil
}

func (f *fakeBackend) Usage(p store.UsageParams) (*store.UsageResult, error) {
	return f.usageResult, nil
}
func (f *fakeBackend) ListSessions(sessionType string, minMessages int, limit int, projectFilter, repoFilter, workTypeFilter string) ([]store.SessionInfo, error) {
	return f.sessions, nil
}
func (f *fakeBackend) RecentActivity(days int, repoFilter string) ([]store.RecentActivityInfo, error) {
	return f.activity, nil
}
func (f *fakeBackend) Whatsup(postmortem bool) (*store.WhatsupResult, error) {
	return f.whatsupResult, nil
}
func (f *fakeBackend) Query(query string, args ...any) ([]map[string]any, error) {
	return f.queryResult, nil
}
func (f *fakeBackend) ReadSession(sessionID string, role string, offset int, limit int) ([]store.SessionMessage, error) {
	return f.messages, nil
}

// Unimplemented methods — panic on unexpected call.
func (f *fakeBackend) ResolveSessionRef(ref string) (store.SessionRef, error) {
	panic("unexpected ResolveSessionRef call")
}

// newTestHandler returns a Handler and ServeMux wired up with a fakeBackend.
func newTestHandler(fb *fakeBackend) (*Handler, *http.ServeMux) {
	h := New(func(string) (Backend, error) { return fb, nil })
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return h, mux
}

func TestStatsHandler(t *testing.T) {
	fb := &fakeBackend{
		statsResult: &store.StatsResult{TotalSessions: 42, TotalMessages: 1000},
	}
	_, mux := newTestHandler(fb)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/stats", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	var result store.StatsResult
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if result.TotalSessions != 42 {
		t.Errorf("want TotalSessions=42, got %d", result.TotalSessions)
	}
}

func TestStatsNoCORSHeader(t *testing.T) {
	fb := &fakeBackend{statsResult: &store.StatsResult{}}
	_, mux := newTestHandler(fb)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/stats", nil))

	if got := rr.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("CORS header should not be set, got %q", got)
	}
}

func TestUsageHandler(t *testing.T) {
	fb := &fakeBackend{
		usageResult: &store.UsageResult{},
	}
	_, mux := newTestHandler(fb)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/usage?days=7&group_by=model", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("want application/json, got %q", ct)
	}
}

func TestSessionsHandler(t *testing.T) {
	fb := &fakeBackend{
		sessions: []store.SessionInfo{
			{SessionID: "abc123", SessionType: "interactive", TotalMsgs: 10},
		},
	}
	_, mux := newTestHandler(fb)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/sessions?type=interactive&limit=5", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	var result []store.SessionInfo
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(result) != 1 || result[0].SessionID != "abc123" {
		t.Errorf("unexpected sessions: %+v", result)
	}
}

func TestMessagesHandlerMissingID(t *testing.T) {
	fb := &fakeBackend{}
	_, mux := newTestHandler(fb)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/messages", nil))

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d", rr.Code)
	}
}

func TestMessagesHandler(t *testing.T) {
	fb := &fakeBackend{
		messages: []store.SessionMessage{
			{Role: "user", Text: "hello"},
		},
	}
	_, mux := newTestHandler(fb)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/messages?id=abc123&limit=10", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	var result []store.SessionMessage
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(result) != 1 || result[0].Role != "user" {
		t.Errorf("unexpected messages: %+v", result)
	}
}

func TestContextHandler(t *testing.T) {
	fb := &fakeBackend{
		queryResult: []map[string]any{
			{
				"session_id":        "sess-1",
				"session_type":      "interactive",
				"repo":              "myrepo",
				"work_type":         "feature",
				"topic":             "test topic",
				"model":             "claude-sonnet-4-5",
				"peak_input_tokens": float64(50_000),
				"last_msg":          "2026-05-01T12:00:00Z",
			},
		},
	}
	_, mux := newTestHandler(fb)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/context?days=1&limit=10", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rr.Code)
	}
	var result []ContextRow
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(result) != 1 {
		t.Fatalf("want 1 row, got %d", len(result))
	}
	row := result[0]
	if row.ContextWindowSize != 200_000 {
		t.Errorf("want 200K window for sonnet, got %d", row.ContextWindowSize)
	}
	wantPct := float64(50_000) / float64(200_000) * 100
	if row.PressurePct != wantPct {
		t.Errorf("want pressure %.2f%%, got %.2f%%", wantPct, row.PressurePct)
	}
}

func TestModelContextWindow(t *testing.T) {
	cases := []struct {
		model string
		want  int64
	}{
		{"claude-opus-4-5[1m]", 1_000_000},
		{"claude-sonnet-4-6[1m]", 1_000_000},
		{"claude-opus-4-5", 200_000},
		{"claude-opus-4", 200_000},
		{"claude-sonnet-4-6", 200_000},
		{"claude-haiku-4-5", 200_000},
		{"claude-3-5-sonnet", 200_000},
		{"", 200_000},
		{"unknown-model", 200_000},
	}
	for _, c := range cases {
		if got := modelContextWindow(c.model); got != c.want {
			t.Errorf("modelContextWindow(%q) = %d, want %d", c.model, got, c.want)
		}
	}
}

func TestGetOnlyRejectsPost(t *testing.T) {
	fb := &fakeBackend{statsResult: &store.StatsResult{}}
	_, mux := newTestHandler(fb)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("POST", "/api/stats", nil))

	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("want 405, got %d", rr.Code)
	}
	if allow := rr.Header().Get("Allow"); allow != "GET" {
		t.Errorf("want Allow: GET, got %q", allow)
	}
}

func TestResolveError(t *testing.T) {
	h := New(func(string) (Backend, error) {
		return nil, fmt.Errorf("no backend")
	})
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/stats", nil))

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("want 500, got %d", rr.Code)
	}
}

// TestEstimateCost pins the contract this layer's pricing had to be
// rewritten to satisfy (🎯T135).
//
// Its predecessor asserted the two defects rather than the behaviour: that
// claude-opus-4-5 costs $15/M input (it is $5/M — the old table
// prefix-matched it onto opus-4) and that an unrecognised model "defaults
// to sonnet". The second is how 27 billion tokens from an entirely
// different provider came to be priced at Anthropic's rates. A test that
// encodes a bug makes fixing it look like a regression.
func TestEstimateCost(t *testing.T) {
	defer store.SetRateCard(&store.RateCard{Rates: map[string]store.ModelRate{
		"claude-opus-4-5": {
			Input: 5e-6, Output: 25e-6, CacheRead: 0.5e-6, CacheWrite5m: 6.25e-6,
		},
		"claude-sonnet-4-6": {
			Input: 3e-6, Output: 15e-6, CacheRead: 0.3e-6, CacheWrite5m: 3.75e-6,
		},
	}})()

	cases := []struct {
		name                                 string
		model                                string
		input, output, cacheRead, cacheWrite float64
		want                                 float64
	}{
		{
			name:  "opus prices at its own rate, not its family prefix",
			model: "claude-opus-4-5",
			input: 1_000_000, output: 100_000, cacheRead: 500_000, cacheWrite: 50_000,
			want: 5.0 + 2.5 + 0.25 + 0.3125,
		},
		{
			name:  "sonnet",
			model: "claude-sonnet-4-6",
			input: 1_000_000, output: 100_000, cacheRead: 500_000, cacheWrite: 50_000,
			want: 3.0 + 1.5 + 0.15 + 0.1875,
		},
		{
			name:  "unpriced model contributes nothing, rather than borrowing a rate",
			model: "some-other-providers-model",
			input: 1_000_000, output: 100_000, cacheRead: 500_000, cacheWrite: 50_000,
			want: 0,
		},
		{
			name:  "no model recorded is also unpriced",
			model: "",
			input: 1_000_000, output: 100_000, cacheRead: 500_000, cacheWrite: 50_000,
			want: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := apiEstimateCost(c.model, c.input, c.output, c.cacheRead, c.cacheWrite)
			if math.Abs(got-c.want) > 1e-9 {
				t.Errorf("apiEstimateCost(%q) = %.6f, want %.6f", c.model, got, c.want)
			}
		})
	}
}

func TestDBStatsHandler(t *testing.T) {
	fb := &fakeBackend{
		queryResult: []map[string]any{
			{
				"images":      float64(10),
				"described":   float64(5),
				"decisions":   float64(20),
				"git_commits": float64(100),
				"compactions": float64(3),
			},
		},
		statsResult: &store.StatsResult{},
	}
	_, mux := newTestHandler(fb)

	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest("GET", "/api/dbstats", nil))

	if rr.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var result DBStats
	if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if result.Images != 10 {
		t.Errorf("want Images=10, got %d", result.Images)
	}
	if result.Decisions != 20 {
		t.Errorf("want Decisions=20, got %d", result.Decisions)
	}
}

func TestClampBounds(t *testing.T) {
	if got := clamp(0, 1, 365); got != 1 {
		t.Errorf("clamp(0,1,365) = %d, want 1", got)
	}
	if got := clamp(500, 1, 365); got != 365 {
		t.Errorf("clamp(500,1,365) = %d, want 365", got)
	}
	if got := clamp(30, 1, 365); got != 30 {
		t.Errorf("clamp(30,1,365) = %d, want 30", got)
	}
}

func TestListClaudeProcesses(t *testing.T) {
	// Parse a synthetic ps line similar to real output.
	// We can't call the real ps in a unit test, so we test the parsing helper
	// by constructing the raw bytes it would produce and verifying extraction.
	lines := []string{
		"  PID %CPU   RSS COMM  ARGS",
		"12345  2.3 65536 claude /usr/local/bin/claude --resume abc-def-123 --model sonnet",
		"99999  0.0 12288 iCloud iCloud Daemon",         // should be excluded
		"  777  0.1  8192 claudia /usr/bin/claudia",     // should be excluded
		"54321  1.0 32768 claude /usr/local/bin/claude", // fresh session, no --resume
	}
	input := strings.Join(lines, "\n") + "\n"

	// Directly exercise the parsing logic via listClaudeProcesses by mocking
	// the ps output. Since exec.Command is hard to mock without DI, we test
	// the parsing logic extracted from it instead.
	procs := parsePsOutput([]byte(input))

	if len(procs) != 2 {
		t.Fatalf("want 2 claude procs, got %d: %+v", len(procs), procs)
	}
	if procs[0].PID != 12345 {
		t.Errorf("want PID 12345, got %d", procs[0].PID)
	}
	if procs[0].SessionID != "abc-def-123" {
		t.Errorf("want sessionID abc-def-123, got %q", procs[0].SessionID)
	}
	if procs[0].RSSBytes != 65536*1024 {
		t.Errorf("want RSSBytes %d, got %d", 65536*1024, procs[0].RSSBytes)
	}
	if procs[1].PID != 54321 {
		t.Errorf("want PID 54321, got %d", procs[1].PID)
	}
	if procs[1].SessionID != "" {
		t.Errorf("want empty sessionID for fresh session, got %q", procs[1].SessionID)
	}
}
