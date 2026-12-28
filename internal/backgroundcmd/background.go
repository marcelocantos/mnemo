// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

package backgroundcmd

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
)

var ErrKeychainUnavailable = errors.New("login keychain unavailable")

// ErrAbandoned means the command may still be running. The runner
// has closed its capture pipes and will reap the leader if it exits.
var ErrAbandoned = errors.New("abandoned process group")

// CheckLoginKeychain is the credential preflight for authenticated background commands.
func CheckLoginKeychain() error {
	if err := checkLoginKeychain(); err != nil {
		return errors.Join(ErrKeychainUnavailable, err)
	}
	return nil
}

// GH builds a non-interactive gh command only when the credential store
// can be used. The caller must still run it with Run or Output.
func GH(ctx context.Context, check func() error, binary string, args ...string) (*exec.Cmd, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := check(); err != nil {
		return nil, err
	}
	cmd := Command(ctx, binary, args...)
	cmd.Env = append(cmd.Environ(), "GH_PROMPT_DISABLED=1")
	return cmd, nil
}

// Output captures stdout and, on exit errors, stderr, as exec.Cmd.Output does.
func Output(ctx context.Context, cmd *exec.Cmd) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := Run(ctx, cmd)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		exit.Stderr = stderr.Bytes()
	}
	return stdout.Bytes(), err
}
