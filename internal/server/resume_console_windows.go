//go:build windows

package server

import (
	"context"
	"os/exec"
	"syscall"
)

const createNewConsole = 0x00000010

// newConsoleCommand starts the process in its own visible console window.
func newConsoleCommand(
	ctx context.Context, bin string, args ...string,
) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewConsole}
	return cmd
}
