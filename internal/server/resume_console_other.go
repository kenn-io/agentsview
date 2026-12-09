//go:build !windows

package server

import (
	"context"
	"os/exec"
)

// newConsoleCommand is only used on Windows; elsewhere it is a plain command.
func newConsoleCommand(
	ctx context.Context, bin string, args ...string,
) *exec.Cmd {
	return exec.CommandContext(ctx, bin, args...)
}
