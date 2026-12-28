// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package backgroundcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"reflect"
	"syscall"
	"time"
)

const outputDrainTimeout = time.Second

func Command(_ context.Context, binary string, args ...string) *exec.Cmd {
	// exec.CommandContext can kill the leader from WaitDelay independently
	// of our group check. The runner owns all cancellation on Unix.
	return exec.Command(binary, args...)
}

func Run(ctx context.Context, cmd *exec.Cmd) error { return run(ctx, cmd, CheckLoginKeychain) }

// run owns the output pipes so it can stop draining and return while a
// protected command is still alive. Only the reaper waits for the leader.
func run(ctx context.Context, cmd *exec.Cmd, checkKeychain func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if cmd.Cancel != nil {
		return errors.New("background command must use a runner-owned context")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = outputDrainTimeout // Only applies to stdin after leader exit.

	type capture struct {
		reader, writer *os.File
		dst            io.Writer
	}
	var captures []capture
	copies := make(chan error, 2)
	pending := 0
	defer func() {
		for _, pipe := range captures {
			_ = pipe.reader.Close()
			_ = pipe.writer.Close()
		}
		// No caller-owned output can be written after the runner returns.
		for ; pending > 0; pending-- {
			<-copies
		}
	}()

	attach := func(stream *io.Writer) error {
		if *stream == nil {
			return nil
		}
		if _, ok := (*stream).(*os.File); ok {
			return nil
		}
		reader, writer, err := os.Pipe()
		if err != nil {
			return err
		}
		captures = append(captures, capture{reader, writer, *stream})
		*stream = writer
		return nil
	}
	// Preserve merged stdout/stderr ordering and avoid concurrent writes to
	// the same buffer when the caller wants combined output.
	merged := cmd.Stdout != nil && reflect.ValueOf(cmd.Stdout).Comparable() && cmd.Stdout == cmd.Stderr
	if err := attach(&cmd.Stdout); err != nil {
		return err
	}
	if merged {
		cmd.Stderr = cmd.Stdout
	} else if err := attach(&cmd.Stderr); err != nil {
		return err
	}

	if err := ctx.Err(); err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	for _, pipe := range captures {
		_ = pipe.writer.Close()
		pending++
		go func() {
			_, err := io.Copy(pipe.dst, pipe.reader)
			copies <- err
		}()
	}
	waited := make(chan error, 1)
	go func(done chan<- error) { done <- cmd.Wait() }(waited)
	pgid := cmd.Process.Pid

	var waitErr, copyErr error
	var drainDeadline <-chan time.Time
	for waited != nil || pending > 0 {
		select {
		case waitErr = <-waited:
			waited = nil
			if errors.Is(waitErr, exec.ErrWaitDelay) {
				return errors.Join(waitErr, terminateBackgroundGroup(pgid, checkKeychain))
			}
			if pending > 0 {
				timer := time.NewTimer(outputDrainTimeout)
				defer timer.Stop()
				drainDeadline = timer.C
			}
		case err := <-copies:
			pending--
			copyErr = errors.Join(copyErr, err)
		case <-ctx.Done():
			return errors.Join(waitErr, ctx.Err(), terminateBackgroundGroup(pgid, checkKeychain))
		case <-drainDeadline:
			return errors.Join(waitErr, exec.ErrWaitDelay, terminateBackgroundGroup(pgid, checkKeychain))
		}
	}
	return errors.Join(waitErr, copyErr)
}

func terminateBackgroundGroup(pgid int, checkKeychain func() error) error {
	// The preflight at spawn can go stale. Take a fresh bounded reading,
	// then enumerate the group immediately before any signal.
	keychainErr := checkKeychain()
	pids, hasSecurity, inspectErr := backgroundGroupMembers(pgid)
	reason := errors.Join(keychainErr, inspectErr)
	if hasSecurity {
		reason = errors.Join(reason, errors.New("group contains security"))
	}
	if inspectErr == nil && len(pids) == 0 {
		return nil
	}
	if reason != nil {
		slog.Warn("abandoned process group", "pgid", pgid, "pids", pids, "err", reason)
		return fmt.Errorf("%w %d: %v", ErrAbandoned, pgid, reason)
	}
	if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("terminate process group %d: %w", pgid, err)
	}
	return nil
}
