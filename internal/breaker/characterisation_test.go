// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package breaker

import (
	"testing"
	"time"
)

// TestCharacteriseBreakerTransitions is the 🎯T281 ratchet for the
// circuit breaker. It drives all 15 (state, event) pairs and records
// today's Allow / ShouldAttempt / Record / Reset results as literals,
// including the pairs no other test asserts: ShouldAttempt in every
// state, Reset in every state, Allow while already half-open, Record
// success while open (which closes, and leaves openedAt and tripCount),
// and Record failure while open (which increments failures and does
// not refresh openedAt).
//
// Open×Allow and open×ShouldAttempt each have two rows because the
// cooldown changes the result. Closed×Record failure has a second row
// at the trip threshold. Those are the same pairs, not new ones.
func TestCharacteriseBreakerTransitions(t *testing.T) {
	const (
		threshold = 2
		cooldown  = time.Minute
	)
	t0 := time.Date(2026, 6, 18, 12, 0, 0, 0, time.UTC)
	after := t0.Add(cooldown)
	yes, no := true, false

	type row struct {
		name       string
		from       State
		event      string
		now        time.Time
		priorFails int // Record failures applied after reaching from, before event
		ret        *bool
		state      State
		failures   int
		trips      int
		lastErr    string
		openedAt   time.Time
	}
	rows := []row{
		{name: "closed/allow", from: StateClosed, event: "allow", now: t0, ret: &yes, state: StateClosed},
		{name: "closed/should", from: StateClosed, event: "should", now: t0, ret: &yes, state: StateClosed},
		{name: "closed/record-success", from: StateClosed, event: "ok", now: t0, state: StateClosed},
		{name: "closed/record-failure", from: StateClosed, event: "fail", now: t0, state: StateClosed, failures: 1, lastErr: "fail"},
		{name: "closed/record-failure-trips", from: StateClosed, event: "fail", now: t0, priorFails: 1, state: StateOpen, failures: 2, trips: 1, lastErr: "fail", openedAt: t0},
		{name: "closed/reset", from: StateClosed, event: "reset", now: t0, state: StateClosed},

		{name: "open/allow-within-cooldown", from: StateOpen, event: "allow", now: t0, ret: &no, state: StateOpen, failures: 2, trips: 1, lastErr: "trip", openedAt: t0},
		{name: "open/allow-after-cooldown", from: StateOpen, event: "allow", now: after, ret: &yes, state: StateHalfOpen, failures: 2, trips: 1, lastErr: "trip", openedAt: t0},
		{name: "open/should-within-cooldown", from: StateOpen, event: "should", now: t0, ret: &no, state: StateOpen, failures: 2, trips: 1, lastErr: "trip", openedAt: t0},
		{name: "open/should-after-cooldown", from: StateOpen, event: "should", now: after, ret: &yes, state: StateOpen, failures: 2, trips: 1, lastErr: "trip", openedAt: t0},
		{name: "open/record-success", from: StateOpen, event: "ok", now: t0, state: StateClosed, trips: 1, openedAt: t0},
		{name: "open/record-failure", from: StateOpen, event: "fail", now: t0.Add(time.Second), state: StateOpen, failures: 3, trips: 1, lastErr: "fail", openedAt: t0},
		{name: "open/reset", from: StateOpen, event: "reset", now: t0, state: StateClosed},

		{name: "half-open/allow", from: StateHalfOpen, event: "allow", now: after, ret: &yes, state: StateHalfOpen, failures: 2, trips: 1, lastErr: "trip", openedAt: t0},
		{name: "half-open/should", from: StateHalfOpen, event: "should", now: after, ret: &yes, state: StateHalfOpen, failures: 2, trips: 1, lastErr: "trip", openedAt: t0},
		{name: "half-open/record-success", from: StateHalfOpen, event: "ok", now: after, state: StateClosed, trips: 1, openedAt: t0},
		{name: "half-open/record-failure", from: StateHalfOpen, event: "fail", now: after, state: StateOpen, failures: 2, trips: 2, lastErr: "fail", openedAt: after},
		{name: "half-open/reset", from: StateHalfOpen, event: "reset", now: after, state: StateClosed},
	}

	pairs := map[[2]string]bool{}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			b := reachBreaker(threshold, cooldown, r.from, t0)
			for i := 0; i < r.priorFails; i++ {
				b.Record(t0, false, "prior")
			}
			var got *bool
			switch r.event {
			case "allow":
				v := b.Allow(r.now)
				got = &v
			case "should":
				v := b.ShouldAttempt(r.now)
				got = &v
			case "ok":
				b.Record(r.now, true, "ignored")
			case "fail":
				b.Record(r.now, false, "fail")
			case "reset":
				b.Reset()
			default:
				t.Fatalf("unknown event %q", r.event)
			}
			if r.ret != nil && (got == nil || *got != *r.ret) {
				t.Fatalf("cell %s: result %v, want %v", r.name, derefBool(got), *r.ret)
			}
			s := b.Snapshot()
			if s.State != r.state || s.Failures != r.failures || s.TripCount != r.trips || s.LastError != r.lastErr || !s.OpenedAt.Equal(r.openedAt) {
				t.Fatalf("cell %s: state=%s failures=%d trips=%d lastErr=%q openedAt=%s, want state=%s failures=%d trips=%d lastErr=%q openedAt=%s",
					r.name, s.State, s.Failures, s.TripCount, s.LastError, s.OpenedAt.Format(time.RFC3339Nano),
					r.state, r.failures, r.trips, r.lastErr, r.openedAt.Format(time.RFC3339Nano))
			}
		})
		pairs[[2]string{string(r.from), r.event}] = true
	}
	if len(pairs) != 15 {
		t.Fatalf("driven (state, event) pairs = %d, want 15", len(pairs))
	}
}

func reachBreaker(threshold int, cooldown time.Duration, state State, t0 time.Time) *Breaker {
	b := New(threshold, cooldown)
	if state == StateClosed {
		return b
	}
	b.Record(t0, false, "arm")
	b.Record(t0, false, "trip")
	if state == StateOpen {
		return b
	}
	if !b.Allow(t0.Add(cooldown)) {
		panic("reach half-open: Allow after cooldown returned false")
	}
	return b
}

func derefBool(p *bool) any {
	if p == nil {
		return nil
	}
	return *p
}
