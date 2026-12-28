// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package backgroundcmd

import (
	"context"
	"os/exec"
	"time"
)

func Command(ctx context.Context, binary string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, binary, args...)
}

func Run(_ context.Context, cmd *exec.Cmd) error { cmd.WaitDelay = time.Second; return cmd.Run() }
