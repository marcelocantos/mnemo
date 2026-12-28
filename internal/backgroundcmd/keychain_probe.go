// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backgroundcmd

import (
	"context"
	"errors"
	"sync"
	"time"
)

const keychainProbeTimeout = 500 * time.Millisecond

var errKeychainProbeBusy = errors.New("previous Keychain call still in flight")
var errKeychainProbeTimeout = errors.New("Keychain call exceeded its deadline")

// Security.framework does not offer cancellation for these legacy calls.
// Callers queue for one in-flight invocation within their own deadlines.
// A timed-out invocation keeps its slot until it returns.
type keychainProbe struct {
	mu       sync.Mutex
	inFlight chan struct{}
}

func boundedKeychainCall[T any](ctx context.Context, probe *keychainProbe, timeout time.Duration, query func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	deadline := time.Now().Add(timeout)
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	// Wait for the slot using the same deadline as the query itself. The
	// callers can have different queries, so each runs its own when admitted.
	var finished chan struct{}
	for {
		probe.mu.Lock()
		previous := probe.inFlight
		err := ctx.Err()
		if err != nil || !time.Now().Before(deadline) {
			probe.mu.Unlock()
			// A caller that runs out of time waiting for the slot reports it busy.
			if previous != nil && err != context.Canceled {
				return zero, errKeychainProbeBusy
			}
			if err != nil {
				return zero, err
			}
			return zero, errKeychainProbeTimeout
		}
		if previous == nil {
			finished = make(chan struct{})
			probe.inFlight = finished
			probe.mu.Unlock()
			break
		}
		probe.mu.Unlock()
		select {
		case <-previous:
		case <-timer.C:
		case <-ctx.Done():
		}
	}

	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := query()
		probe.mu.Lock()
		probe.inFlight = nil
		close(finished)
		probe.mu.Unlock()
		done <- result{value, err}
	}()
	select {
	case res := <-done:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		if !time.Now().Before(deadline) {
			return zero, errKeychainProbeTimeout
		}
		return res.value, res.err
	case <-timer.C:
		return zero, errKeychainProbeTimeout
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}
