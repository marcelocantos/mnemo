// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backgroundcmd

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestConcurrentHealthyKeychainProbes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var probe keychainProbe
		const callers = 8
		results := make(chan error, callers)
		var running atomic.Int32
		for range callers {
			go func() {
				ok, err := boundedKeychainCall(t.Context(), &probe, keychainProbeTimeout, func() (bool, error) {
					if running.Add(1) != 1 {
						t.Error("Keychain queries overlapped")
					}
					defer running.Add(-1)
					time.Sleep(2 * time.Millisecond)
					return true, nil
				})
				if err == nil && !ok {
					t.Error("healthy Keychain probe returned false")
				}
				results <- err
			}()
		}
		var busy int
		for range callers {
			switch err := <-results; {
			case errors.Is(err, errKeychainProbeBusy):
				busy++
			case err != nil:
				t.Errorf("healthy Keychain probe failed: %v", err)
			}
		}
		if busy != 0 {
			t.Errorf("%d/%d healthy probes returned busy", busy, callers)
		}
	})
}

func TestHungKeychainProbeBoundsWaitersUntilRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var probe keychainProbe
		release := make(chan struct{})
		releaseQuery := sync.OnceFunc(func() { close(release) })
		defer releaseQuery()
		_, err := boundedKeychainCall(t.Context(), &probe, 20*time.Millisecond, func() (bool, error) {
			<-release
			return true, nil
		})
		if !errors.Is(err, errKeychainProbeTimeout) {
			t.Fatalf("hung Keychain query returned %v, want timeout", err)
		}

		// A timed-out query still owns the slot. Waiters must not start work.
		const callers = 8
		finished := make(chan struct{}, callers)
		for i := range callers {
			go func() {
				defer func() { finished <- struct{}{} }()
				ctx, timeout := t.Context(), keychainProbeTimeout
				wantWait := timeout
				if i%2 == 0 {
					var cancel context.CancelFunc
					wantWait = 15 * time.Millisecond
					ctx, cancel = context.WithTimeout(ctx, wantWait)
					defer cancel()
				}
				started := time.Now()
				ok, err := boundedKeychainCall(ctx, &probe, timeout, func() (bool, error) {
					t.Error("waiter started a query while the first was hung")
					return true, nil
				})
				if elapsed := time.Since(started); ok || !errors.Is(err, errKeychainProbeBusy) || elapsed != wantWait {
					t.Errorf("waiter returned %v, %v after %v, want busy after %v", ok, err, elapsed, wantWait)
				}
			}()
		}
		for range callers {
			<-finished
		}
		releaseQuery()
		if ok, err := boundedKeychainCall(t.Context(), &probe, keychainProbeTimeout, func() (bool, error) {
			return true, nil
		}); !ok || err != nil {
			t.Fatalf("fresh probe after recovery returned %v, %v", ok, err)
		}
	})
}
